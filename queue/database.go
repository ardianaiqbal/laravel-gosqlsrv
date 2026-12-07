package queue

import (
	"context"
	"slices"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/internal/querylog"
	"go.laravel.com/internal/scope"
)

const bulkRows = 500

// DatabaseDriver is a [Driver], [BulkPusher], and [Sizer] that stores queued
// jobs in a SQL database table with columns id, queue, payload, attempts,
// reserved_at, available_at, and created_at. Multiple workers can share the
// table safely, and each job is claimed by only one worker at a time.
type DatabaseDriver struct {
	conn  *db.DB
	table string
}

// NewDatabaseDriver returns a [*DatabaseDriver] that stores jobs in table
// (typically "jobs") on conn.
func NewDatabaseDriver(conn *db.DB, table string) *DatabaseDriver {
	if conn != nil {
		conn = conn.Writer()
	}

	return &DatabaseDriver{conn: conn, table: table}
}

func (d *DatabaseDriver) row(queue string, payload []byte, available, created time.Time) db.Values {
	return db.Values{"queue": queue, "payload": string(payload), "attempts": 0, "available_at": available, "created_at": created}
}

// Push inserts payload into the jobs table so it becomes available on queue
// after delay.
func (d *DatabaseDriver) Push(ctx context.Context, queue string, payload []byte, delay time.Duration) error {
	now := scope.Now(ctx)

	return db.Table(d.table).On(d.conn).Insert(ctx, d.row(queue, payload, now.Add(max(delay, 0)), now))
}

// PushBulk inserts payloads into the jobs table in batches so they are
// immediately available on queue.
func (d *DatabaseDriver) PushBulk(ctx context.Context, queue string, payloads [][]byte) error {
	now := scope.Now(ctx)
	batchSize := bulkRows
	if d.conn != nil && d.conn.Dialect() == db.SQLServer {
		batchSize = 400
	}
	for chunk := range slices.Chunk(payloads, batchSize) {
		rows := make([]db.Values, len(chunk))
		for i, payload := range chunk {
			rows[i] = d.row(queue, payload, now, now)
		}
		if err := db.Table(d.table).On(d.conn).Insert(ctx, rows...); err != nil {
			return err
		}
	}

	return nil
}

// available selects the jobs a worker may take now: those due and not
// reserved, and those whose reservation lapsed.
func available(now time.Time) func(q *db.Query) *db.Query {
	return func(q *db.Query) *db.Query {
		return q.WhereGroup(func(q *db.Query) *db.Query {
			return q.WhereNull("reserved_at").Where("available_at", "<=", now)
		}).OrWhere("reserved_at", "<=", now.Add(-Lease))
	}
}

type reservedRow struct {
	ID       int64
	Queue    string
	Payload  string
	Attempts int
}

func (d *DatabaseDriver) writer(ctx context.Context) *db.DB {
	if d.conn != nil {
		return d.conn
	}

	return db.From(ctx).Writer()
}

// Reserve claims the next available job from the first non-empty queue in
// queues using FOR UPDATE SKIP LOCKED (with UPDATE ... RETURNING on PostgreSQL
// and SQLite) so competing workers claim distinct rows without waiting on each
// other. It returns nil with a nil error when no job is available.
func (d *DatabaseDriver) Reserve(ctx context.Context, queues []string) (Reserved, error) {
	conn := d.writer(ctx)
	for _, queue := range queues {
		now := scope.Now(ctx)
		var (
			job Reserved
			err error
		)
		switch conn.Dialect() {
		case db.Postgres, db.SQLite, db.SQLServer:
			job, err = d.reserveReturning(ctx, conn, queue, now)
		default:
			job, err = d.reserveLocked(ctx, conn, queue, now)
		}
		if job != nil || err != nil {
			return job, err
		}
	}

	return nil, nil
}

func (d *DatabaseDriver) reserveReturning(ctx context.Context, conn *db.DB, queue string, now time.Time) (Reserved, error) {
	next := db.Table(d.table).On(conn).
		Select("id").
		Where("queue", "=", queue).
		WhereGroup(available(now)).
		OrderBy("id").
		Limit(1).
		SkipLocked()

	// Workers look every few seconds, so the debug log shows the query only
	// when it claims a job, not every empty poll.
	rows, err := db.Table(d.table).On(conn).
		Select("id", "queue", "payload", "attempts").
		Where("id", "=", next).
		UpdateReturning[[]reservedRow](querylog.QuietWhenEmpty(ctx), db.Values{
		"attempts":    db.Raw("attempts + 1"),
		"reserved_at": now,
	})
	if err != nil || len(rows) == 0 {
		return nil, err
	}

	row := rows[0]

	return &databaseJob{driver: d, id: row.ID, queue: row.Queue, payload: []byte(row.Payload), attempts: row.Attempts}, nil
}

