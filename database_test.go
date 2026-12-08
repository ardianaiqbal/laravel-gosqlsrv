package laravel_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func sum(r *web.Request) *web.Response {
	total, err := db.From(r).SelectOne[int64](r.Context(), "select ? + ?", 2, 3)
	if err != nil {
		return web.Fail(err)
	}

	return web.JSON(map[string]int64{"total": total})
}

func TestHandlersQueryTheDatabaseThatDatabaseURLNames(t *testing.T) {
	options := laravel.Options{
		Routes:  laravel.Routes{API: func(route *routing.Router, _ *config.Config) { route.Get("/sum", sum) }},
		Drivers: []db.Driver{sqlite.Driver},
		Config:  laraveltest.Config(),
	}
	options.Config.Database.URL = "sqlite::memory:"

	laraveltest.New(t, options).Get("/api/sum").AssertOK().AssertJSON(map[string]int64{"total": 5})
}

func TestQueriesWithoutADatabaseURLSayToSetIt(t *testing.T) {
	options := laravel.Options{Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) { route.Get("/sum", sum) }}}

	laraveltest.New(t, options).Get("/api/sum").AssertStatus(500).AssertJSONPath("message", "laravel: the application has no database: set DATABASE_URL, such as postgres://postgres@127.0.0.1/laravel")
}

func TestARowThatIsntFoundIsAPlain404OutsideDebugMode(t *testing.T) {
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug=%v", debug), func(t *testing.T) {
			show := func(r *web.Request) *web.Response {
				type postRow struct{ ID int64 }
				post, err := db.Table("posts").Where("id", "=", r.PathValue("post")).First[postRow](r.Context())
				if err != nil {
					return web.Fail(err)
				}

				return web.JSON(post)
			}
			options := laravel.Options{
				Routes: laravel.Routes{
					Web: func(route *routing.Router, _ *config.Config) { route.Get("/posts/{post}", show) },
					API: func(route *routing.Router, _ *config.Config) { route.Get("/posts/{post}", show) },
				},
				Drivers: []db.Driver{sqlite.Driver},
				Config:  laraveltest.Config(),
				Migrations: []db.Migration{{Name: "2026_11_10_000000_create_posts_table", Run: func(ctx context.Context) error {
					return db.From(ctx).Schema().Create(ctx, "posts", func(table *db.Blueprint) { table.ID() })
				}}},
			}
			options.Config.App.Debug = debug
			options.Config.Database.URL = "sqlite::memory:"
			client := laraveltest.New(t, options, laraveltest.RefreshDatabase)

			message := "Not Found"
			if debug {
				message = "db: no row in posts matched the query"
			}
			client.Get("/api/posts/7").AssertNotFound().AssertJSON(map[string]string{"message": message})
			client.Get("/posts/7").AssertNotFound().AssertSee("Not Found").AssertDontSee("posts")
		})
	}
}

func TestAModelIsFoundFromItsRouteParameter(t *testing.T) {
	type Post struct {
		ID    int64  `json:"id"`
		Title string `json:"title"`
	}
	options := laravel.Options{
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Get("/posts/{post}", func(r *web.Request) *web.Response {
				post, err := model.FromRoute[Post](r, "post")
				if err != nil {
					return web.Fail(err)
				}

				return web.JSON(post)
			})
		}},
		Drivers: []db.Driver{sqlite.Driver},
		Config:  laraveltest.Config(),
		Migrations: []db.Migration{{Name: "2026_11_12_000000_create_posts_table", Run: func(ctx context.Context) error {
			return db.From(ctx).Schema().Create(ctx, "posts", func(table *db.Blueprint) {
				table.ID()
				table.String("title")
			})
		}}},
	}
	options.Config.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, options, laraveltest.RefreshDatabase)
	post := Post{Title: "Hello"}
	if err := model.Create(client.Context(), &post); err != nil {
		t.Fatal(err)
	}

	client.Get(fmt.Sprintf("/api/posts/%d", post.ID)).AssertOK().AssertJSON(map[string]any{"id": post.ID, "title": "Hello"})
	client.Get("/api/posts/99").AssertNotFound()
	client.Get("/api/posts/hello").AssertNotFound()
}

