package laraveltest_test

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

var migrations = []db.Migration{
	{Name: "2026_11_10_120000_create_laraveltest_flights_table", Run: func(ctx context.Context) error {
		return db.From(ctx).Schema().Create(ctx, "laraveltest_flights", func(table *db.Blueprint) {
			table.ID()
			table.String("name").Unique()
			table.String("status").Nullable()
		})
	}},
	{Name: "2026_11_18_120000_create_laraveltest_events_table", Run: func(ctx context.Context) error {
		return db.From(ctx).Schema().Create(ctx, "laraveltest_events", func(table *db.Blueprint) {
			table.ID()
			table.String("name")
			table.Timestamps()
		})
	}},
}

// flights is an application that books flights, and books two at once in a
// transaction that fails when the second name is taken.
func flights(databaseURL string) laravel.Options {
	options := laravel.Options{
		Drivers:    []db.Driver{postgres.Driver, mysql.Driver, sqlite.Driver, sqlserver.Driver},
		Migrations: migrations,
		Config:     laraveltest.Config(),
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/flights", func(r *web.Request) *web.Response {
				var body struct {
					Name string `json:"name"`
				}
				if err := r.BindInto(&body); err != nil {
					return web.Fail(err)
				}
				err := db.Table("laraveltest_flights").Insert(r.Context(), db.Values{"name": body.Name, "status": nil})
				if err != nil {
					return web.Fail(err)
				}

				return web.NoContent()
			})
			route.Post("/pairs", func(r *web.Request) *web.Response {
				var body struct {
					First  string `json:"first"`
					Second string `json:"second"`
				}
				if err := r.BindInto(&body); err != nil {
					return web.Fail(err)
				}
				err := db.Transaction(r, func(ctx context.Context) error {
					for _, name := range []any{body.First, body.Second} {
						if err := db.Table("laraveltest_flights").Insert(ctx, db.Values{"name": name, "status": "paired"}); err != nil {
							return err
						}
					}

					return nil
				})
				if db.IsUniqueViolation(err) {
					return web.Abort(409)
				}
				if err != nil {
					return web.Fail(err)
				}

				return web.NoContent()
			})
			// /bookings books a flight once, and reports a taken name as
			// a duplicate. With "savepoint", the insert runs in a nested
			// transaction, which PostgreSQL needs to carry on after it fails.
			route.Post("/bookings", func(r *web.Request) *web.Response {
				var body struct {
					Name      string `json:"name"`
					Savepoint any    `json:"savepoint"`
				}
				if err := r.BindInto(&body); err != nil {
					return web.Fail(err)
				}
				duplicate := false
				err := db.Transaction(r, func(ctx context.Context) error {
					insert := func(ctx context.Context) error {
						return db.Table("laraveltest_flights").Insert(ctx, db.Values{"name": body.Name, "status": "booked"})
					}
					var err error
					if body.Savepoint != nil {
						err = db.Transaction(ctx, insert)
					} else {
						err = insert(ctx)
					}
					if db.IsUniqueViolation(err) {
						duplicate = true
						return nil
					}

					return err
				})
				if err != nil {
					return web.Fail(err)
				}
				if duplicate {
					return web.Text("duplicate")
				}

				return web.Text("booked")
			})
		}},
	}
	options.Config.Database.URL = databaseURL

	return options
}

func eachDatabase(t *testing.T, test func(t *testing.T, databaseURL string)) {
	for _, u := range []struct{ name, url string }{
		{"sqlite", "sqlite::memory:"},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	} {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}

			test(t, u.url)
		})
	}
}

func TestRefreshDatabaseRollsBackEachClientsWrites(t *testing.T) {
	eachDatabase(t, func(t *testing.T, databaseURL string) {
		first := laraveltest.New(t, flights(databaseURL), laraveltest.RefreshDatabase)
		first.PostJSON("/api/flights", map[string]any{"name": "LAX"}).AssertNoContent()
		first.AssertDatabaseHas("laraveltest_flights", db.Values{"name": "LAX", "status": nil}).
			AssertDatabaseMissing("laraveltest_flights", db.Values{"name": "JFK"}).
			AssertDatabaseCount("laraveltest_flights", 1)

		// Another client has a transaction of its own, which doesn't see
		// the first one's row.
		second := laraveltest.New(t, flights(databaseURL), laraveltest.RefreshDatabase)
		second.AssertDatabaseCount("laraveltest_flights", 0).AssertDatabaseEmpty("laraveltest_flights")
		second.PostJSON("/api/flights", map[string]any{"name": "JFK"}).AssertNoContent()
		first.AssertDatabaseMissing("laraveltest_flights", db.Values{"name": "JFK"})
	})
}

