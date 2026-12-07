package db_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/db"
)

func createTable(name string) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		return db.From(ctx).Schema().Create(ctx, name, func(table *db.Blueprint) {
			table.ID()
			table.String("name").Nullable()
		})
	}
}

func TestMigrateRunsPendingMigrationsInNameOrderAndRecordsTheirBatch(t *testing.T) {
	eachIsolatedDatabase(t, func(t *testing.T, conn *db.DB, _ string) {
		ctx := conn.Context(t.Context())
		var started []string
		migrator := db.Migrator{
			DB: conn,
			// The posts migration refers to users, so it fails unless it
			// runs second.
			Migrations: []db.Migration{
				{Name: "2026_11_10_120100_create_posts_table", Run: func(ctx context.Context) error {
					return db.From(ctx).Schema().Create(ctx, "posts", func(table *db.Blueprint) {
						table.ID()
						table.ForeignID("user_id").Constrained()
					})
				}},
				{Name: "2026_11_10_120000_create_users_table", Run: createTable("users")},
			},
			Starting: func(name string) { started = append(started, name) },
		}

		if ran, err := migrator.Migrate(ctx); err != nil || ran != 2 {
			t.Fatalf("Migrate ran %d (%v), want 2", ran, err)
		}
		if diff := cmp.Diff([]string{"2026_11_10_120000_create_users_table", "2026_11_10_120100_create_posts_table"}, started); diff != "" {
			t.Errorf("started differ (-want +got):\n%s", diff)
		}

		// A second run has nothing to do, and a new migration runs in the
		// next batch.
		if ran, err := migrator.Migrate(ctx); err != nil || ran != 0 {
			t.Errorf("a second Migrate ran %d (%v), want 0", ran, err)
		}
		migrator.Migrations = append(migrator.Migrations[1:], db.Migration{Name: "2026_11_11_090000_create_tags_table", Run: createTable("tags")})
		if ran, err := migrator.Migrate(ctx); err != nil || ran != 1 {
			t.Fatalf("Migrate ran %d (%v), want 1", ran, err)
		}

		statuses, err := migrator.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := []db.MigrationStatus{
			{Name: "2026_11_10_120000_create_users_table", Batch: 1, Registered: true},
			{Name: "2026_11_10_120100_create_posts_table", Batch: 1},
			{Name: "2026_11_11_090000_create_tags_table", Batch: 2, Registered: true},
		}
		if diff := cmp.Diff(want, statuses); diff != "" {
			t.Errorf("statuses differ (-want +got):\n%s", diff)
		}

		type migrationRow struct {
			Migration string
			Batch     int
		}
		if records, err := db.Table("migrations").On(conn).OrderBy("id").Get[migrationRow](ctx); err != nil || len(records) != 3 || records[2].Migration != "2026_11_11_090000_create_tags_table" {
			t.Errorf("the migrations table holds %+v (%v)", records, err)
		}
	})
}

func TestAFailedMigrationLeavesNoRecord(t *testing.T) {
	eachIsolatedDatabase(t, func(t *testing.T, conn *db.DB, _ string) {
		ctx := conn.Context(t.Context())
		broken := errors.New("the backfill broke")
		migrator := db.Migrator{DB: conn, Migrations: []db.Migration{
			{Name: "2026_11_10_120000_create_users_table", Run: createTable("users")},
			{Name: "2026_11_10_130000_create_flights_table", Run: func(ctx context.Context) error {
				if err := createTable("flights")(ctx); err != nil {
					return err
				}

				return broken
			}},
			{Name: "2026_11_10_140000_create_tags_table", Run: createTable("tags")},
		}}

		ran, err := migrator.Migrate(ctx)
		if ran != 1 || !errors.Is(err, broken) || !strings.Contains(err.Error(), "migration `2026_11_10_130000_create_flights_table` failed") {
			t.Fatalf("Migrate ran %d and failed with %v", ran, err)
		}

		statuses, err := migrator.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if statuses[1].Batch != 0 || statuses[2].Batch != 0 {
			t.Errorf("statuses are %+v, want the failed migration and the one after it pending", statuses)
		}

		// MySQL and MariaDB commit when a statement creates a table, so only
		// the databases with transactional DDL roll the table back.
		if conn.Dialect() != db.MySQL && conn.Dialect() != db.MariaDB {
			if has, err := conn.Schema().HasTable(ctx, "flights"); err != nil || has {
				t.Errorf("HasTable(flights) = %t (%v), want the failed migration rolled back", has, err)
			}
		}
	})
}

