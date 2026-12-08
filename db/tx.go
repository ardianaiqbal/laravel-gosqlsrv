package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/telemetry"
)

// Transaction executes fn inside a database transaction on ctx's connection,
// passing fn a context bound to that transaction. Queries, model writes, hooks,
// factories, and synchronous event listeners using that context all join the
// transaction:
//
//	err := db.Transaction(r, func(ctx context.Context) error {
//		if err := model.Create(ctx, &order); err != nil {
//			return err
//		}
//
//		return orders.ReserveStock(ctx, order)
//	})
//
// Transaction commits when fn returns nil, and rolls back when fn returns an
// error or panics (re-panicking after rollback). Inside an existing
// transaction, Transaction creates a savepoint so a failure in fn rolls back
// only its own writes and lets the outer transaction continue.
//
// Work that outlives fn, such as a goroutine started inside fn, must not use
// the transaction context after Transaction returns because queries on an ended
// transaction fail with [ErrTransactionEnded]. Pass [Outside] for work that
// must run independently, or schedule post-commit work with [AfterCommit].
//
// If a callback registered with [AfterCommit] fails after the commit succeeds,
// Transaction still returns nil because the database changes are already
// committed. It reports the failure as an [*AfterCommitError] to the
// application's error reporter, or logs it when ctx carries no application.
// Transaction panics if ctx carries no database connection.
func Transaction(ctx context.Context, fn func(ctx context.Context) error) error {
	return connection(ctx, "db.Transaction").attempt(ctx, 1, fn)
}

// TransactionValue executes fn inside a database transaction on ctx's
// connection like [Transaction] and returns fn's value when the transaction
// commits:
//
//	order, err := db.TransactionValue(r, func(ctx context.Context) (models.Order, error) {
//		return createOrder(ctx, input)
//	})
//
// If fn returns an error or committing fails, TransactionValue returns the zero
// value of T and that error. TransactionValue panics if ctx carries no database
// connection.
func TransactionValue[T any](ctx context.Context, fn func(ctx context.Context) (T, error)) (T, error) {
	return attemptValue(ctx, connection(ctx, "db.TransactionValue"), 1, fn)
}

// transaction runs fn in a transaction on d, as [Transaction] does.
func (d *DB) transaction(ctx context.Context, fn func(tx *DB) error) error {
	tx, err := d.Begin(ctx)
	if err != nil {
		return err
	}

	return d.complete(ctx, tx, fn)
}

// complete runs fn in tx, then commits tx, or rolls it back when fn fails
// or panics.
func (d *DB) complete(ctx context.Context, tx *DB, fn func(tx *DB) error) error {
	defer func() {
		if recovered := recover(); recovered != nil {
			_ = tx.Rollback(ctx)
			panic(recovered)
		}
	}()

	if err := fn(tx); err != nil {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil {
			return errors.Join(err, rollbackErr)
		}
		return err
	}

	err := tx.Commit(ctx)
	if held, ok := errors.AsType[*AfterCommitError](err); ok {
		// The data is committed, so the caller has nothing to undo or retry.
		d.report(ctx, held)

		return nil
	}

	return err
}

// report reports work that failed after a commit to the application that
// ctx carries, or logs it.
func (d *DB) report(ctx context.Context, err error) {
	if app, ok := scope.Find[interface {
		Report(ctx context.Context, err error)
	}](ctx); ok {
		app.Report(ctx, err)

		return
	}

	cmp.Or(d.logger, slog.Default()).ErrorContext(telemetry.LoggingError(ctx, err), err.Error())
}

// TransactionWithAttempts runs fn in a transaction like [Transaction] and
// retries it up to attempts times when the database returns a [Deadlock] or
// [LockTimeout] failure. Other errors and canceled contexts are not retried.
// Keep side effects that cannot safely repeat, such as sending emails, out of
// fn or defer them with [AfterCommit], which discards callbacks from failed
// attempts and does not retry after commit.
//
// Inside an existing transaction, fn runs once as a savepoint so any deadlock
// propagates to the outermost transaction, because MySQL rolls back the entire
// transaction on a deadlock. TransactionWithAttempts panics if ctx carries no
// database connection.
func TransactionWithAttempts(ctx context.Context, attempts int, fn func(ctx context.Context) error) error {
	return connection(ctx, "db.TransactionWithAttempts").attempt(ctx, attempts, fn)
}

// TransactionValueWithAttempts runs fn in a transaction like [TransactionValue]
// and retries it up to attempts times when the database returns a [Deadlock] or
// [LockTimeout] failure, matching [TransactionWithAttempts]. If every attempt
// fails, it returns the zero value of T and the final error.
// TransactionValueWithAttempts panics if ctx carries no database connection.
func TransactionValueWithAttempts[T any](ctx context.Context, attempts int, fn func(ctx context.Context) (T, error)) (T, error) {
	return attemptValue(ctx, connection(ctx, "db.TransactionValueWithAttempts"), attempts, fn)
}