func TestRefreshDatabaseCallsTheQueryListener(t *testing.T) {
	eachDatabase(t, func(t *testing.T, databaseURL string) {
		var inserts atomic.Int64
		options := flights(databaseURL)
		options.QueryListener = func(_ context.Context, q db.ExecutedQuery) {
			if strings.HasPrefix(q.SQL, "insert into") && strings.Contains(q.SQL, "laraveltest_flights") {
				inserts.Add(1)
			}
		}
		client := laraveltest.New(t, options, laraveltest.RefreshDatabase)

		client.PostJSON("/api/flights", map[string]any{"name": "LAX"}).AssertNoContent()

		if got := inserts.Load(); got != 1 {
			t.Errorf("the query listener saw %d inserts, want 1", got)
		}
	})
}

func TestAHandlersTransactionIsASavepointInTheTestsTransaction(t *testing.T) {
	eachDatabase(t, func(t *testing.T, databaseURL string) {
		client := laraveltest.New(t, flights(databaseURL), laraveltest.RefreshDatabase)

		client.PostJSON("/api/pairs", map[string]any{"first": "SFO", "second": "ORD"}).AssertNoContent()
		// The second name is taken, so the savepoint rolls back SEA too,
		// and the test's transaction carries on.
		client.PostJSON("/api/pairs", map[string]any{"first": "SEA", "second": "SFO"}).AssertStatus(409)

		client.AssertDatabaseCount("laraveltest_flights", 2).
			AssertDatabaseMissing("laraveltest_flights", db.Values{"name": "SEA"})
	})
}

func TestATestCarriesOnAfterAStatementFails(t *testing.T) {
	eachDatabase(t, func(t *testing.T, databaseURL string) {
		client := laraveltest.New(t, flights(databaseURL), laraveltest.RefreshDatabase)

		client.PostJSON("/api/flights", map[string]any{"name": "LAX"}).AssertNoContent()
		client.PostJSON("/api/flights", map[string]any{"name": "LAX"}).AssertStatus(500)
		client.AssertDatabaseCount("laraveltest_flights", 1)

		_, err := db.Table("laraveltest_flights").InsertGetID(client.Context(), db.Values{"name": "LAX"})
		if !db.IsUniqueViolation(err) {
			t.Fatalf("inserting a taken name returned %v, want a unique violation", err)
		}
		client.PostJSON("/api/flights", map[string]any{"name": "JFK"}).AssertNoContent()
		client.AssertDatabaseCount("laraveltest_flights", 2)

		// A transaction that starts right after a failed statement, with no
		// query between them, carries on too.
		client.PostJSON("/api/flights", map[string]any{"name": "LAX"}).AssertStatus(500)
		client.PostJSON("/api/bookings", map[string]any{"name": "SEA"}).AssertOK().AssertSee("booked")
		client.AssertDatabaseCount("laraveltest_flights", 3)
	})
}

// On PostgreSQL, a failed statement aborts the transaction it runs in, so
// the handler's transaction fails to commit, as it does outside a test.
func TestAFailedStatementAbortsAHandlersTransactionAsItDoesOutsideATest(t *testing.T) {
	eachDatabase(t, func(t *testing.T, databaseURL string) {
		client := laraveltest.New(t, flights(databaseURL), laraveltest.RefreshDatabase)

		client.PostJSON("/api/bookings", map[string]any{"name": "LAX"}).AssertOK().AssertSee("booked")
		retried := client.PostJSON("/api/bookings", map[string]any{"name": "LAX"})
		if strings.HasPrefix(databaseURL, "postgres") {
			retried.AssertStatus(500)
		} else {
			retried.AssertOK().AssertSee("duplicate")
		}

		client.PostJSON("/api/bookings", map[string]any{"name": "LAX", "savepoint": "1"}).AssertOK().AssertSee("duplicate")
		client.PostJSON("/api/bookings", map[string]any{"name": "JFK"}).AssertOK().AssertSee("booked")
		client.AssertDatabaseCount("laraveltest_flights", 2)
	})
}