func TestMigrationsRunOnceWhenTwoProcessesMigrateAtOnce(t *testing.T) {
	eachIsolatedDatabase(t, func(t *testing.T, conn *db.DB, url string) {
		ctx := conn.Context(t.Context())
		if err := conn.Schema().Create(ctx, "runs", func(table *db.Blueprint) { table.String("migration") }); err != nil {
			t.Fatal(err)
		}

		// A second run of a migration either adds a row to runs or fails to
		// create a table that exists.
		migration := func(name string) db.Migration {
			return db.Migration{Name: name, Run: func(ctx context.Context) error {
				if err := db.Table("runs").Insert(ctx, db.Values{"migration": name}); err != nil {
					return err
				}
				time.Sleep(50 * time.Millisecond)

				return createTable("table_" + name[len(name)-1:])(ctx)
			}}
		}
		migrations := []db.Migration{migration("2026_11_10_120000_a"), migration("2026_11_10_120000_b")}

		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range 2 {
			process := open(t, url)
			wg.Go(func() {
				_, errs[i] = db.Migrator{DB: process, Migrations: migrations}.Migrate(ctx)
			})
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}

		runs, err := db.Table("runs").On(conn).OrderBy("migration").Pluck[string](ctx, "migration")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"2026_11_10_120000_a", "2026_11_10_120000_b"}, runs); diff != "" {
			t.Errorf("runs differ (-want +got):\n%s", diff)
		}
	})
}