func TestAModelIsFoundByItsRouteParameterField(t *testing.T) {
	type Post struct {
		ID    int64  `json:"id"`
		Slug  string `json:"slug"`
		Title string `json:"title"`
	}
	options := laravel.Options{
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Get("/posts/{post:slug}", func(r *web.Request) *web.Response {
				post, err := model.FromRoute[Post](r, "post")
				if err != nil {
					return web.Fail(err)
				}

				return web.JSON(post)
			})
		}},
		Drivers: []db.Driver{sqlite.Driver},
		Config:  laraveltest.Config(),
		Migrations: []db.Migration{{Name: "2026_11_12_000000_create_posts_table", Run: func(ctx context.Context) error {
			return db.From(ctx).Schema().Create(ctx, "posts", func(table *db.Blueprint) {
				table.ID()
				table.String("slug")
				table.String("title")
			})
		}}},
	}
	options.Config.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, options, laraveltest.RefreshDatabase)
	post := Post{Slug: "hello-world", Title: "Hello"}
	if err := model.Create(client.Context(), &post); err != nil {
		t.Fatal(err)
	}

	client.Get("/api/posts/hello-world").AssertOK().AssertJSON(map[string]any{"id": post.ID, "slug": "hello-world", "title": "Hello"})
	client.Get("/api/posts/missing").AssertNotFound()
}

func TestDatabaseStoresWithoutADatabaseURLDontStart(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Session.Driver = "database"
	cfg.Cache.Store = "database"

	_, err := laravel.New(laravel.Options{Config: cfg})
	if err == nil || !strings.Contains(err.Error(), "SESSION_DRIVER is set to database, but the application has no database: set DATABASE_URL") || !strings.Contains(err.Error(), "CACHE_STORE is set to database, but the application has no database: set DATABASE_URL") {
		t.Fatalf("New returned %v, want an error about both stores", err)
	}
}

func TestAnApplicationWithoutTheURLsDriverDoesntStart(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Database.URL = "postgres://postgres@127.0.0.1/laravel"
	cfg.Cache.Store = "memcached"

	_, err := laravel.New(laravel.Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}})
	if err == nil || !strings.Contains(err.Error(), "add the driver for postgres") || !strings.Contains(err.Error(), "CACHE_STORE") {
		t.Fatalf("New returned %v, want an error about both the missing driver and CACHE_STORE", err)
	}
}

func TestHandlersQueryNamedConnections(t *testing.T) {
	urls := map[string]string{
		"sqlite":    "sqlite::memory:",
		"postgres":  os.Getenv("LARAVEL_TEST_POSTGRES_URL"),
		"mysql":     os.Getenv("LARAVEL_TEST_MYSQL_URL"),
		"sqlserver": os.Getenv("LARAVEL_TEST_SQLSERVER_URL"),
	}
	for name, url := range urls {
		t.Run(name, func(t *testing.T) {
			if url == "" {
				t.Skip("no database URL is set")
			}

			report := func(r *web.Request) *web.Response {
				reporting := db.From(db.Connection(r, "reporting"))
				total, err := reporting.SelectOne[int64](r.Context(), "select 2 + 3")
				if err != nil {
					return web.Fail(err)
				}

				return web.JSON(map[string]any{"dialect": reporting.Dialect().String(), "total": total})
			}
			options := laravel.Options{
				Routes:  laravel.Routes{API: func(route *routing.Router, _ *config.Config) { route.Get("/report", report) }},
				Drivers: []db.Driver{sqlite.Driver, postgres.Driver, mysql.Driver, sqlserver.Driver},
				Config:  laraveltest.Config(),
			}
			options.Config.Database.URL = "sqlite::memory:"
			options.Config.Database.Connections = map[string]config.Connection{"reporting": {URL: url}}

			laraveltest.New(t, options).Get("/api/report").AssertOK().AssertJSON(map[string]any{"dialect": name, "total": 5})
		})
	}
}