// servers runs test on each database server, with the URL and name of a
// database on it whose test copies it drops, now and when the test ends.
func servers(t *testing.T, name string, test func(t *testing.T, databaseURL, name string)) {
	for _, server := range []struct{ name, url string }{
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	} {
		t.Run(server.name, func(t *testing.T) {
			if server.url == "" {
				t.Skip("no database URL is set")
			}
			u, err := url.Parse(server.url)
			if err != nil {
				t.Fatal(err)
			}
			name := name + "_" + server.name
			if q := u.Query(); q.Has("database") {
				q.Set("database", name)
				u.RawQuery = q.Encode()
			} else {
				u.Path = "/" + name
			}
			dropCopies(t, server.url, name)

			test(t, u.String(), name)
		})
	}
}

// dropCopies drops the copies of the test database beside name, now and
// when the test ends.
func dropCopies(t *testing.T, serverURL, name string) {
	server, err := db.Open(db.Config{URL: serverURL}, postgres.Driver, mysql.Driver, sqlserver.Driver)
	if err != nil {
		t.Fatal(err)
	}
	drop := func() {
		for n := 1; n <= 3; n++ {
			dbName := fmt.Sprintf("%s_test_%d", name, n)
			statement := fmt.Sprintf("drop database if exists `%s`", dbName)
			switch server.Dialect() {
			case db.Postgres:
				statement = fmt.Sprintf(`drop database if exists "%s" with (force)`, dbName)
			case db.SQLServer:
				statement = fmt.Sprintf("if db_id(N'%s') is not null begin alter database %s set single_user with rollback immediate; drop database %s; end", dbName, server.Dialect().Quote(dbName), server.Dialect().Quote(dbName))
			}
			if _, err := server.Exec(context.Background(), statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	drop()
	t.Cleanup(func() {
		drop()
		_ = server.Close()
	})
}

func currentDatabase(t *testing.T, client *laraveltest.Client) string {
	ctx := client.Context()
	query := "select database()"
	switch db.From(ctx).Dialect() {
	case db.Postgres:
		query = "select current_database()"
	case db.SQLServer:
		query = "select db_name()"
	}
	name, err := db.From(ctx).SelectOne[string](ctx, query)
	if err != nil {
		t.Fatal(err)
	}

	return name
}

func TestRefreshDatabaseRebuildsACopyOfTheTestDatabase(t *testing.T) {
	servers(t, "laraveltest_app", func(t *testing.T, databaseURL, name string) {
		t.Setenv("DATABASE_URL", databaseURL)

		// An earlier run built the copy from a version of the migration
		// without the status column.
		copyURL := strings.Replace(databaseURL, name, name+"_test_1", 1)
		if err := db.CreateDatabase(t.Context(), db.Config{URL: copyURL}, postgres.Driver, mysql.Driver, sqlserver.Driver); err != nil {
			t.Fatal(err)
		}
		stale, err := db.Open(db.Config{URL: copyURL}, postgres.Driver, mysql.Driver, sqlserver.Driver)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Migrator{DB: stale, Migrations: []db.Migration{{Name: migrations[0].Name, Run: func(ctx context.Context) error {
			return db.From(ctx).Schema().Create(ctx, "laraveltest_flights", func(table *db.Blueprint) {
				table.ID()
				table.String("name")
			})
		}}}}.Migrate(t.Context())
		_ = stale.Close()
		if err != nil {
			t.Fatal(err)
		}

		client := laraveltest.New(t, flights(""), laraveltest.RefreshDatabase)
		client.PostJSON("/api/flights", map[string]any{"name": "LAX"}).AssertNoContent()
		client.AssertDatabaseHas("laraveltest_flights", db.Values{"name": "LAX", "status": nil})

		if got := currentDatabase(t, client); got != name+"_test_1" {
			t.Errorf("the test ran on %q, want %s_test_1", got, name)
		}
	})
}

// TestHelperHoldsATestDatabaseCopy is a test binary that claims a copy of
// the test database and holds it until its standard input closes, for
// TestRefreshDatabaseSkipsACopyAnotherBinaryHolds.
func TestHelperHoldsATestDatabaseCopy(t *testing.T) {
	if os.Getenv("LARAVELTEST_HOLD") == "" {
		t.Skip("run by TestRefreshDatabaseSkipsACopyAnotherBinaryHolds")
	}

	client := laraveltest.New(t, flights(""), laraveltest.RefreshDatabase)
	fmt.Println("holding", currentDatabase(t, client))
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestRefreshDatabaseSkipsACopyAnotherBinaryHolds(t *testing.T) {
	servers(t, "laraveltest_held", func(t *testing.T, databaseURL, name string) {
		t.Setenv("DATABASE_URL", databaseURL)

		holder := exec.Command(os.Args[0], "-test.run=^TestHelperHoldsATestDatabaseCopy$", "-test.count=1")
		holder.Env = append(os.Environ(), "LARAVELTEST_HOLD=1")
		release, err := holder.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		output, err := holder.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := holder.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = release.Close()
			_ = holder.Wait()
		})

		lines := bufio.NewScanner(output)
		var held string
		for lines.Scan() {
			if after, ok := strings.CutPrefix(lines.Text(), "holding "); ok {
				held = after
				break
			}
		}
		if held != name+"_test_1" {
			t.Fatalf("the other binary holds %q, want %s_test_1", held, name)
		}

		client := laraveltest.New(t, flights(""), laraveltest.RefreshDatabase)
		if got := currentDatabase(t, client); got != name+"_test_2" {
			t.Errorf("the test ran on %q, want %s_test_2, the copy no other binary holds", got, name)
		}
	})
}

func TestRefreshDatabaseRefusesAURLWithoutADatabase(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://postgres@127.0.0.1:1")

	failing := &recorder{TB: t}
	failing.run(func() { laraveltest.New(failing, flights(""), laraveltest.RefreshDatabase) })

	want := "laraveltest: DATABASE_URL names no database, so RefreshDatabase can't name a test database beside it: add one, such as postgres://postgres@127.0.0.1/laravel"
	if len(failing.failures) != 1 || failing.failures[0] != want {
		t.Errorf("the failures are %q, want %q", failing.failures, want)
	}
}

// recorder is a test that records its failures instead of failing.
type recorder struct {
	testing.TB
	failures []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, strings.TrimSpace(fmt.Sprintf(format, args...)))
}

func (r *recorder) Fatal(args ...any) {
	r.Errorf("%s", fmt.Sprint(args...))
	runtime.Goexit()
}

func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	runtime.Goexit()
}

