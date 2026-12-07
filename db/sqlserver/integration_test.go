package sqlserver_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlserver"
	"go.laravel.com/feature"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/pagination"
	"go.laravel.com/queue"
	"go.laravel.com/search"
	"go.laravel.com/session"
	"go.laravel.com/workflow"
)

func testURL(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("LARAVEL_TEST_SQLSERVER_URL")
	if raw == "" {
		t.Skip("LARAVEL_TEST_SQLSERVER_URL is not set")
	}

	return raw
}

func isolatedDB(t *testing.T) (*db.DB, string) {
	t.Helper()
	baseURL := testURL(t)
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}

	baseName := strings.TrimPrefix(u.Path, "/")
	if qDB := u.Query().Get("database"); qDB != "" {
		baseName = qDB
	}
	if baseName == "" {
		baseName = "laravel"
	}

	isolatedName := fmt.Sprintf("%s_%d", baseName, time.Now().UnixNano())
	if u.Query().Has("database") {
		q := u.Query()
		q.Set("database", isolatedName)
		u.RawQuery = q.Encode()
	} else {
		u.Path = "/" + isolatedName
	}
	isolatedURL := u.String()

	if err := db.CreateDatabase(t.Context(), db.Config{URL: isolatedURL}, sqlserver.Driver); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		masterURL := *u
		q := masterURL.Query()
		q.Set("database", "master")
		masterURL.Path = ""
		masterURL.RawQuery = q.Encode()
		srv, err := db.Open(db.Config{URL: masterURL.String()}, sqlserver.Driver)
		if err != nil {
			t.Error(err)
			return
		}
		defer srv.Close()
		qName := db.SQLServer.Quote(isolatedName)
		_, _ = srv.Exec(context.Background(), "if db_id("+fmt.Sprintf("N'%s'", isolatedName)+") is not null begin alter database "+qName+" set single_user with rollback immediate; drop database "+qName+"; end")
	})

	conn, err := db.Open(db.Config{URL: isolatedURL, MaxConnections: 4}, sqlserver.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return conn, isolatedURL
}