func TestMigrateOnAPoolOfOneConnection(t *testing.T) {
	eachIsolatedDatabase(t, func(t *testing.T, _ *db.DB, url string) {
		conn, err := db.Open(db.Config{URL: url, MaxConnections: 1}, drivers...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		// The lock holds the pool's only connection, so a migration
		// waiting for another would wait forever.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		ran, err := db.Migrator{DB: conn, Migrations: []db.Migration{{Name: "2026_11_10_120000_create_users_table", Run: createTable("users")}}}.Migrate(ctx)
		switch {
		case conn.Dialect() == db.SQLite && (ran != 1 || err != nil):
			t.Errorf("Migrate ran %d with error %v, want 1", ran, err)
		case conn.Dialect() != db.SQLite && (err == nil || !strings.Contains(err.Error(), "two or more connections")):
			t.Errorf("Migrate ran %d with error %v, want one that asks for two connections", ran, err)
		}
	})
}

func TestSQLiteSkipsAMigrationThatRanWhileItWaitedForTheWriteLock(t *testing.T) {
	url := "sqlite:" + t.TempDir() + "/migrate.sqlite"
	migrations := []db.Migration{{Name: "2026_11_10_120000_create_users_table", Run: createTable("users")}}

	// The first process finds the migration pending, then waits while the
	// second one runs it.
	waiting, ranElsewhere := make(chan struct{}), make(chan struct{})
	first := db.Migrator{DB: open(t, url), Migrations: migrations, Starting: func(string) {
		close(waiting)
		<-ranElsewhere
	}}
	result := make(chan error)
	go func() {
		_, err := first.Migrate(t.Context())
		result <- err
	}()

	<-waiting
	if ran, err := (db.Migrator{DB: open(t, url), Migrations: migrations}).Migrate(t.Context()); err != nil || ran != 1 {
		t.Fatalf("the second process ran %d (%v), want 1", ran, err)
	}
	close(ranElsewhere)

	if err := <-result; err != nil {
		t.Errorf("the first process failed with %v, want it to skip the migration", err)
	}
}

func TestFreshDropsEveryTableThenMigrates(t *testing.T) {
	eachIsolatedDatabase(t, func(t *testing.T, conn *db.DB, _ string) {
		ctx := conn.Context(t.Context())
		create(t, conn, "parents", func(table *db.Blueprint) { table.ID() })
		create(t, conn, "children", func(table *db.Blueprint) {
			table.ID()
			table.ForeignID("parent_id").Constrained()
		})
		var parent int64
		if conn.Dialect() == db.SQLServer {
			if err := db.Transaction(ctx, func(ctx context.Context) error {
				if _, err := db.From(ctx).Exec(ctx, "set identity_insert [parents] on"); err != nil {
					return err
				}
				var err error
				parent, err = db.Table("parents").InsertGetID(ctx, db.Values{"id": 1})
				if err != nil {
					return err
				}
				_, err = db.From(ctx).Exec(ctx, "set identity_insert [parents] off")
				return err
			}); err != nil {
				t.Fatal(err)
			}
		} else {
			var err error
			parent, err = db.Table("parents").On(conn).InsertGetID(ctx, db.Values{"id": 1})
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Table("children").On(conn).Insert(ctx, db.Values{"parent_id": parent}); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, "create view parent_ids as select id from parents"); err != nil {
			t.Fatal(err)
		}

		migrator := db.Migrator{DB: conn, Migrations: []db.Migration{{Name: "2026_11_10_120000_create_users_table", Run: createTable("users")}}}
		if ran, err := migrator.Fresh(ctx); err != nil || ran != 1 {
			t.Fatalf("Fresh ran %d (%v), want 1", ran, err)
		}

		for table, want := range map[string]bool{"parents": false, "children": false, "users": true, "migrations": true} {
			if has, err := conn.Schema().HasTable(ctx, table); err != nil || has != want {
				t.Errorf("HasTable(%s) = %t (%v), want %t", table, has, err, want)
			}
		}
		if _, err := conn.Exec(ctx, "select * from parent_ids"); err == nil {
			t.Error("the view outlived Fresh")
		}
	})
}

func TestMigrateReportsWorkThatFailedAfterAMigrationCommitted(t *testing.T) {
	eachIsolatedDatabase(t, func(t *testing.T, _ *db.DB, url string) {
		var log bytes.Buffer
		conn, err := db.Open(db.Config{URL: url, Logger: slog.New(slog.NewTextHandler(&log, nil))}, drivers...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		notify := func(ctx context.Context) error {
			return db.AfterCommit(ctx, func(context.Context) error { return errors.New("the mailer is down") })
		}
		migrator := db.Migrator{DB: conn, Migrations: []db.Migration{
			{Name: "2026_11_10_120000_notify_admins", Run: notify},
			{Name: "2026_11_10_130000_create_flights_table", Run: createTable("flights")},
		}}

		// The first migration committed, so migrate goes on to the next.
		if ran, err := migrator.Migrate(t.Context()); ran != 2 || err != nil {
			t.Fatalf("Migrate ran %d with error %v, want 2", ran, err)
		}
		if !strings.Contains(log.String(), "the mailer is down") {
			t.Errorf("the log is %q, want the failure after the commit reported", log.String())
		}
	})
}

func TestNoTransactionMigrationsRunOnThePool(t *testing.T) {
	eachIsolatedDatabase(t, func(t *testing.T, conn *db.DB, _ string) {
		var inTransaction []bool
		run := func(ctx context.Context) error {
			inTransaction = append(inTransaction, db.InTransaction(ctx))
			return nil
		}
		migrator := db.Migrator{DB: conn, Migrations: []db.Migration{
			{Name: "2026_11_10_120000_a", Run: run},
			{Name: "2026_11_10_120000_b", Run: run, NoTransaction: true},
		}}

		if _, err := migrator.Migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]bool{true, false}, inTransaction); diff != "" {
			t.Errorf("InTransaction differs (-want +got):\n%s", diff)
		}
	})
}