// run calls f on a goroutine of its own, which a failure that Fatal records
// stops without stopping the test.
func (r *recorder) run(f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	<-done
}

func TestAFailedDatabaseAssertionShowsTheTablesRows(t *testing.T) {
	failing := &recorder{TB: t}
	client := laraveltest.New(failing, flights("sqlite::memory:"), laraveltest.RefreshDatabase)
	client.PostJSON("/api/flights", map[string]any{"name": "LAX"})

	client.AssertDatabaseHas("laraveltest_flights", db.Values{"name": "JFK"})
	client.AssertDatabaseMissing("laraveltest_flights", db.Values{"name": "LAX"})
	client.AssertDatabaseCount("laraveltest_flights", 3)
	client.AssertDatabaseEmpty("laraveltest_flights")

	want := []string{
		"no row in laraveltest_flights has name=JFK\nits first rows are:\n  id=1 name=LAX status=NULL",
		"1 rows in laraveltest_flights have name=LAX, want none\nits first rows are:\n  id=1 name=LAX status=NULL",
		"laraveltest_flights has 1 rows, want 3",
		"laraveltest_flights has 1 rows, want none\nits first rows are:\n  id=1 name=LAX status=NULL",
	}
	if len(failing.failures) != len(want) {
		t.Fatalf("the failures are %q, want %d", failing.failures, len(want))
	}
	for i := range want {
		if failing.failures[i] != want[i] {
			t.Errorf("failure %d is:\n%s\nwant:\n%s", i, failing.failures[i], want[i])
		}
	}
}

