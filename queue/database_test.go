package queue_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
	"go.laravel.com/queue"
	"go.laravel.com/queuetest"
)

const testJobsTable = "queuetest_jobs"

// eachDatabase runs test with a fresh jobs table on SQLite (file-backed so
// concurrent writers exercise real locking), and on PostgreSQL and MySQL when
// LARAVEL_TEST_POSTGRES_URL and LARAVEL_TEST_MYSQL_URL are set.
func eachDatabase(t *testing.T, test func(t *testing.T, conn *db.DB, driver *queue.DatabaseDriver)) {
	t.Helper()
	sqlitePath := filepath.Join(t.TempDir(), "queue.sqlite")
	for _, u := range []struct{ name, url string }{
		{"sqlite", "sqlite:" + sqlitePath},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	} {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			conn, err := db.Open(db.Config{URL: u.url}, sqlite.Driver, postgres.Driver, mysql.Driver, sqlserver.Driver)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			var create string
			switch conn.Dialect() {
			case db.Postgres:
				create = "create table " + testJobsTable + " (id bigserial primary key, queue varchar(255) not null, payload text not null, attempts integer not null default 0, reserved_at timestamp(6), available_at timestamp(6) not null, created_at timestamp(6) not null)"
			case db.MySQL, db.MariaDB:
				create = "create table " + testJobsTable + " (id bigint auto_increment primary key, queue varchar(255) not null, payload longtext not null, attempts int not null default 0, reserved_at datetime(6) null, available_at datetime(6) not null, created_at datetime(6) not null, index queuetest_jobs_queue_id_index (queue, id))"
			case db.SQLServer:
				create = "create table " + testJobsTable + " (id bigint identity(1,1) primary key, queue nvarchar(255) not null, payload nvarchar(max) not null, attempts int not null default 0, reserved_at datetime2(6) null, available_at datetime2(6) not null, created_at datetime2(6) not null, index queuetest_jobs_queue_id_index (queue, id))"
			default:
				create = "create table " + testJobsTable + " (id integer primary key autoincrement, queue varchar(255) not null, payload text not null, attempts integer not null default 0, reserved_at datetime, available_at datetime not null, created_at datetime not null)"
			}
			for _, statement := range []string{"drop table if exists " + testJobsTable, create} {
				if _, err := conn.Exec(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			}

			test(t, conn, queue.NewDatabaseDriver(conn, testJobsTable))
		})
	}
}

func TestTheDatabaseDriverKeepsTheDriverContract(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB, driver *queue.DatabaseDriver) {
		queuetest.TestDriver(t, driver)
	})
}

func TestADatabaseDriverWithoutAConnectionUsesTheContexts(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB, _ *queue.DatabaseDriver) {
		ctx := conn.Context(t.Context())
		driver := queue.NewDatabaseDriver(nil, testJobsTable)
		if err := driver.Push(ctx, "default", []byte("job"), 0); err != nil {
			t.Fatal(err)
		}

		job, err := driver.Reserve(ctx, []string{"default"})
		if err != nil || job == nil || string(job.Payload()) != "job" {
			t.Fatalf("Reserve returned %v, %v, want the job pushed through the context's connection", job, err)
		}
		if ok, err := job.Delete(ctx); !ok || err != nil {
			t.Errorf("Delete returned %t, %v, want true", ok, err)
		}
	})
}

func TestDatabaseDriverSkipsLockedJobs(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB, driver *queue.DatabaseDriver) {
		if conn.Dialect() == db.SQLite {
			t.Skip("SQLite has no row-level SKIP LOCKED")
		}

		ctx := t.Context()
		if err := driver.Push(ctx, "locked", []byte("first"), 0); err != nil {
			t.Fatal(err)
		}
		if err := driver.Push(ctx, "locked", []byte("second"), 0); err != nil {
			t.Fatal(err)
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rolledBack := false
		defer func() {
			if !rolledBack {
				_ = tx.Rollback(context.WithoutCancel(ctx))
			}
		}()

		type lockedRow struct {
			ID      int64
			Payload string
		}
		locked, err := db.Table(testJobsTable).On(tx).
			Select("id", "payload").
			Where("queue", "=", "locked").
			OrderBy("id").
			Limit(1).
			LockForUpdate().
			Get[lockedRow](ctx)
		if err != nil || len(locked) != 1 {
			t.Fatalf("LockForUpdate returned %v, %v, want 1 row", locked, err)
		}

		// With SKIP LOCKED, Reserve skips the row held by tx and immediately claims the second job.
		reserveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		job, err := driver.Reserve(reserveCtx, []string{"locked"})
		if err != nil {
			t.Fatalf("Reserve while first row is locked failed: %v", err)
		}
		if job == nil || string(job.Payload()) != "second" || job.Attempts() != 1 {
			t.Fatalf("Reserve returned %v, want second job on attempt 1", job)
		}

		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		rolledBack = true

		first, err := driver.Reserve(ctx, []string{"locked"})
		if err != nil || first == nil || string(first.Payload()) != "first" || first.Attempts() != 1 {
			t.Fatalf("Reserve after unlock returned %v, %v, want first job on attempt 1", first, err)
		}
	})
}