func TestSQLiteMigrationsChangeTablesThatOthersReferTo(t *testing.T) {
	conn := open(t, "sqlite:"+t.TempDir()+"/migrate.sqlite")
	ctx := conn.Context(t.Context())
	migrations := []db.Migration{
		{Name: "2026_11_10_120000_create_tables", Run: func(ctx context.Context) error {
			if err := createTable("users")(ctx); err != nil {
				return err
			}

			return db.From(ctx).Schema().Create(ctx, "posts", func(table *db.Blueprint) {
				table.ID()
				table.ForeignID("user_id").Constrained().CascadeOnDelete()
			})
		}},
	}
	if _, err := (db.Migrator{DB: conn, Migrations: migrations}).Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	user, err := db.Table("users").On(conn).InsertGetID(ctx, db.Values{"name": "Taylor"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Table("posts").On(conn).Insert(ctx, db.Values{"user_id": user}); err != nil {
		t.Fatal(err)
	}

	migrations = append(migrations, db.Migration{Name: "2026_11_10_130000_require_names", Run: func(ctx context.Context) error {
		return db.From(ctx).Schema().Alter(ctx, "users", func(table *db.Blueprint) {
			table.String("name").Length(100).Change()
		})
	}})
	if _, err := (db.Migrator{DB: conn, Migrations: migrations}).Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	if count, err := db.Table("posts").On(conn).Count(ctx); err != nil || count != 1 {
		t.Errorf("%d posts (%v) after rebuilding users, want 1", count, err)
	}
}

func TestCreateDatabaseCreatesAMissingDatabase(t *testing.T) {
	for _, u := range databaseURLs(t)[1:] {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			createdURL := createDatabase(t, u.url)
			parsed, err := url.Parse(createdURL)
			if err != nil {
				t.Fatal(err)
			}
			baseName := strings.TrimPrefix(parsed.Path, "/")
			if qDB := parsed.Query().Get("database"); qDB != "" {
				baseName = qDB
			}
			name := "missing_" + baseName
			if q := parsed.Query(); q.Has("database") {
				q.Set("database", name)
				parsed.RawQuery = q.Encode()
			} else {
				parsed.Path = "/" + name
			}
			missing := parsed.String()
			t.Cleanup(func() {
				server := open(t, u.url)
				drop := "drop database if exists " + server.Dialect().Quote(name)
				if server.Dialect() == db.SQLServer {
					drop = "if db_id(N'" + name + "') is not null begin alter database " + server.Dialect().Quote(name) + " set single_user with rollback immediate; drop database " + server.Dialect().Quote(name) + "; end"
				}
				_, _ = server.Exec(context.Background(), drop)
			})

			conn := open(t, missing)
			if _, err := conn.Exec(t.Context(), "select 1"); db.FailureOf(err) != db.MissingDatabase {
				t.Fatalf("a missing database failed with %v, want MissingDatabase", err)
			}
			if err := db.CreateDatabase(t.Context(), db.Config{URL: missing}, drivers...); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Exec(t.Context(), "select 1"); err != nil {
				t.Errorf("the created database failed with %v", err)
			}
			if err := db.CreateDatabase(t.Context(), db.Config{URL: missing}, drivers...); err != nil {
				t.Errorf("creating it again failed with %v, want nil", err)
			}
		})
	}
}

func TestFreshOnPostgresDropsTypesRoutinesAndSequencesSoADumpLoadsAgain(t *testing.T) {
	if os.Getenv("LARAVEL_TEST_POSTGRES_URL") == "" {
		t.Skip("no database URL is set")
	}
	conn := open(t, createDatabase(t, os.Getenv("LARAVEL_TEST_POSTGRES_URL")))
	ctx := conn.Context(t.Context())

	// Raw SQL creates each object without "if not exists", so a second
	// run fails unless Fresh dropped the first.
	objects := db.Migration{Name: "2026_11_10_120000_create_objects", Run: func(ctx context.Context) error {
		for _, statement := range []string{
			"create extension if not exists citext",
			"create type mood as enum ('happy', 'sad')",
			"create domain positive as integer check (value > 0)",
			"create function add_one(i positive) returns integer language sql as 'select i + 1'",
			"create sequence tickets",
			"create table people (id bigserial primary key, email citext not null, mood mood, age positive)",
		} {
			if _, err := db.From(ctx).Exec(ctx, statement); err != nil {
				return err
			}
		}

		return nil
	}}
	migrator := db.Migrator{DB: conn, Migrations: []db.Migration{objects}}
	for range 2 {
		if _, err := migrator.Fresh(ctx); err != nil {
			t.Fatalf("Fresh: %v", err)
		}
	}

	if _, err := exec.LookPath("pg_dump"); err != nil {
		t.Skip("pg_dump isn't installed")
	}
	path := filepath.Join(t.TempDir(), "postgres-schema.sql")
	if err := conn.DumpSchema(ctx, path, false); err != nil {
		t.Fatal(err)
	}
	dump, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// The dump squashes the migration, and loads after Fresh drops what it
	// creates.
	squashed := db.Migrator{DB: conn, Schema: &db.SchemaDump{Path: "postgres-schema.sql", Contents: dump}}
	if ran, err := squashed.Fresh(ctx); err != nil || ran != 0 {
		t.Fatalf("Fresh with the dump ran %d (%v), want 0", ran, err)
	}
	query := `select concat_ws(' ',
		(select count(*) from pg_type where typname in ('mood', 'positive')),
		add_one(1), nextval('tickets'),
		(select count(*) from migrations),
		(select count(*) from pg_extension where extname = 'citext'))`
	if got, err := conn.Select[string](ctx, query); err != nil || len(got) != 1 || got[0] != "2 2 1 1 1" {
		t.Errorf("after loading the dump, %s = %v (%v), want 2 2 1 1 1", query, got, err)
	}
	if err := db.Table("people").On(conn).Insert(ctx, db.Values{"email": "Taylor@Laravel.com", "mood": "happy", "age": 40}); err != nil {
		t.Error(err)
	}
}