func TestOnConnectionAssertsOnANamedConnection(t *testing.T) {
	options := flights("sqlite::memory:")
	reporting := "sqlite:" + t.TempDir() + "/reporting.db"
	options.Config.Database.Connections = map[string]config.Connection{"reporting": {URL: reporting}}
	failing := &recorder{TB: t}
	client := laraveltest.New(failing, options, laraveltest.RefreshDatabase)
	client.PostJSON("/api/flights", map[string]any{"name": "LAX"})

	ctx := db.Connection(client.Context(), "reporting")
	if _, err := db.Exec(ctx, "create table audits (action text)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "insert into audits (action) values ('login')"); err != nil {
		t.Fatal(err)
	}

	client.OnConnection("reporting").
		AssertDatabaseHas("audits", db.Values{"action": "login"}).
		AssertDatabaseCount("audits", 1).
		AssertDatabaseEmpty("audits")
	client.AssertDatabaseCount("laraveltest_flights", 1)

	want := "audits has 1 rows, want none\nits first rows are:\n  action=login"
	if len(failing.failures) != 1 || failing.failures[0] != want {
		t.Errorf("the failures are %q, want only %q", failing.failures, want)
	}
}

// TestHelperClaimsACopyInABubble is a test binary whose first claim on a
// copy of the test database happens in a synctest bubble, for
// TestRefreshDatabaseClaimsACopyInABubble.
func TestHelperClaimsACopyInABubble(t *testing.T) {
	if os.Getenv("LARAVELTEST_BUBBLE") == "" {
		t.Skip("run by TestRefreshDatabaseClaimsACopyInABubble")
	}

	synctest.Test(t, func(t *testing.T) {
		client := laraveltest.New(t, flights(""), laraveltest.RefreshDatabase)
		client.PostJSON("/api/flights", map[string]any{"name": "LAX"}).AssertNoContent()

		time.Sleep(time.Hour)
		client.AssertDatabaseCount("laraveltest_flights", 1)
	})
}

func TestRefreshDatabaseClaimsACopyInABubble(t *testing.T) {
	servers(t, "laraveltest_bubble", func(t *testing.T, databaseURL, name string) {
		helper := exec.Command(os.Args[0], "-test.run=^TestHelperClaimsACopyInABubble$", "-test.count=1")
		helper.Env = append(os.Environ(), "LARAVELTEST_BUBBLE=1", "DATABASE_URL="+databaseURL)
		if output, err := helper.CombinedOutput(); err != nil {
			t.Fatalf("the test in a bubble failed: %v\n%s", err, output)
		}
	})
}

// TestHelperCountsTheFlights is a test binary that prints how many flights
// its copy of the test database has, for
// TestRefreshDatabaseKeepsTheCopyItsBinaryBuilt.
func TestHelperCountsTheFlights(t *testing.T) {
	if os.Getenv("LARAVELTEST_COUNT") == "" {
		t.Skip("run by TestRefreshDatabaseKeepsTheCopyItsBinaryBuilt")
	}

	client := laraveltest.New(t, flights(""), laraveltest.RefreshDatabase)
	n, err := db.Table("laraveltest_flights").Count(client.Context())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("flights", n)
}