func TestNamedConnectionsExplainWhatsMissing(t *testing.T) {
	options := laravel.Options{Drivers: []db.Driver{sqlite.Driver}, Config: laraveltest.Config()}
	options.Config.Database.Connections = map[string]config.Connection{"reporting": {}, "audit": {URL: "sqlite::memory:"}}
	app, err := laravel.New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })

	ctx := app.Context(t.Context())
	_, err = db.From(db.Connection(ctx, "reporting")).Exec(ctx, "select 1")
	if want := "laravel: the database connection reporting has no URL: set it in config.Database.Connections"; err == nil || err.Error() != want {
		t.Errorf("a connection without a URL returned %v, want %q", err, want)
	}

	defer func() {
		want := `laravel: the application has no database connection named "reportng": its connections are audit, reporting`
		if got := fmt.Sprint(recover()); got != want {
			t.Errorf("an unknown name panicked with %q, want %q", got, want)
		}
	}()
	db.Connection(ctx, "reportng")
}

func TestDBConnectionNamesTheDefaultDatabaseAndListenersSeeEveryConnection(t *testing.T) {
	path := "sqlite://" + filepath.Join(t.TempDir(), "main.sqlite")
	main, err := db.Open(db.Config{URL: path}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = main.Close() })
	if _, err := main.Exec(t.Context(), "create table marker (name text)"); err != nil {
		t.Fatal(err)
	}

	var listened []string
	options := laravel.Options{
		Drivers:       []db.Driver{sqlite.Driver},
		Config:        laraveltest.Config(),
		QueryListener: func(_ context.Context, q db.ExecutedQuery) { listened = append(listened, q.SQL) },
	}
	options.Config.Database.URL = "sqlite::memory:"
	options.Config.Database.Default = "main"
	options.Config.Database.Connections = map[string]config.Connection{"main": {URL: path}, "audit": {URL: "sqlite::memory:"}}
	app, err := laravel.New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })

	ctx := app.Context(t.Context())
	if _, err := db.Exec(ctx, "insert into marker (name) values (?)", "default"); err != nil {
		t.Fatalf("the default database isn't the main connection: %v", err)
	}
	if _, err := db.Exec(db.Connection(ctx, "audit"), "select 1"); err != nil {
		t.Fatal(err)
	}
	want := []string{"insert into marker (name) values (?)", "select 1"}
	if diff := cmp.Diff(want, listened); diff != "" {
		t.Errorf("the listener saw other queries (-want +got):\n%s", diff)
	}

	options.Config.Database.Default = "mian"
	if _, err := laravel.New(options); err == nil || !strings.Contains(err.Error(), `DB_CONNECTION is set to "mian"`) {
		t.Errorf("New with an unknown DB_CONNECTION returned %v, want an error that names it", err)
	}
}

func TestANamedConnectionWithoutItsDriverDoesntStart(t *testing.T) {
	options := laravel.Options{Drivers: []db.Driver{sqlite.Driver}, Config: laraveltest.Config()}
	options.Config.Database.Connections = map[string]config.Connection{"reporting": {URL: "postgres://reports@127.0.0.1/reporting"}}

	_, err := laravel.New(options)
	if err == nil || !strings.Contains(err.Error(), "the database connection reporting: db: the database URL's scheme is postgres") {
		t.Errorf("New returned %v, want an error naming the connection and its scheme", err)
	}
}