func (d *DatabaseDriver) reserveLocked(ctx context.Context, conn *db.DB, queue string, now time.Time) (Reserved, error) {
	quiet := querylog.Quiet(ctx)
	tx, err := conn.Begin(quiet)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(context.WithoutCancel(quiet))
		}
	}()

	// Workers look every few seconds, so the debug log shows the queries that
	// claim a job, not every look.
	rows, err := db.Table(d.table).On(tx).
		Select("id", "queue", "payload", "attempts").
		Where("queue", "=", queue).
		WhereGroup(available(now)).
		OrderBy("id").
		Limit(1).
		SkipLocked().
		Get[reservedRow](quiet)
	if err != nil || len(rows) == 0 {
		return nil, err
	}

	row := rows[0]
	attempts := row.Attempts + 1
	if _, err := db.Table(d.table).On(tx).
		Where("id", "=", row.ID).
		Update(ctx, db.Values{"attempts": attempts, "reserved_at": now}); err != nil {
		return nil, err
	}
	if err := tx.Commit(quiet); err != nil {
		return nil, err
	}
	committed = true

	return &databaseJob{driver: d, id: row.ID, queue: row.Queue, payload: []byte(row.Payload), attempts: attempts}, nil
}

// attempt selects the job's row as long as its attempts are attempts, so a
// worker whose reservation lapsed and was taken leaves the row alone.
func (d *DatabaseDriver) attempt(id int64, attempts int) *db.Query {
	return db.Table(d.table).On(d.conn).Where("id", "=", id).Where("attempts", "=", attempts)
}

// Clear deletes all rows on queue and returns the number of deleted jobs.
func (d *DatabaseDriver) Clear(ctx context.Context, queue string) (int64, error) {
	return db.Table(d.table).On(d.conn).Where("queue", "=", queue).Delete(ctx)
}

// Sizes counts the pending, delayed, and reserved jobs on queue and looks up
// the oldest pending job's creation time.
func (d *DatabaseDriver) Sizes(ctx context.Context, queue string) (Sizes, error) {
	now := scope.Now(ctx)
	jobs := db.Table(d.table).On(d.conn).Where("queue", "=", queue)
	pending := jobs.WhereGroup(available(now))

	var sizes Sizes
	var err error
	count := func(q *db.Query) int64 {
		if err != nil {
			return 0
		}
		var n int
		n, err = q.Count(ctx)

		return int64(n)
	}
	sizes.Pending = count(pending)
	sizes.Delayed = count(jobs.WhereNull("reserved_at").Where("available_at", ">", now))
	sizes.Reserved = count(jobs.Where("reserved_at", ">", now.Add(-Lease)))
	if err != nil {
		return Sizes{}, err
	}
	oldest, err := pending.OrderBy("id").Limit(1).Pluck[time.Time](ctx, "created_at")
	if err != nil {
		return Sizes{}, err
	}
	if len(oldest) > 0 {
		sizes.OldestPending = oldest[0]
	}

	return sizes, nil
}

type databaseJob struct {
	driver   *DatabaseDriver
	id       int64
	queue    string
	payload  []byte
	attempts int
}

func (j *databaseJob) Queue() string   { return j.queue }
func (j *databaseJob) Payload() []byte { return j.payload }
func (j *databaseJob) Attempts() int   { return j.attempts }

func (j *databaseJob) Renew(ctx context.Context) (bool, error) {
	renewed, err := j.driver.attempt(j.id, j.attempts).WhereNotNull("reserved_at").
		Update(ctx, db.Values{"reserved_at": scope.Now(ctx)})

	return renewed > 0, err
}

func (j *databaseJob) Delete(ctx context.Context) (bool, error) {
	deleted, err := j.driver.attempt(j.id, j.attempts).Delete(ctx)

	return deleted > 0, err
}

func (j *databaseJob) Release(ctx context.Context, delay time.Duration) (bool, error) {
	released, err := j.driver.attempt(j.id, j.attempts).
		Update(ctx, db.Values{"reserved_at": nil, "available_at": scope.Now(ctx).Add(max(delay, 0))})

	return released > 0, err
}