func TestRefreshDatabaseKeepsTheCopyItsBinaryBuilt(t *testing.T) {
	servers(t, "laraveltest_kept", func(t *testing.T, databaseURL, name string) {
		count := func() string {
			helper := exec.Command(os.Args[0], "-test.run=^TestHelperCountsTheFlights$", "-test.count=1")
			helper.Env = append(os.Environ(), "LARAVELTEST_COUNT=1", "DATABASE_URL="+databaseURL)
			output, err := helper.CombinedOutput()
			if err != nil {
				t.Fatalf("the helper failed: %v\n%s", err, output)
			}
			for line := range strings.Lines(string(output)) {
				if after, ok := strings.CutPrefix(line, "flights "); ok {
					return strings.TrimSpace(after)
				}
			}
			t.Fatalf("the helper printed no count:\n%s", output)
			return ""
		}
		if got := count(); got != "0" {
			t.Fatalf("a new copy has %s flights, want 0", got)
		}

		// A row committed outside a test's transaction, which a rebuild
		// would drop.
		copyURL := strings.Replace(databaseURL, name, name+"_test_1", 1)
		conn, err := db.Open(db.Config{URL: copyURL}, postgres.Driver, mysql.Driver, sqlserver.Driver)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := db.Table("laraveltest_flights").On(conn).Insert(t.Context(), db.Values{"name": "LAX"}); err != nil {
			t.Fatal(err)
		}
		if got := count(); got != "1" {
			t.Errorf("the same binary found %s flights, want 1: it rebuilt the copy it built itself", got)
		}

		if _, err := conn.Exec(t.Context(), "update laraveltest_build set binary_sha256 = 'an earlier binary'"); err != nil {
			t.Fatal(err)
		}
		if got := count(); got != "0" {
			t.Errorf("after the binary changed, the copy has %s flights, want 0: it wasn't rebuilt", got)
		}
	})
}

// seeded is the flights application with an airports seeder, which counts
// its runs.
func seeded(databaseURL string, runs *atomic.Int32) laravel.Options {
	options := flights(databaseURL)
	options.Seeders = []laravel.Seeder{{Name: "airports", Run: func(ctx context.Context) error {
		runs.Add(1)

		return db.Table("laraveltest_flights").Insert(ctx, db.Values{"name": "SEEDED", "status": "seeded"})
	}}}

	return options
}

func TestSeedOnceSeedsEachCopyOnce(t *testing.T) {
	servers(t, "laraveltest_seeded", func(t *testing.T, databaseURL, name string) {
		t.Setenv("DATABASE_URL", databaseURL)
		var runs atomic.Int32

		first := laraveltest.New(t, seeded("", &runs), laraveltest.RefreshDatabase, laraveltest.SeedOnce("airports"))
		first.PostJSON("/api/flights", map[string]any{"name": "LAX"}).AssertNoContent()
		first.AssertDatabaseCount("laraveltest_flights", 2)

		// The seeded row is committed, so another test's transaction
		// starts with it, without the first one's.
		second := laraveltest.New(t, seeded("", &runs), laraveltest.RefreshDatabase, laraveltest.SeedOnce("airports"))
		second.AssertDatabaseHas("laraveltest_flights", db.Values{"name": "SEEDED", "status": "seeded"}).
			AssertDatabaseCount("laraveltest_flights", 1)
		if n := runs.Load(); n != 1 {
			t.Errorf("the seeder ran %d times, want once", n)
		}

		failing := &recorder{TB: t}
		failing.run(func() { laraveltest.New(failing, seeded("", &runs), laraveltest.RefreshDatabase) })
		want := "laraveltest: preparing the test database: this test seeds the database once with no seeders, but an earlier test of the package seeded it with `airports`; give every test of a package the same SeedOnce, such as in tests.New"
		if len(failing.failures) != 1 || failing.failures[0] != want {
			t.Errorf("the failures are %q, want %q", failing.failures, want)
		}
	})
}

func TestSeedOnceSeedsEachClientOnSQLite(t *testing.T) {
	var runs atomic.Int32
	for range 2 {
		client := laraveltest.New(t, seeded("sqlite::memory:", &runs), laraveltest.RefreshDatabase, laraveltest.SeedOnce())
		client.AssertDatabaseCount("laraveltest_flights", 1)
	}
	if n := runs.Load(); n != 2 {
		t.Errorf("the seeder ran %d times, want once for each client", n)
	}
}

func TestSeedRunsSeedersInTheClientsTransaction(t *testing.T) {
	var runs atomic.Int32
	client := laraveltest.New(t, seeded("sqlite::memory:", &runs), laraveltest.RefreshDatabase)

	client.Seed("airports").AssertDatabaseHas("laraveltest_flights", db.Values{"name": "SEEDED"})

	failing := &recorder{TB: t}
	failing.run(func() { laraveltest.New(failing, seeded("sqlite::memory:", &runs)).Seed("airports") })
	want := "laraveltest: Seed needs RefreshDatabase, so a test can't write seed data to your development database"
	if len(failing.failures) != 1 || failing.failures[0] != want {
		t.Errorf("the failures are %q, want %q", failing.failures, want)
	}
}

