package cache

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/internal/scope"
)

// DatabaseStore stores cache entries and distributed locks in database tables
// shared across application servers, implementing [PruningStore].
//
// The values table expects key, value, and expiration columns; the locks table
// expects key, owner, and expiration columns, with expiration stored as a
// timestamp. The tables may live on different connections. Expiration times
// round up to the timestamp precision of the table's connection so entries
// live at least their requested TTL.
//
// DatabaseStore prunes expired rows automatically about once an hour on writes.
// When called inside a transaction on the values table's connection, value
// writes join the transaction and roll back with it. Locks stay outside the
// caller's transaction, except on SQLite, so a rollback doesn't release them.
type DatabaseStore struct {
	conn      *db.DB
	table     string
	lockConn  *db.DB
	lockTable string
	// pruned is when expired rows were last deleted, in Unix seconds.
	pruned atomic.Int64
}

// NewDatabaseStore creates a [DatabaseStore] that keeps cached values in table
// on conn and distributed locks in lockTable on lockConn, such as "cache" and
// "cache_locks". Pass the same connection twice to keep both tables together.
func NewDatabaseStore(conn *db.DB, table string, lockConn *db.DB, lockTable string) *DatabaseStore {
	d := &DatabaseStore{conn: conn, table: table, lockConn: lockConn, lockTable: lockTable}
	d.pruned.Store(time.Now().Unix())

	return d
}

// Get returns the raw bytes stored under key, or nil if the key is missing or
// has expired.
func (d *DatabaseStore) Get(ctx context.Context, key string) ([]byte, error) {
	type cacheRow struct {
		Value      string
		Expiration time.Time
	}
	rows, err := d.values(ctx).Select("value", "expiration").Where("key", "=", key).Get[cacheRow](ctx)
	if err != nil || len(rows) == 0 || !rows[0].Expiration.After(scope.Now(ctx)) {
		return nil, err
	}

	return []byte(rows[0].Value), nil
}

// Put upserts value under key with an expiration of ttl from now.
func (d *DatabaseStore) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	now := scope.Now(ctx)
	row := db.Values{"key": key, "value": string(value), "expiration": expiration(d.conn, now, ttl)}
	if _, err := d.values(ctx).Upsert(ctx, []db.Values{row}, []string{"key"}, nil); err != nil {
		return err
	}
	d.prune(ctx, now)

	return nil
}

// CompareAndSwap atomically replaces key with value for ttl if the current
// unexpired row matches old, or if old is nil and no unexpired row exists. It
// reports whether the swap succeeded.
func (d *DatabaseStore) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	now := scope.Now(ctx)
	expires := expiration(d.conn, now, ttl)
	update := db.Values{"value": string(value), "expiration": expires}

	if old == nil {
		inserted, err := d.values(ctx).InsertOrIgnore(ctx, db.Values{"key": key, "value": string(value), "expiration": expires})
		if err != nil || inserted > 0 {
			return inserted > 0, err
		}

		// The key has a row, which may have expired and may be replaced.
		replaced, err := d.values(ctx).Where("key", "=", key).Where("expiration", "<=", now).Update(ctx, update)
		if err != nil || replaced == 0 {
			return false, err
		}
		d.prune(ctx, now)

		return true, nil
	}

	// A MySQL or SQL Server text column compares by its collation, which may
	// ignore case and accents, and the swap must match the exact bytes.
	var current any = string(old)
	switch d.conn.Dialect() {
	case db.MySQL, db.MariaDB:
		current = db.Raw("cast(? as binary)", string(old))
	case db.SQLServer:
		current = db.Raw("? collate Latin1_General_BIN2", string(old))
	}
	live := d.values(ctx).Where("key", "=", key).Where("value", "=", current).Where("expiration", ">", now)
	swapped, err := live.Update(ctx, update)

	return swapped > 0, err
}

// Increment atomically adds by to an existing unexpired integer entry inside a
// row-locked transaction and returns the new total and true. If the key is
// missing or expired, Increment returns 0, false, nil. If the stored value is
// not an integer, Increment returns [ErrNotInteger].
func (d *DatabaseStore) Increment(ctx context.Context, key string, by int64) (int64, bool, error) {
	var total int64
	var found bool
	err := db.Transaction(d.conn.Within(ctx).Context(ctx), func(ctx context.Context) error {
		rows, err := db.Table(d.table).Where("key", "=", key).Where("expiration", ">", scope.Now(ctx)).LockForUpdate().Pluck[string](ctx, "value")
		if err != nil || len(rows) == 0 {
			return err
		}

		value, n, err := incremented([]byte(rows[0]), by)
		if err != nil {
			return err
		}
		total, found = n, true
		_, err = db.Table(d.table).Where("key", "=", key).Update(ctx, db.Values{"value": string(value)})

		return err
	})

	return total, found, err
}