// attempt runs fn in a transaction on d up to attempts times, while it
// fails with a deadlock or lock timeout. Inside a transaction, fn runs once,
// as a savepoint.
func (d *DB) attempt(ctx context.Context, attempts int, fn func(ctx context.Context) error) error {
	if d.tx != nil {
		attempts = 1
	}
	var err error
	for range max(attempts, 1) {
		err = d.transaction(ctx, func(tx *DB) error { return fn(tx.Context(ctx)) })
		if failure := FailureOf(err); failure != Deadlock && failure != LockTimeout || ctx.Err() != nil {
			return err
		}
	}

	return err
}

// attemptValue runs fn as [DB.attempt] does, and returns the value of the
// attempt that commits.
func attemptValue[T any](ctx context.Context, conn *DB, attempts int, fn func(ctx context.Context) (T, error)) (T, error) {
	var result T
	err := conn.attempt(ctx, attempts, func(ctx context.Context) error {
		var err error
		result, err = fn(ctx)
		return err
	})
	if err != nil {
		var zero T
		return zero, err
	}

	return result, nil
}

// Begin starts a transaction on d for callers that manage [DB.Commit] and
// [DB.Rollback] manually. Most application code should use [Transaction],
// which handles committing and rolling back on errors or panics. Calling Begin
// on an active transaction starts a savepoint.
func (d *DB) Begin(ctx context.Context) (*DB, error) {
	if err := d.usable(); err != nil {
		return nil, err
	}

	if d.tx != nil {
		// The savepoint holds this level while it's open, so this level's
		// other work waits rather than run inside the savepoint.
		release, err := d.hold(ctx, savepointHold)
		if err != nil {
			return nil, err
		}
		// The savepoint's statements don't guard this level, so a failed
		// statement on this level ends its aborted state here.
		d.guard(ctx)
		savepoint := d.child(transaction{Tx: d.tx.Tx, depth: d.tx.depth + 1, frame: &frame{parent: d.tx.frame}, releaseParent: release})
		hold, err := savepoint.tx.level.take(ctx, statementHold)
		if err != nil {
			release()
			return nil, err
		}
		savepointSQL := "savepoint " + savepoint.savepoint()
		if d.dialect == SQLServer {
			savepointSQL = "save transaction " + savepoint.savepoint()
		}
		if _, err := savepoint.execHeld(ctx, hold, savepointSQL); err != nil {
			release()
			return nil, err
		}

		return savepoint, nil
	}

	// A transaction runs on the writer, and may write.
	d.wrote(ctx)
	start := time.Now()
	sqlTx, err := d.pool.BeginTx(ctx, nil)
	if err := d.finish(ctx, "begin", start, err); err != nil {
		return nil, err
	}

	return d.child(transaction{Tx: sqlTx, depth: 1, frame: &frame{}}), nil
}

// A transaction is a transaction, or a savepoint that shares the *sql.Tx
// of the transaction it's in.
type transaction struct {
	*sql.Tx
	// depth is 1 for a transaction and more for a savepoint.
	depth int
	// level is the transaction's or savepoint's hold on the connection,
	// and releaseParent lets go of the parent's level that a savepoint
	// holds while it's open.
	level         *level
	releaseParent func()
	// frame holds the work waiting for the transaction to commit. A
	// transaction without one runs that work at once.
	frame *frame
	// ended is set once the transaction or savepoint commits or rolls
	// back.
	ended *atomic.Bool
	// outside is the connection the outermost transaction began on, which
	// Outside returns to. Nil for a transaction from AsCommitted, which
	// code under test stays in.
	outside *DB
	// statements holds the statements that PrepareContext prepares.
	statements *statements
	// guarding is set once guard's savepoint is open.
	guarding *bool
}

// child returns the transaction or savepoint t, begun from d.
func (d *DB) child(t transaction) *DB {
	t.level = newLevel()
	t.ended = new(atomic.Bool)
	t.guarding = new(bool)
	t.statements = new(statements)
	t.outside = d
	if d.tx != nil && d.tx.outside != nil {
		t.outside = d.tx.outside
	}

	return &DB{database: d.database, tx: &t}
}

// ErrTransactionEnded is returned when a query runs on a transaction that has
// already committed or rolled back, typically because a goroutine outlived a
// [Transaction] callback while retaining its context.
var ErrTransactionEnded = errors.New("db: the query ran on a transaction that has ended, so the work that ran it outlived the transaction: give work that outlives a transaction db.Outside(ctx), or run it after the commit with db.AfterCommit")