func TestTickRunsATickInTheClientsTransaction(t *testing.T) {
	eachDatabase(t, func(t *testing.T, databaseURL string) {
		options := flights(databaseURL)
		options.Ticks = []laravel.Tick{{Name: "book-flight", Every: time.Minute, Run: func(ctx context.Context) error {
			return db.Table("laraveltest_flights").Insert(ctx, db.Values{"name": "SFO"})
		}}}
		client := laraveltest.New(t, options, laraveltest.RefreshDatabase)

		if err := client.Tick("book-flight"); err != nil {
			t.Fatal(err)
		}
		client.AssertDatabaseHas("laraveltest_flights", db.Values{"name": "SFO"})
		if err := client.Tick("book-flight"); err == nil {
			t.Error("booking the same flight twice didn't fail")
		}

		failing := &recorder{TB: t}
		failing.run(func() { laraveltest.New(failing, options, laraveltest.RefreshDatabase).Tick("book-fligth") })
		if len(failing.failures) != 1 || failing.failures[0] != `laraveltest: the application has no tick named "book-fligth"` {
			t.Errorf("the failures are %q", failing.failures)
		}
	})
}

func TestRefreshDatabaseMigrationsCanReadConfigFromContext(t *testing.T) {
	var appName string
	cfg := config.Default()
	cfg.Database.URL = "sqlite::memory:"
	options := laravel.Options{
		Config:  cfg,
		Drivers: []db.Driver{sqlite.Driver},
		Migrations: []db.Migration{
			{
				Name: "001_read_config",
				Run: func(ctx context.Context) error {
					appName = config.From(ctx).App.Name
					return nil
				},
			},
		},
	}
	laraveltest.New(t, options, laraveltest.RefreshDatabase)
	if appName == "" {
		t.Error("migration did not receive config from ctx")
	}
}

// dumped is the flights application with a schema dump that squashes the
// flights migration and records a booked flight, for each dialect.
func dumped(databaseURL string) laravel.Options {
	options := flights(databaseURL)
	dump := func(id string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte("" +
			"create table laraveltest_flights (id " + id + ", name varchar(255) not null unique, status varchar(255) null);\n" +
			"insert into laraveltest_flights (name) values ('SFO');\n" +
			"create table migrations (id " + id + ", migration varchar(255) not null, batch integer not null);\n" +
			"insert into migrations (migration, batch) values ('" + migrations[0].Name + "', 1);\n")}
	}
	id := "integer primary key autoincrement"
	switch scheme, _, _ := strings.Cut(cmp.Or(databaseURL, os.Getenv("DATABASE_URL")), ":"); scheme {
	case "postgres":
		id = "bigserial primary key"
	case "mysql":
		id = "bigint auto_increment primary key"
	case "sqlserver", "mssql":
		id = "bigint identity(1,1) primary key"
	}
	// The default connection has no DB_CONNECTION name, so it's default.
	options.Schema = fstest.MapFS{"default-schema.sql": dump(id)}

	return options
}