func TestSessionsAndTheCacheMayUseANamedConnection(t *testing.T) {
	path := "sqlite://" + filepath.Join(t.TempDir(), "state.sqlite")
	state, err := db.Open(db.Config{URL: path}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	for _, statement := range []string{
		"create table sessions (id varchar(255) primary key, user_id bigint, ip_address varchar(45), user_agent text, payload text not null, last_activity datetime not null)",
		"create table cache (key varchar(255) primary key, value text not null, expiration datetime not null)",
		"create table cache_locks (key varchar(255) primary key, owner varchar(255) not null, expiration datetime not null)",
	} {
		if _, err := state.Exec(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}

	cfg := laraveltest.Config()
	cfg.Database.Connections = map[string]config.Connection{"state": {URL: path}}
	cfg.Session.Driver, cfg.Session.Connection = "database", "state"
	cfg.Cache.Store, cfg.Cache.Connection = "database", "state"
	options := laravel.Options{
		Config:  cfg,
		Drivers: []db.Driver{sqlite.Driver},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Post("/name", func(r *web.Request) *web.Response {
				var body struct {
					Name string `json:"name"`
				}
				if err := r.BindInto(&body); err != nil {
					return web.Fail(err)
				}
				r.Session().Put("name", body.Name)
				if err := cache.Put(r, "name", body.Name, time.Minute); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
		}},
	}

	laraveltest.New(t, options).Post("/name", url.Values{"name": {"Taylor"}}).AssertNoContent()

	for _, table := range []string{"sessions", "cache"} {
		count, err := db.Table(table).On(state).Count(t.Context())
		if err != nil || count != 1 {
			t.Errorf("the state connection's %s table has %d rows (%v), want 1", table, count, err)
		}
	}
}

func TestTheDatabaseCacheMayKeepLocksOnAnotherConnection(t *testing.T) {
	dir := t.TempDir()
	valuesURL, locksURL := "sqlite://"+filepath.Join(dir, "values.sqlite"), "sqlite://"+filepath.Join(dir, "locks.sqlite")
	var conns []*db.DB
	for _, c := range []db.Config{{URL: valuesURL}, {URL: locksURL, TimePrecision: time.Second}} {
		conn, err := db.Open(c, sqlite.Driver)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		for _, statement := range []string{
			"create table cache (key varchar(255) primary key, value text not null, expiration datetime not null)",
			"create table cache_locks (key varchar(255) primary key, owner varchar(255) not null, expiration datetime not null)",
		} {
			if _, err := conn.Exec(t.Context(), statement); err != nil {
				t.Fatal(err)
			}
		}
		conns = append(conns, conn)
	}
	values, locks := conns[0], conns[1]

	cfg := laraveltest.Config()
	cfg.Database.URL = valuesURL
	cfg.Database.Connections = map[string]config.Connection{"locks": {URL: locksURL, TimePrecision: time.Second}}
	cfg.Cache.Store, cfg.Cache.LockConnection = "database", "locks"
	options := laravel.Options{
		Config:  cfg,
		Drivers: []db.Driver{sqlite.Driver},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Post("/invoices", func(r *web.Request) *web.Response {
				if err := cache.Put(r, "invoice", "paid", time.Minute); err != nil {
					return web.Fail(err)
				}
				if acquired, err := cache.Lock("invoices", 1500*time.Millisecond).Acquire(r); err != nil || !acquired {
					return web.Fail(fmt.Errorf("acquired the lock: %v, %w", acquired, err))
				}
				return web.NoContent()
			})
		}},
	}

	before := time.Now()
	laraveltest.New(t, options).Post("/invoices", nil).AssertNoContent()

	for _, c := range []struct {
		name  string
		conn  *db.DB
		table string
		want  int
	}{
		{"values", values, "cache", 1},
		{"values", values, "cache_locks", 0},
		{"locks", locks, "cache", 0},
		{"locks", locks, "cache_locks", 1},
	} {
		if count, err := db.Table(c.table).On(c.conn).Count(t.Context()); err != nil || count != c.want {
			t.Errorf("the %s connection's %s table has %d rows (%v), want %d", c.name, c.table, count, err, c.want)
		}
	}
	expirations, err := db.Table("cache_locks").On(locks).Pluck[time.Time](t.Context(), "expiration")
	if err != nil || len(expirations) != 1 {
		t.Fatalf("the locks connection holds the expirations %v (%v), want one", expirations, err)
	}
	if at := expirations[0]; at.Before(before.Add(1500*time.Millisecond)) || at.Nanosecond() != 0 {
		t.Errorf("the lock expires at %v, want the first whole second 1.5s after %v or later, rounded to the locks connection", at, before)
	}
}

func TestAStoreOnAConnectionThatIsntConfiguredDoesntStart(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Database.URL = "sqlite::memory:"
	cfg.Session.Driver, cfg.Session.Connection = "database", "sessions"
	cfg.Cache.Store, cfg.Cache.Connection, cfg.Cache.LockConnection = "database", "cache", "locks"

	_, err := laravel.New(laravel.Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}})
	for _, want := range []string{
		`SESSION_CONNECTION is set to "sessions", which isn't a connection in config.Database.Connections`,
		`DB_CACHE_CONNECTION is set to "cache", which isn't a connection in config.Database.Connections`,
		`DB_CACHE_LOCK_CONNECTION is set to "locks", which isn't a connection in config.Database.Connections`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("New returned %v, want an error that says %s", err, want)
		}
	}
}