// usable returns the error that every query on d fails with, if any.
func (d *DB) usable() error {
	if d.err != nil {
		return d.err
	}
	if d.tx != nil && d.tx.ended.Load() {
		return ErrTransactionEnded
	}

	return nil
}

// Commit commits a transaction started with [DB.Begin], or releases a
// savepoint. When the outermost transaction commits, Commit runs any callbacks
// registered with [AfterCommit] in registration order and returns the first
// failure wrapped in an [*AfterCommitError]. Calling Commit on a connection
// pool or an already-ended transaction returns an error. Once Commit finishes,
// any further queries on d fail with [ErrTransactionEnded].
func (d *DB) Commit(ctx context.Context) error {
	if d.tx == nil {
		return errors.New("db: Commit needs a transaction, but this DB is a connection pool")
	}
	if err := d.usable(); err != nil {
		return err
	}

	release, err := d.hold(ctx, statementHold)
	if err != nil {
		return err
	}
	if d.tx.depth > 1 {
		if d.dialect == SQLServer {
			release()
			if err = ctx.Err(); err != nil {
				return errors.Join(err, d.Rollback(ctx))
			}
		} else {
			_, err = d.execHeld(ctx, release, "release savepoint "+d.savepoint())
			if err != nil {
				return errors.Join(err, d.Rollback(ctx))
			}
		}
	} else {
		d.guard(ctx)
		start := time.Now()
		commitErr := d.tx.Commit()
		release()
		err = d.finish(ctx, "commit", start, commitErr)
	}
	if err == nil {
		d.tx.frame.publishWrites()
	}
	d.end()
	if err != nil {
		return err
	}

	return d.tx.frame.commit()
}

// Rollback rolls back a transaction started with [DB.Begin], or rolls back
// writes made since a savepoint began, discarding any [AfterCommit] callbacks
// registered at that level. Calling Rollback on an already-ended transaction is
// a no-op; calling it on a connection pool returns an error.
func (d *DB) Rollback(ctx context.Context) error {
	if d.tx == nil {
		return errors.New("db: Rollback needs a transaction, but this DB is a connection pool")
	}
	if d.tx.ended.Load() {
		return nil
	}

	d.tx.frame.rollBack()
	if d.tx.depth > 1 {
		// The outer transaction can still commit after the child context is canceled.
		rollbackCtx := context.WithoutCancel(ctx)
		release, err := d.hold(rollbackCtx, statementHold)
		if err != nil {
			return err
		}
		if d.dialect == SQLServer {
			_, err = d.execHeld(rollbackCtx, release, "rollback transaction "+d.savepoint())
		} else {
			_, err = d.execHeld(rollbackCtx, func() {}, "rollback to savepoint "+d.savepoint())
			if err == nil {
				_, err = d.execHeld(rollbackCtx, func() {}, "release savepoint "+d.savepoint())
			}
			release()
		}
		d.end()
		return err
	}

	// database/sql's Rollback cancels the transaction's running statements
	// and waits for them, so it doesn't wait for the level.
	d.end()
	// A transaction whose context ended has already rolled back.
	start := time.Now()
	if err := d.tx.Rollback(); !errors.Is(err, sql.ErrTxDone) && !(d.dialect == SQLServer && d.driver.Code(err) == "3903") {
		return d.finish(ctx, "rollback", start, err)
	}

	return nil
}

// end ends the transaction or savepoint, and lets a savepoint's parent run
// its other work again.
func (d *DB) end() {
	d.tx.ended.Store(true)
	d.tx.statements.close()
	if d.tx.releaseParent != nil {
		d.tx.releaseParent()
	}
}

// guarded reports whether a failed statement on d leaves d usable, because d
// is a transaction with StatementSavepoints. A statement in a savepoint
// aborts it, as a statement in a transaction does without StatementSavepoints.
func (d *DB) guarded() bool {
	return d.statementSavepoints && d.tx != nil && d.tx.depth == 1
}

func (d *DB) savepoint() string {
	return fmt.Sprintf("laravel_%d", d.tx.depth)
}

// guard sets the savepoint that keeps a statement's failure to that
// statement, when d is a transaction, not a savepoint, with
// StatementSavepoints. A savepoint fails when the transaction is aborted, so
// the last statement failed: rolling back to the savepoint before it ends the
// aborted state. The last statement's error may arrive only as its rows are
// read, which is why the check runs before the next statement rather than
// after each one.
func (d *DB) guard(ctx context.Context) {
	if !d.guarded() {
		return
	}
	if !*d.tx.guarding {
		_, err := d.tx.ExecContext(ctx, "savepoint laravel_statement")
		*d.tx.guarding = err == nil
		return
	}
	if _, err := d.tx.ExecContext(ctx, "release savepoint laravel_statement; savepoint laravel_statement"); err != nil {
		_, _ = d.tx.ExecContext(ctx, "rollback to savepoint laravel_statement")
	}
}