func TestRefreshDatabaseLoadsTheSchemaDumpThenMigrates(t *testing.T) {
	client := laraveltest.New(t, dumped("sqlite::memory:"), laraveltest.RefreshDatabase)
	client.AssertDatabaseHas("laraveltest_flights", db.Values{"name": "SFO"}).AssertDatabaseEmpty("laraveltest_events")
	client.PostJSON("/api/flights", map[string]any{"name": "LAX"}).AssertNoContent()
	client.AssertDatabaseCount("laraveltest_flights", 2)

	servers(t, "laraveltest_dumped", func(t *testing.T, databaseURL, name string) {
		t.Setenv("DATABASE_URL", databaseURL)

		// This binary built the copy before the application had a dump, so
		// the dump makes it stale.
		copyURL := strings.Replace(databaseURL, name, name+"_test_1", 1)
		if err := db.CreateDatabase(t.Context(), db.Config{URL: copyURL}, postgres.Driver, mysql.Driver, sqlserver.Driver); err != nil {
			t.Fatal(err)
		}
		stale, err := db.Open(db.Config{URL: copyURL}, postgres.Driver, mysql.Driver, sqlserver.Driver)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Migrator{DB: stale, Migrations: migrations}.Migrate(t.Context())
		if err == nil {
			err = stale.Schema().Create(t.Context(), "laraveltest_build", func(table *db.Blueprint) {
				table.String("package")
				table.String("binary_sha256")
				table.Text("seeders")
			})
		}
		if err == nil {
			err = db.Table("laraveltest_build").On(stale).Insert(t.Context(), db.Values{"package": testPackage(), "binary_sha256": testBinary(t), "seeders": "no seeders"})
		}
		_ = stale.Close()
		if err != nil {
			t.Fatal(err)
		}

		client := laraveltest.New(t, dumped(""), laraveltest.RefreshDatabase)
		client.AssertDatabaseHas("laraveltest_flights", db.Values{"name": "SFO"}).AssertDatabaseEmpty("laraveltest_events")
		client.PostJSON("/api/flights", map[string]any{"name": "LAX"}).AssertNoContent()
		client.AssertDatabaseCount("laraveltest_flights", 2)
	})
}

// testPackage and testBinary are what laraveltest records of this test
// binary in a copy it builds.
func testPackage() string {
	info, _ := debug.ReadBuildInfo()

	return info.Path
}

func testBinary(t *testing.T) string {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(binary)

	return hex.EncodeToString(hash[:])
}

func TestRefreshDatabaseUsesTheConnectionThatDefaultNames(t *testing.T) {
	if os.Getenv("LARAVEL_TEST_POSTGRES_URL") == "" {
		t.Skip("no database URL is set")
	}
	// The development database is PostgreSQL, but the tests name a SQLite
	// connection, with a dump of its own.
	t.Setenv("DATABASE_URL", os.Getenv("LARAVEL_TEST_POSTGRES_URL"))
	options := flights("")
	options.Config.Database.Default = "sqlite"
	// The application defines its connections in Configure, which also
	// gives the development database's file.
	options.Configure = func(cfg *config.Config, _ *config.Env) {
		cfg.Database.Connections = map[string]config.Connection{"sqlite": {URL: "sqlite:" + filepath.Join(t.TempDir(), "database.sqlite")}}
	}
	options.Schema = fstest.MapFS{
		"default-schema.sql": {Data: []byte("create table laraveltest_flights (id bigserial primary key, name varchar(255) not null unique, status varchar(255) null);\n")},
		"sqlite-schema.sql": {Data: []byte("create table laraveltest_flights (id integer primary key autoincrement, name varchar(255) not null unique, status varchar(255) null);\n" +
			"insert into laraveltest_flights (name) values ('SFO');\n" +
			"create table migrations (id integer primary key autoincrement, migration varchar(255) not null, batch integer not null);\n" +
			"insert into migrations (migration, batch) values ('" + migrations[0].Name + "', 1);\n")},
	}

	client := laraveltest.New(t, options, laraveltest.RefreshDatabase)
	if dialect := db.From(client.Context()).Dialect(); dialect != db.SQLite {
		t.Fatalf("the test ran on %s, want SQLite", dialect)
	}
	client.AssertDatabaseHas("laraveltest_flights", db.Values{"name": "SFO"}).AssertDatabaseEmpty("laraveltest_events")
	client.PostJSON("/api/flights", map[string]any{"name": "LAX"}).AssertNoContent()
	client.AssertDatabaseCount("laraveltest_flights", 2)

	options.Config.Database.Default = "sqlit"
	failing := &recorder{TB: t}
	failing.run(func() { laraveltest.New(failing, options, laraveltest.RefreshDatabase) })
	if want := "laraveltest: DB_CONNECTION is `sqlit`, which isn't a connection in config.Database.Connections; its connections are `sqlite`"; !strings.Contains(strings.Join(failing.failures, "\n"), want) {
		t.Errorf("an unknown connection failed with %q, want %q", failing.failures, want)
	}
}