func TestStickyConnectionsReadTheirOwnWritesForTheRestOfTheRequest(t *testing.T) {
	writerURL, replicaURL := os.Getenv("LARAVEL_TEST_MYSQL_URL"), os.Getenv("LARAVEL_TEST_MARIADB_URL")
	if writerURL == "" || replicaURL == "" {
		t.Skip("LARAVEL_TEST_MYSQL_URL and LARAVEL_TEST_MARIADB_URL name the writer and the replica")
	}
	replica, err := url.Parse(replicaURL)
	if err != nil {
		t.Fatal(err)
	}

	// The replica is the MariaDB server, whose version says so.
	onReplica := func(r *web.Request) bool {
		mariadb, err := db.From(db.Connection(r, "primary")).SelectOne[bool](r.Context(), "select @@version like '%MariaDB%'")
		if err != nil {
			t.Fatal(err)
		}
		return mariadb
	}
	reads := func(r *web.Request) *web.Response {
		before := onReplica(r)
		if _, err := db.From(db.Connection(r, "primary")).Exec(r.Context(), "do 1"); err != nil {
			return web.Fail(err)
		}

		return web.JSON(map[string]bool{"before": before, "after": onReplica(r)})
	}
	options := laravel.Options{
		Routes:  laravel.Routes{API: func(route *routing.Router, _ *config.Config) { route.Get("/reads", reads) }},
		Drivers: []db.Driver{sqlite.Driver, mysql.Driver},
		Config:  laraveltest.Config(),
	}
	options.Config.Database.URL = "sqlite::memory:"
	options.Config.Database.Connections = map[string]config.Connection{
		"primary": {URL: writerURL, ReadHosts: []string{replica.Host}},
	}

	client := laraveltest.New(t, options)
	for range 2 {
		client.Get("/api/reads").AssertOK().AssertJSON(map[string]bool{"before": true, "after": false})
	}
}

type Likeable interface{ likeable() }

type Photo struct {
	ID      int64  `json:"id"`
	Caption string `json:"caption"`
}

func (*Photo) likeable() {}

type Like struct {
	ID           int64  `json:"id"`
	LikeableType string `json:"likeable_type"`
	LikeableID   int64  `json:"likeable_id"`

	Likeable Likeable `json:"likeable,omitzero" model:"morph_to"`
}

func TestHandlersLoadTheModelsThatMorphsLists(t *testing.T) {
	options := laravel.Options{
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Get("/likes", func(r *web.Request) *web.Response {
				likes, err := model.Query[Like]().With("likeable").Get(r.Context())
				if err != nil {
					return web.Fail(err)
				}

				return web.JSON(likes)
			})
		}},
		Drivers: []db.Driver{sqlite.Driver},
		Config:  laraveltest.Config(),
		Morphs:  []any{Photo{}},
		Migrations: []db.Migration{{Name: "2026_11_13_000000_create_likes_table", Run: func(ctx context.Context) error {
			if err := db.From(ctx).Schema().Create(ctx, "photos", func(table *db.Blueprint) { table.ID(); table.String("caption") }); err != nil {
				return err
			}

			return db.From(ctx).Schema().Create(ctx, "likes", func(table *db.Blueprint) { table.ID(); table.Morphs("likeable") })
		}}},
	}
	options.Config.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, options, laraveltest.RefreshDatabase)
	photo := Photo{Caption: "Sunset"}
	if err := model.Create(client.Context(), &photo); err != nil {
		t.Fatal(err)
	}
	like := Like{}
	model.Associate(&like, "likeable", photo)
	if err := model.Create(client.Context(), &like); err != nil {
		t.Fatal(err)
	}

	client.Get("/api/likes").AssertOK().AssertJSON([]any{
		map[string]any{"id": like.ID, "likeable_type": "photo", "likeable_id": photo.ID, "likeable": map[string]any{"id": photo.ID, "caption": "Sunset"}},
	})
}