// Forget deletes the row for key from the cache table.
func (d *DatabaseStore) Forget(ctx context.Context, key string) error {
	_, err := d.values(ctx).Where("key", "=", key).Delete(ctx)

	return err
}

// Flush deletes every row from the cache values table.
func (d *DatabaseStore) Flush(ctx context.Context) error {
	_, err := d.values(ctx).Delete(ctx)

	return err
}

// AcquireLock inserts a lock row for owner with expiration ttl, or takes over
// an existing row that has expired or is already held by owner. It reports
// whether owner now holds the lock.
func (d *DatabaseStore) AcquireLock(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	now := scope.Now(ctx)
	expires := expiration(d.lockConn, now, ttl)

	inserted, err := d.locks(ctx).InsertOrIgnore(ctx, db.Values{"key": name, "owner": owner, "expiration": expires})
	if err != nil || inserted > 0 {
		return inserted > 0, err
	}

	taken, err := d.locks(ctx).
		Where("key", "=", name).
		WhereGroup(func(q *db.Query) *db.Query {
			return q.Where("owner", "=", owner).OrWhere("expiration", "<=", now)
		}).
		Update(ctx, db.Values{"owner": owner, "expiration": expires})
	if err != nil || taken == 0 {
		return false, err
	}
	d.prune(ctx, now)

	return true, nil
}

// ReleaseLock deletes the unexpired lock row for name when held by owner, or
// unconditionally when owner is empty. It reports whether a lock was deleted.
func (d *DatabaseStore) ReleaseLock(ctx context.Context, name, owner string) (bool, error) {
	q := d.locks(ctx).Where("key", "=", name).Where("expiration", ">", scope.Now(ctx))
	if owner != "" {
		q = q.Where("owner", "=", owner)
	}
	deleted, err := q.Delete(ctx)

	return deleted > 0, err
}

// LockOwner returns the current owner of the unexpired lock for name, or an
// empty string if the lock is not held.
func (d *DatabaseStore) LockOwner(ctx context.Context, name string) (string, error) {
	owners, err := d.locks(ctx).Where("key", "=", name).Where("expiration", ">", scope.Now(ctx)).Pluck[string](ctx, "owner")
	if err != nil || len(owners) == 0 {
		return "", err
	}

	return owners[0], nil
}

// Prune deletes all expired rows from both the cache and lock tables.
func (d *DatabaseStore) Prune(ctx context.Context) error {
	now := scope.Now(ctx)
	d.pruned.Store(now.Unix())

	return d.deleteExpired(ctx, now)
}

// prune deletes expired values and locks when an hour has passed since it
// last did. Of several writes that find the hour has passed, one prunes.
// Pruning is housekeeping that the write it follows doesn't depend on, so
// a failure waits for the next hour's try rather than failing the write.
func (d *DatabaseStore) prune(ctx context.Context, now time.Time) {
	last := d.pruned.Load()
	if now.Unix()-last < 3600 || !d.pruned.CompareAndSwap(last, now.Unix()) {
		return
	}

	_ = d.deleteExpired(ctx, now)
}

func (d *DatabaseStore) deleteExpired(ctx context.Context, now time.Time) error {
	_, valuesErr := d.values(ctx).Where("expiration", "<=", now).Delete(ctx)
	_, locksErr := d.locks(ctx).Where("expiration", "<=", now).Delete(ctx)

	return errors.Join(valuesErr, locksErr)
}

// values returns a query on the values table, which joins a transaction
// open on the values connection.
func (d *DatabaseStore) values(ctx context.Context) *db.Query {
	return db.Table(d.table).On(d.conn.Within(ctx))
}

// expiration returns when a row written now on conn with ttl expires. It
// rounds up to conn's precision, which would otherwise truncate the time and
// shorten the row's life.
func expiration(conn *db.DB, now time.Time, ttl time.Duration) time.Time {
	expires := now.Add(ttl)
	if truncated := expires.Truncate(conn.TimePrecision()); !truncated.Equal(expires) {
		return truncated.Add(conn.TimePrecision())
	}

	return expires
}

// locks returns a query on the lock table. It runs outside any transaction
// open on the lock connection, so other connections see a lock while it's held
// and a rollback doesn't release it. SQLite allows one writer, so a lock taken
// outside a transaction that has written would wait for that transaction to
// end; there, locks join the transaction, and other processes can't write
// until it ends anyway.
func (d *DatabaseStore) locks(ctx context.Context) *db.Query {
	if d.lockConn.Dialect() == db.SQLite {
		return db.Table(d.lockTable).On(d.lockConn.Within(ctx))
	}

	return db.Table(d.lockTable).On(d.lockConn)
}