func TestLiveQueryBuilderWritesLockingAndJSON(t *testing.T) {
	conn, _ := isolatedDB(t)
	ctx := conn.Context(t.Context())
	schema := conn.Schema()

	err := schema.Create(ctx, "posts", func(table *db.Blueprint) {
		table.ID()
		table.UUID("uid")
		table.String("title")
		table.String("slug").Nullable().Unique()
		table.Integer("votes").Default(0)
		table.JSON("meta").Nullable()
		table.Timestamps()
	})
	if err != nil {
		t.Fatal(err)
	}

	// InsertGetID + multi-NULL unique index
	id1, err := db.Table("posts").On(conn).InsertGetID(ctx, db.Values{
		"uid":   "11111111-1111-1111-1111-111111111111",
		"title": "First",
		"slug":  nil,
		"votes": 10,
		"meta":  `{"tags":["go","sql"],"views":5,"published":true}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := db.Table("posts").On(conn).InsertGetID(ctx, db.Values{
		"uid":   "22222222-2222-2222-2222-222222222222",
		"title": "Second",
		"slug":  nil,
		"votes": 25,
		"meta":  `{"tags":["mssql"],"views":12,"published":false}`,
	})
	if err != nil {
		t.Fatalf("second NULL unique failed (filtered unique index broken): %v", err)
	}
	if id1 == 0 || id2 <= id1 {
		t.Fatalf("unexpected IDs: %d, %d", id1, id2)
	}

	// InsertOrIgnore
	inserted, err := db.Table("posts").On(conn).InsertOrIgnore(ctx,
		db.Values{"uid": "33333333-3333-3333-3333-333333333333", "title": "Third", "slug": "unique-slug", "votes": 1},
		db.Values{"uid": "44444444-4444-4444-4444-444444444444", "title": "Dup", "slug": "unique-slug", "votes": 2},
	)
	if err != nil {
		t.Fatal(err)
	}
	if inserted != 1 {
		t.Errorf("InsertOrIgnore inserted %d, want 1", inserted)
	}

	// Upsert & UpsertSet with Excluded
	affected, err := db.Table("posts").On(conn).UpsertSet(
		ctx,
		[]db.Values{
			{"uid": "33333333-3333-3333-3333-333333333333", "title": "Third", "slug": "unique-slug", "votes": 5},
			{"uid": "55555555-5555-5555-5555-555555555555", "title": "Fourth", "slug": "fourth-slug", "votes": 7},
		},
		[]string{"slug"},
		db.Values{"votes": db.Raw("posts.votes + ?", db.Excluded("votes"))},
	)
	if err != nil {
		t.Fatal(err)
	}
	if affected != 2 {
		t.Errorf("UpsertSet affected %d, want 2", affected)
	}

	// JSON queries & updates
	titles, err := db.Table("posts").On(conn).
		Where("meta->views", ">", 4).
		Where("meta->published", "=", true).
		WhereJSONContains("meta->tags", "go").
		WhereJSONContainsKey("meta->tags[1]").
		WhereJSONLength("meta->tags", "=", 2).
		Pluck[string](ctx, "title")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(titles, []string{"First"}) {
		t.Errorf("JSON query returned %v, want [First]", titles)
	}
	if _, err := db.Table("posts as p").On(conn).Where("p.id", "=", id1).Update(ctx, db.Values{
		"p.meta->views": 99,
		"p.meta->tags":  []string{"go", "sql", "tsql"},
	}); err != nil {
		t.Fatal(err)
	}

	// Returning clauses
	type postRow struct {
		ID    int64
		Title string
		Votes int64
	}
	updated, err := db.Table("posts").On(conn).Where("id", "=", id1).UpdateReturning[postRow](ctx, db.Values{"votes": 42})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Votes != 42 {
		t.Errorf("UpdateReturning votes = %d, want 42", updated.Votes)
	}
	deleted, err := db.Table("posts").On(conn).Where("slug", "=", "fourth-slug").DeleteReturning[postRow](ctx)
	if err != nil {
		t.Fatal(err)
	}
	if deleted.Title != "Fourth" {
		t.Errorf("DeleteReturning title = %q, want Fourth", deleted.Title)
	}

	// Limit / Offset / WhereDistinctFrom / WhereLike / Paginate / CursorPaginate
	page, err := db.Table("posts").On(conn).WhereDistinctFrom("slug", "nope").WhereLike("title", "F%", true).OrderBy("id").Paginate[postRow](ctx, pagination.Page{Number: 1, Size: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total() != 1 || len(page.Items()) != 1 || page.Items()[0].Title != "First" {
		t.Errorf("Paginate = %+v, want First", page)
	}

	// Nested transaction savepoint rollback
	err = db.Transaction(ctx, func(ctx context.Context) error {
		_ = db.Transaction(ctx, func(ctx context.Context) error {
			_, err := db.Table("posts").Where("id", "=", id1).Update(ctx, db.Values{"title": "RolledBack"})
			if err != nil {
				return err
			}
			return fmt.Errorf("rollback inner")
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	gotTitle, err := db.Table("posts").On(conn).Where("id", "=", id1).Value[string](ctx, "title")
	if err != nil || gotTitle != "First" {
		t.Errorf("after inner savepoint rollback title = %q (%v), want First", gotTitle, err)
	}
}

func TestLiveSchemaInspectionMigrationsAndDump(t *testing.T) {
	conn, _ := isolatedDB(t)
	ctx := conn.Context(t.Context())

	migrations := []db.Migration{
		{
			Name: "2026_01_01_000001_create_teams",
			Run: func(ctx context.Context) error {
				return db.From(ctx).Schema().Create(ctx, "teams", func(table *db.Blueprint) {
					table.ID()
					table.String("name").Comment("Team name")
					table.Enum("tier", "free", "pro").Default("free")
					table.Timestamps()
				})
			},
		},
		{
			Name: "2026_01_01_000002_create_members",
			Run: func(ctx context.Context) error {
				return db.From(ctx).Schema().Create(ctx, "members", func(table *db.Blueprint) {
					table.ID()
					table.ForeignID("team_id").Constrained().CascadeOnDelete()
					table.String("email").Unique()
					table.Decimal("balance", 10, 2).Default(0)
					table.Check("members_balance_check", "balance >= 0")
				})
			},
		},
	}

	migrator := db.Migrator{DB: conn, Migrations: migrations}
	n, err := migrator.Migrate(ctx)
	if err != nil || n != 2 {
		t.Fatalf("Migrate = %d, %v; want 2, nil", n, err)
	}

	cols, err := conn.Schema().Columns(ctx, "teams")
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff("nvarchar(255)", cols[1].Type); diff != "" {
		t.Errorf("teams.name type differs (-want +got):\n%s", diff)
	}
	if cols[1].Comment != "Team name" {
		t.Errorf("teams.name comment = %q, want Team name", cols[1].Comment)
	}

	fks, err := conn.Schema().ForeignKeys(ctx, "members")
	if err != nil || len(fks) != 1 || fks[0].OnDelete != "cascade" {
		t.Fatalf("ForeignKeys = %+v, %v", fks, err)
	}

	// Dump schema & reload via Fresh
	dumpPath := t.TempDir() + "/schema.sql"
	if err := conn.DumpSchema(ctx, dumpPath, false); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatal(err)
	}

	freshMigrator := db.Migrator{
		DB:         conn,
		Migrations: migrations,
		Schema:     &db.SchemaDump{Path: dumpPath, Contents: contents},
	}
	ran, err := freshMigrator.Fresh(ctx)
	if err != nil || ran != 0 {
		t.Fatalf("Fresh with schema dump = %d, %v; want 0, nil", ran, err)
	}
	if has, err := conn.Schema().HasTable(ctx, "members"); err != nil || !has {
		t.Errorf("HasTable(members) = %t (%v)", has, err)
	}

	// Check violation vs FK violation error classification
	err = db.Table("members").On(conn).Insert(ctx, db.Values{"team_id": 9999, "email": "a@b.com", "balance": 10})
	if db.FailureOf(err) != db.ForeignKeyViolation {
		t.Errorf("FK FailureOf = %v, want ForeignKeyViolation (%v)", db.FailureOf(err), err)
	}
	tid, err := db.Table("teams").On(conn).InsertGetID(ctx, db.Values{"name": "Core"})
	if err != nil {
		t.Fatal(err)
	}
	err = db.Table("members").On(conn).Insert(ctx, db.Values{"team_id": tid, "email": "a@b.com", "balance": -5})
	if db.FailureOf(err) != db.CheckViolation {
		t.Errorf("Check FailureOf = %v, want CheckViolation (%v)", db.FailureOf(err), err)
	}
}

func TestLiveFrameworkPackages(t *testing.T) {
	_, dbURL := isolatedDB(t)

	type Post struct {
		ID        int64     `json:"id"`
		Title     string    `json:"title" search:"text,filterable,sortable"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
	}

	options := laravel.Options{
		Drivers:    []db.Driver{sqlserver.Driver},
		Searchable: []any{Post{}},
		Config:     laraveltest.Config(),
		Migrations: []db.Migration{
			{Name: "2026_01_01_000001_cache", Run: cache.CreateTables},
			{Name: "2026_01_01_000002_queue", Run: queue.CreateTables},
			{Name: "2026_01_01_000003_session", Run: session.CreateTable},
			{Name: "2026_01_01_000004_feature", Run: feature.CreateTable},
			{Name: "2026_01_01_000005_workflow", Run: workflow.CreateTables},
			{Name: "2026_01_01_000006_posts", Run: func(ctx context.Context) error {
				return db.From(ctx).Schema().Create(ctx, "posts", func(table *db.Blueprint) {
					table.ID()
					table.String("title")
					table.Text("body")
					table.Timestamps()
				})
			}},
		},
	}
	options.Config.Database.URL = dbURL

	client := laraveltest.New(t, options, laraveltest.RefreshDatabase)
	ctx := client.Context()

	// Model Create + Save + Search
	p := Post{Title: "Hello [World]", Body: "SQL Server"}
	if err := model.Create(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if p.ID == 0 {
		t.Fatal("model.Create did not populate ID")
	}
	found, err := search.Query[Post]("[World]").Get(ctx)
	if err != nil || len(found) != 1 {
		t.Fatalf("search.Query = %v, %v", found, err)
	}

	// Cache CompareAndSwap (case-sensitive binary collation)
	conn := db.From(ctx)
	cs := cache.NewDatabaseStore(conn, "cache", conn, "cache_locks")
	if err := cs.Put(ctx, "k", []byte("Secret"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if ok, err := cs.CompareAndSwap(ctx, "k", []byte("secret"), []byte("New"), time.Minute); err != nil || ok {
		t.Fatalf("CompareAndSwap wrong case = %t, %v; want false, nil", ok, err)
	}
	if ok, err := cs.CompareAndSwap(ctx, "k", []byte("Secret"), []byte("New"), time.Minute); err != nil || !ok {
		t.Fatalf("CompareAndSwap exact case = %t, %v; want true, nil", ok, err)
	}

	// Queue PushBulk > 500 + Reserve
	qd := queue.NewDatabaseDriver(conn, "jobs")
	payloads := make([][]byte, 550)
	for i := range payloads {
		payloads[i] = []byte(fmt.Sprintf(`{"n":%d}`, i))
	}
	if err := qd.PushBulk(ctx, "default", payloads); err != nil {
		t.Fatal(err)
	}
	job, err := qd.Reserve(ctx, []string{"default"})
	if err != nil || job == nil {
		t.Fatalf("queue.Reserve = %v, %v", job, err)
	}

	// Feature flag Set + InsertOrIgnore
	fs := feature.NewDatabaseStore(conn, "features")
	if err := fs.Set(ctx, "beta", "user:1", []byte("true")); err != nil {
		t.Fatal(err)
	}
}