func TestFreshAndDropAllTablesOnPostgresKeepExtensionObjects(t *testing.T) {
	if os.Getenv("LARAVEL_TEST_POSTGRES_URL") == "" {
		t.Skip("no database URL is set")
	}
	dbURL := createDatabase(t, os.Getenv("LARAVEL_TEST_POSTGRES_URL"))
	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	conn := open(t, dbURL+sep+"search_path=public,extra")
	ctx := conn.Context(t.Context())

	setup := func(t *testing.T) {
		t.Helper()
		for _, statement := range []string{
			"create schema if not exists extra",
			"create extension if not exists pg_buffercache",
			"create table public.spatial_ref_sys (id int)",
			"create table extra.notes (id int)",
			"create table public.events (id int) partition by range (id)",
			"create table public.events_2026 partition of public.events for values from (1) to (100)",
			"create view public.user_ids as select id from public.spatial_ref_sys",
			"create materialized view public.user_id_mv as select id from public.user_ids",
			"create materialized view public.standalone_mv as select 1 as one",
			"create materialized view public.buffercache_count as select count(*) as total from pg_buffercache",
			"create or replace function public.add_ints(int, int) returns int language sql immutable as 'select $1 + $2'",
			"drop aggregate if exists public.sum_ints(int)",
			"create aggregate public.sum_ints(int) (sfunc = public.add_ints, stype = int, initcond = '0')",
		} {
			if _, err := conn.Exec(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}

	setup(t)
	if err := conn.Schema().DropAllTables(ctx); err != nil {
		t.Fatalf("DropAllTables: %v", err)
	}
	remainingRelations, err := conn.Select[int64](ctx, `select count(*) from pg_class c join pg_namespace n on n.oid = c.relnamespace
		where n.nspname in ('public', 'extra')
		and c.relname in ('spatial_ref_sys', 'notes', 'events', 'events_2026', 'user_ids', 'user_id_mv', 'standalone_mv', 'buffercache_count')`)
	if err != nil || len(remainingRelations) != 1 || remainingRelations[0] != 0 {
		t.Fatalf("after DropAllTables, remaining relations = %v (%v), want [0]", remainingRelations, err)
	}
	extViews, err := conn.Select[string](ctx, `select viewname from pg_views where schemaname = 'public' and viewname = 'pg_buffercache'`)
	if err != nil || len(extViews) != 1 {
		t.Fatalf("after DropAllTables, pg_buffercache views = %v (%v), want 1", extViews, err)
	}
	aggregates, err := conn.Select[int64](ctx, `select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
		where n.nspname = 'public' and p.proname = 'sum_ints'`)
	if err != nil || len(aggregates) != 1 || aggregates[0] != 1 {
		t.Fatalf("after DropAllTables, sum_ints count = %v (%v), want [1]", aggregates, err)
	}

	setup(t)
	migrator := db.Migrator{DB: conn, Migrations: []db.Migration{{Name: "2026_11_10_120000_create_users_table", Run: createTable("users")}}}
	for range 2 {
		if ran, err := migrator.Fresh(ctx); err != nil || ran != 1 {
			t.Fatalf("Fresh ran %d (%v), want 1", ran, err)
		}
	}
	remaining, err := conn.Select[int64](ctx, `select (select count(*) from pg_class c join pg_namespace n on n.oid = c.relnamespace
			where n.nspname in ('public', 'extra')
			and c.relname in ('spatial_ref_sys', 'notes', 'events', 'events_2026', 'user_ids', 'user_id_mv', 'standalone_mv', 'buffercache_count'))
		+ (select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
			where n.nspname = 'public' and p.proname in ('add_ints', 'sum_ints'))`)
	if err != nil || len(remaining) != 1 || remaining[0] != 0 {
		t.Fatalf("after Fresh, remaining user objects = %v (%v), want [0]", remaining, err)
	}
	extViews, err = conn.Select[string](ctx, `select viewname from pg_views where schemaname = 'public' and viewname = 'pg_buffercache'`)
	if err != nil || len(extViews) != 1 {
		t.Fatalf("after Fresh, pg_buffercache views = %v (%v), want 1", extViews, err)
	}
}