// AfterCommit registers fn to run once ctx's outermost transaction commits, so
// side effects such as sending emails happen only after the database write is
// durable:
//
//	err := db.Transaction(r, func(ctx context.Context) error {
//		if err := model.Create(ctx, &order); err != nil {
//			return err
//		}
//
//		return db.AfterCommit(ctx, func(ctx context.Context) error {
//			return receipts.Send(ctx, order)
//		})
//	})
//
// Inside a savepoint, fn waits for the outermost transaction to commit, and
// rolling back either the savepoint or the outer transaction discards it.
// Outside a transaction, AfterCommit invokes fn immediately and returns its
// error. Registered callbacks run in registration order with ctx bound outside
// the transaction (see [Outside]), stopping at the first error. [Transaction]
// reports that error as an [*AfterCommitError] and returns nil, whereas
// [DB.Commit] returns it directly.
//
// AfterCommit returns an error if called on a transaction that has already
// rolled back.
func AfterCommit(ctx context.Context, fn func(ctx context.Context) error) error {
	ctx, conn := Outside(ctx), inside(ctx)
	if conn == nil || conn.tx == nil {
		return fn(ctx)
	}
	now, err := conn.tx.frame.hold(work{ctx: ctx, fn: fn})
	if err != nil || !now {
		return err
	}

	return fn(ctx)
}

// AsCommitted returns a shallow copy of the transaction d where [AfterCommit]
// callbacks run immediately instead of waiting for d to commit, and callbacks
// registered inside nested savepoints run when their savepoint is released.
// Test harnesses such as laraveltest.RefreshDatabase use AsCommitted so code
// under test sees its own post-commit hooks while running inside a test
// transaction that rolls back at the end of the test.
func (d *DB) AsCommitted() *DB {
	committed := *d.tx
	committed.frame = nil
	committed.outside = nil

	return &DB{database: d.database, tx: &committed}
}

// AfterCommitError wraps an error returned by an [AfterCommit] callback after
// the database transaction has already committed. Because the writes are
// durable, callers must not retry the transaction. [Transaction] reports this
// error to the application's error reporter, and [DB.Commit] returns it.
type AfterCommitError struct {
	// Err is the error returned by the failing callback.
	Err error
}

// Error returns a message indicating that the transaction committed before the
// callback failed.
func (e *AfterCommitError) Error() string {
	return "db: the transaction committed, but work that waited for the commit failed: " + e.Err.Error()
}

// Unwrap returns the underlying callback error.
func (e *AfterCommitError) Unwrap() error {
	return e.Err
}

// A frame is a transaction's or a savepoint's work waiting for the commit.
// A savepoint's frame hands its work to its parent when it's released.
type frame struct {
	parent *frame
	writes atomic.Pointer[scope.DatabaseWrites]

	mu    sync.Mutex
	state frameState
	work  []work
}

type frameState int

const (
	pending frameState = iota
	released
	committed
	rolledBack
)

type work struct {
	ctx context.Context
	fn  func(ctx context.Context) error
}

// hold keeps w until the commit. It reports whether w should run now,
// because no transaction waits, or the transaction has committed.
func (f *frame) hold(w work) (now bool, err error) {
	if f == nil {
		return true, nil
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	switch f.state {
	case pending:
		f.work = append(f.work, w)
		return false, nil
	case released:
		return f.parent.hold(w)
	case committed:
		return true, nil
	}

	return false, errors.New("db: AfterCommit needs a transaction that hasn't rolled back")
}

// publishWrites passes a savepoint's write to its parent before the parent
// can resume. Only the outermost commit publishes it to the request.
func (f *frame) publishWrites() {
	if f == nil {
		return
	}
	if writes := f.writes.Load(); writes != nil {
		if f.parent != nil {
			f.parent.writes.Store(writes)
		} else {
			writes.Written.Store(true)
		}
	}
}

// commit ends the frame's transaction or savepoint. The outermost one runs
// its work, and a savepoint hands it to its parent.
func (f *frame) commit() error {
	if f == nil {
		return nil
	}

	f.mu.Lock()
	held := f.work
	f.work = nil
	f.state = committed
	if f.parent != nil {
		f.state = released
	}
	f.mu.Unlock()

	for _, w := range held {
		now, err := f.parent.hold(w)
		if err == nil && now {
			err = w.fn(w.ctx)
		}
		if err != nil {
			return &AfterCommitError{Err: err}
		}
	}

	return nil
}

// rollBack discards the frame's work, unless it has already ended.
func (f *frame) rollBack() {
	if f == nil {
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state == pending {
		f.state = rolledBack
		f.work = nil
	}
}
