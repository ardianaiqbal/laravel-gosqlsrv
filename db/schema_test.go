package db_test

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

	"go.laravel.com/db"
)

// eachDatabase runs test on a SQLite file, and on PostgreSQL and MySQL when
// LARAVEL_TEST_POSTGRES_URL and LARAVEL_TEST_MYSQL_URL are set. Unlike each, it
// creates no tables, so a test makes its own with names no other test uses.
func eachDatabase(t *testing.T, test func(t *testing.T, conn *db.DB)) {
	t.Helper()

	for _, u := range databaseURLs(t) {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}

			test(t, open(t, u.url))
		})
	}
}

// eachIsolatedDatabase runs test on a database of its own, for a test that
// drops every table or reads the migrations table: a new SQLite file, and a
// new database on the PostgreSQL and MySQL servers, dropped afterward.
func eachIsolatedDatabase(t *testing.T, test func(t *testing.T, conn *db.DB, url string)) {
	t.Helper()

	for _, u := range databaseURLs(t) {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}

			isolated := u.url
			if u.name != "sqlite" {
				isolated = createDatabase(t, u.url)
			}
			test(t, open(t, isolated), isolated)
		})
	}
}

func databaseURLs(t *testing.T) []struct{ name, url string } {
	return []struct{ name, url string }{
		{"sqlite", "sqlite:" + t.TempDir() + "/database.sqlite"},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"mariadb", os.Getenv("LARAVEL_TEST_MARIADB_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	}
}

func open(t *testing.T, url string) *db.DB {
	t.Helper()

	conn, err := db.Open(db.Config{URL: url}, drivers...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

// createDatabase creates a database with a new name on the server that
// serverURL names, and drops it when the test ends.
func createDatabase(t *testing.T, serverURL string) string {
	t.Helper()

	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	baseName := strings.TrimPrefix(u.Path, "/")
	if qDB := u.Query().Get("database"); qDB != "" {
		baseName = qDB
	}
	name := fmt.Sprintf("%s_%d", baseName, time.Now().UnixNano())
	if q := u.Query(); q.Has("database") {
		q.Set("database", name)
		u.RawQuery = q.Encode()
	} else {
		u.Path = "/" + name
	}

	if err := db.CreateDatabase(t.Context(), db.Config{URL: u.String()}, drivers...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server := open(t, serverURL)
		drop := "drop database if exists " + server.Dialect().Quote(name)
		switch server.Dialect() {
		case db.Postgres:
			drop += " with (force)"
		case db.SQLServer:
			drop = fmt.Sprintf("if db_id(N'%s') is not null begin alter database %s set single_user with rollback immediate; drop database %s; end", name, server.Dialect().Quote(name), server.Dialect().Quote(name))
		}
		if _, err := server.Exec(context.Background(), drop); err != nil {
			t.Error(err)
		}
	})

	return u.String()
}

func create(t *testing.T, conn *db.DB, table string, define func(table *db.Blueprint)) {
	t.Helper()

	ctx := conn.Context(t.Context())
	if err := conn.Schema().DropIfExists(ctx, table); err != nil {
		t.Fatal(err)
	}
	if err := conn.Schema().Create(ctx, table, define); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Schema().DropIfExists(context.Background(), table) })
}

func TestCreatedTablesKeepEveryColumnTypesValues(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		create(t, conn, "schematest_columns", func(table *db.Blueprint) {
			table.ID()
			table.String("title").Length(100)
			table.Char("code").Length(3)
			table.Text("body").Nullable()
			table.Integer("votes")
			table.BigInteger("views").Unsigned()
			table.SmallInteger("rank")
			table.TinyInteger("level")
			table.Float("ratio")
			table.Double("score")
			table.Decimal("price", 8, 2)
			table.Boolean("published")
			table.Enum("status", "draft", "published")
			table.JSON("tags")
			table.Date("published_on")
			table.Time("starts_at")
			table.DateTime("happens_at")
			table.Timestamp("seen_at").Nullable()
			table.Year("vintage")
			table.Binary("avatar")
			table.UUID("uuid")
			table.ULID("ulid")
			table.IPAddress("ip")
			table.MACAddress("mac")
			table.Timestamps()
		})

		at := time.Date(2026, 11, 10, 9, 30, 15, 0, time.UTC)
		values := db.Values{
			"title": "Hello", "code": "abc", "votes": -3, "views": 9_000_000_000, "rank": 7, "level": 1,
			"ratio": 0.5, "score": 1.25, "price": "19.99", "published": true, "status": "published", "tags": `["go"]`,
			"published_on": "2026-11-10", "starts_at": "09:30:15", "happens_at": at, "vintage": 2026,
			"avatar": []byte{0, 1, 2}, "uuid": "8a1d4e1c-7a8f-4d5b-9f3e-2c6b1a0e9d47", "ulid": "01JCDX0000000000000000ABCD",
			"ip": "192.168.0.1", "mac": "08:00:2b:01:02:03",
		}
		id, err := db.Table("schematest_columns").On(conn).InsertGetID(t.Context(), values)
		if err != nil {
			t.Fatal(err)
		}

		type columnRow struct {
			Title     string
			Code      string
			Body      *string
			Votes     int64
			Views     int64
			Price     string
			Published bool
			Status    string
			HappensAt time.Time
			SeenAt    *time.Time
			Vintage   int64
			Avatar    []byte
			Ulid      string
			CreatedAt *time.Time
		}
		row, err := db.Table("schematest_columns").On(conn).Find[columnRow](t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if row.Title != "Hello" || row.Code != "abc" || row.Body != nil || row.Votes != -3 || row.Views != 9_000_000_000 ||
			row.Price != "19.99" || !row.Published || row.Status != "published" || !row.HappensAt.Equal(at) ||
			row.SeenAt != nil || row.Vintage != 2026 || string(row.Avatar) != "\x00\x01\x02" || row.Ulid != "01JCDX0000000000000000ABCD" {
			t.Errorf("read back %+v", row)
		}

		// Columns are not null unless they're nullable, and an enum refuses
		// a value it doesn't list.
		missing := db.Values{}
		for column, value := range values {
			missing[column] = value
		}
		delete(missing, "title")
		if _, err := db.Table("schematest_columns").On(conn).InsertGetID(t.Context(), missing); err == nil {
			t.Error("a row without its title was inserted")
		}
		values["status"] = "archived"
		if _, err := db.Table("schematest_columns").On(conn).InsertGetID(t.Context(), values); err == nil {
			t.Error("an enum took a value it doesn't list")
		}
	})
}

func TestDefaultsFillColumnsThatAnInsertLeavesOut(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		today := db.Raw("(current_date)")
		if conn.Dialect() == db.SQLServer {
			today = db.Raw("(cast(sysutcdatetime() as date))")
		}
		create(t, conn, "schematest_defaults", func(table *db.Blueprint) {
			table.ID()
			table.String("name")
			table.String("status").Default("it's scheduled")
			table.Integer("seats").Default(180)
			table.Boolean("international").Default(false)
			table.Boolean("charter").Default(true)
			table.JSON("movies").Default("[]")
			table.Timestamp("booked_at").UseCurrent()
			table.Date("flown_on").Default(today)
		})

		id, err := db.Table("schematest_defaults").On(conn).InsertGetID(t.Context(), db.Values{"name": "LAX"})
		if err != nil {
			t.Fatal(err)
		}

		type defaultRow struct {
			Status        string
			Seats         int64
			International bool
			Charter       bool
			Movies        string
			BookedAt      time.Time
			FlownOn       time.Time
		}
		row, err := db.Table("schematest_defaults").On(conn).Find[defaultRow](t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if row.Status != "it's scheduled" || row.Seats != 180 || row.International || !row.Charter || row.Movies != "[]" {
			t.Errorf("defaults are %+v", row)
		}
		if since := time.Since(row.BookedAt); since < -time.Minute || since > time.Minute || row.FlownOn.IsZero() {
			t.Errorf("booked_at is %v and flown_on %v, want about now", row.BookedAt, row.FlownOn)
		}
	})
}

func TestUniqueIndexesAndForeignKeys(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		_ = conn.Schema().DropIfExists(ctx, "schematest_comments")
		create(t, conn, "schematest_categories", func(table *db.Blueprint) {
			table.ID()
			table.String("slug").Unique()
		})
		create(t, conn, "schematest_comments", func(table *db.Blueprint) {
			table.ID()
			table.ForeignID("schematest_category_id").Constrained().CascadeOnDelete()
			table.String("body")
			table.Index("schematest_category_id", "body")
		})

		category, err := db.Table("schematest_categories").On(conn).InsertGetID(ctx, db.Values{"slug": "go"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Table("schematest_categories").On(conn).InsertGetID(ctx, db.Values{"slug": "go"}); !db.IsUniqueViolation(err) {
			t.Errorf("a second slug failed with %v, want a unique violation", err)
		}
		if err := db.Table("schematest_comments").On(conn).Insert(ctx, db.Values{"schematest_category_id": category, "body": "Nice"}); err != nil {
			t.Fatal(err)
		}
		err = db.Table("schematest_comments").On(conn).Insert(ctx, db.Values{"schematest_category_id": category + 100, "body": "Orphan"})
		if db.FailureOf(err) != db.ForeignKeyViolation {
			t.Errorf("an orphan failed with %v, want a foreign key violation", err)
		}

		if _, err := db.Table("schematest_categories").On(conn).Where("id", "=", category).Delete(ctx); err != nil {
			t.Fatal(err)
		}
		if count, err := db.Table("schematest_comments").On(conn).Count(ctx); err != nil || count != 0 {
			t.Errorf("%d comments (%v) outlived their category, want them deleted with it", count, err)
		}

		// The index names are conventional, so they can be dropped by name.
		err = conn.Schema().Alter(ctx, "schematest_categories", func(table *db.Blueprint) {
			table.DropUnique("schematest_categories_slug_unique")
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Table("schematest_categories").On(conn).Insert(ctx, db.Values{"slug": "go"}, db.Values{"slug": "go"}); err != nil {
			t.Errorf("two slugs failed after dropping the unique index: %v", err)
		}

		err = conn.Schema().Alter(ctx, "schematest_comments", func(table *db.Blueprint) {
			table.RenameIndex("schematest_comments_schematest_category_id_body_index", "schematest_comments_lookup")
			table.DropConstrainedForeignID("schematest_category_id")
		})
		if err != nil {
			t.Fatal(err)
		}
		if has, err := conn.Schema().HasColumn(ctx, "schematest_comments", "schematest_category_id"); err != nil || has {
			t.Errorf("HasColumn = %t (%v) after dropping the foreign ID", has, err)
		}
	})
}

func TestAlterChangesTablesWithRows(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "schematest_users", func(table *db.Blueprint) {
			table.ID()
			table.String("name").Length(20)
			table.String("bio")
			table.String("legacy").Index()
			table.Enum("plan", "free", "pro").Default("free")
		})
		if err := db.Table("schematest_users").On(conn).Insert(ctx, db.Values{"name": "Taylor", "bio": "Laravel", "legacy": "x"}); err != nil {
			t.Fatal(err)
		}

		err := conn.Schema().Alter(ctx, "schematest_users", func(table *db.Blueprint) {
			table.Integer("votes").Default(5)
			table.String("email").Nullable().Unique()
			table.String("name").Length(100).Nullable().Change()
			table.Enum("plan", "free", "pro", "team").Default("free").Change()
			table.RenameColumn("bio", "about")
			table.DropColumn("legacy")
		})
		if err != nil {
			t.Fatal(err)
		}

		type userRow struct {
			Name  *string
			About string
			Votes int64
			Email *string
		}
		users, err := db.Table("schematest_users").On(conn).Get[userRow](ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := "Taylor"
		if diff := cmp.Diff([]userRow{{Name: &want, About: "Laravel", Votes: 5}}, users); diff != "" {
			t.Errorf("rows differ (-want +got):\n%s", diff)
		}
		if has, err := conn.Schema().HasColumn(ctx, "schematest_users", "legacy"); err != nil || has {
			t.Errorf("HasColumn(legacy) = %t (%v), want it dropped", has, err)
		}

		// The changed column takes NULL and longer names now.
		long := strings.Repeat("a", 60)
		if err := db.Table("schematest_users").On(conn).Insert(ctx, db.Values{"name": long, "about": "-"}, db.Values{"name": nil, "about": "-"}); err != nil {
			t.Errorf("the changed column refused a value it should take: %v", err)
		}
		if err := db.Table("schematest_users").On(conn).Insert(ctx, db.Values{"name": "a", "about": "-", "email": "a@b.c"}, db.Values{"name": "b", "about": "-", "email": "a@b.c"}); !db.IsUniqueViolation(err) {
			t.Errorf("a second email failed with %v, want a unique violation", err)
		}

		if err := db.Table("schematest_users").On(conn).Insert(ctx, db.Values{"name": "c", "about": "-", "plan": "team"}); err != nil {
			t.Errorf("the changed enum refused its new value: %v", err)
		}
		if err := db.Table("schematest_users").On(conn).Insert(ctx, db.Values{"name": "d", "about": "-", "plan": "gold"}); err == nil {
			t.Error("the changed enum took a value it doesn't list")
		}
		err = conn.Schema().Alter(ctx, "schematest_users", func(table *db.Blueprint) {
			table.String("plan").Default("free").Change()
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Table("schematest_users").On(conn).Insert(ctx, db.Values{"name": "e", "about": "-", "plan": "gold"}); err != nil {
			t.Errorf("the enum changed to a string refused a value: %v", err)
		}
	})
}

func TestRenameAndDropTables(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		_ = conn.Schema().DropIfExists(ctx, "schematest_articles")
		create(t, conn, "schematest_drafts", func(table *db.Blueprint) {
			table.ID()
			table.Text("body")
		})

		if err := conn.Schema().Rename(ctx, "schematest_drafts", "schematest_articles"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Schema().DropIfExists(context.Background(), "schematest_articles") })
		for table, want := range map[string]bool{"schematest_drafts": false, "schematest_articles": true} {
			if has, err := conn.Schema().HasTable(ctx, table); err != nil || has != want {
				t.Errorf("HasTable(%s) = %t (%v), want %t", table, has, err, want)
			}
		}

		if err := conn.Schema().Drop(ctx, "schematest_articles"); err != nil {
			t.Fatal(err)
		}
		if err := conn.Schema().Drop(ctx, "schematest_articles"); err == nil {
			t.Error("Drop of a table that doesn't exist succeeded")
		}
		if err := conn.Schema().DropIfExists(ctx, "schematest_articles"); err != nil {
			t.Errorf("DropIfExists of a table that doesn't exist failed: %v", err)
		}
	})
}

func TestSQLiteRebuildsKeepTheRowsThatReferToTheTable(t *testing.T) {
	conn := open(t, "sqlite:"+t.TempDir()+"/rebuild.sqlite")
	ctx := conn.Context(t.Context())
	create(t, conn, "posts", func(table *db.Blueprint) {
		table.ID()
		table.ForeignID("parent_id").Nullable().References("posts").NullOnDelete()
		table.String("title").Index()
	})
	create(t, conn, "comments", func(table *db.Blueprint) {
		table.ID()
		table.ForeignID("post_id").Constrained().CascadeOnDelete()
	})
	if _, err := conn.Exec(ctx, "create view titles as select title from posts"); err != nil {
		t.Fatal(err)
	}
	if err := db.Table("posts").On(conn).Insert(ctx, db.Values{"id": 1, "parent_id": nil, "title": "First"}, db.Values{"id": 2, "parent_id": 1, "title": "Second"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Table("comments").On(conn).Insert(ctx, db.Values{"post_id": 1}, db.Values{"post_id": 2}); err != nil {
		t.Fatal(err)
	}

	// In a transaction with the checks on, dropping posts would delete the
	// comments, so the rebuild refuses.
	err := db.Transaction(ctx, func(ctx context.Context) error {
		return db.From(ctx).Schema().Alter(ctx, "posts", func(table *db.Blueprint) {
			table.String("title").Length(50).Change()
		})
	})
	if err == nil || !strings.Contains(err.Error(), "`comments` refers to it") {
		t.Errorf("the rebuild with checks on failed with %v", err)
	}

	err = conn.Schema().Alter(ctx, "posts", func(table *db.Blueprint) {
		table.String("title").Length(50).Nullable().Change()
		table.Timestamp("published_at").UseCurrent()
	})
	if err != nil {
		t.Fatal(err)
	}

	type countRow struct {
		Comments int64
		Posts    int64
		Titles   int64
		Indexes  int64
	}
	counts, err := conn.SelectOne[countRow](ctx, `select (select count(*) from comments) as comments, (select count(*) from posts where published_at is not null) as posts,
		(select count(*) from titles) as titles, (select count(*) from sqlite_master where type = 'index' and name = 'posts_title_index') as indexes`)
	if err != nil {
		t.Fatal(err)
	}
	if counts != (countRow{2, 2, 2, 1}) {
		t.Errorf("after the rebuild: %+v, want 2 comments, 2 posts, 2 titles, and the index", counts)
	}

	// The foreign keys still hold, both ways.
	if err := db.Table("comments").On(conn).Insert(ctx, db.Values{"post_id": 99}); db.FailureOf(err) != db.ForeignKeyViolation {
		t.Errorf("an orphan comment failed with %v, want a foreign key violation", err)
	}
	if _, err := db.Table("posts").On(conn).Where("id", "=", 1).Delete(ctx); err != nil {
		t.Fatal(err)
	}
	parent, err := db.Table("posts").On(conn).Where("id", "=", 2).Value[*int64](ctx, "parent_id")
	if err != nil || parent != nil {
		t.Errorf("the second post's parent is %v (%v), want it set to NULL", parent, err)
	}
}

func TestSQLiteRebuildsFailWhenTheyLeaveOrphans(t *testing.T) {
	conn := open(t, "sqlite:"+t.TempDir()+"/orphans.sqlite")
	ctx := conn.Context(t.Context())
	create(t, conn, "users", func(table *db.Blueprint) { table.ID() })
	create(t, conn, "posts", func(table *db.Blueprint) {
		table.ID()
		table.ForeignID("user_id")
	})
	if err := db.Table("posts").On(conn).Insert(ctx, db.Values{"user_id": 7}); err != nil {
		t.Fatal(err)
	}

	err := conn.Schema().Alter(ctx, "posts", func(table *db.Blueprint) {
		table.Foreign("user_id").References("users")
	})
	if err == nil || !strings.Contains(err.Error(), "leaves rows in `posts` that refer to rows missing from `users`") {
		t.Errorf("adding a foreign key that rows break failed with %v", err)
	}
	if has, _ := conn.Schema().HasTable(ctx, "__temp__posts"); has {
		t.Error("the failed rebuild left its table behind")
	}
}

func TestConstrainedFindsTheTableFromTheColumnsName(t *testing.T) {
	conn := open(t, "sqlite::memory:")
	ctx := conn.Context(t.Context())
	for table, column := range map[string]string{"analyses": "analysis_id", "staff": "staff_id", "salespeople": "salesperson_id"} {
		create(t, conn, table, func(table *db.Blueprint) { table.ID() })
		create(t, conn, "schematest_"+table+"_notes", func(table *db.Blueprint) {
			table.ForeignID(column).Constrained()
		})

		if err := db.Table(table).On(conn).Insert(ctx, db.Values{"id": 1}); err != nil {
			t.Fatal(err)
		}
		if err := db.Table("schematest_"+table+"_notes").On(conn).Insert(ctx, db.Values{column: 1}); err != nil {
			t.Errorf("a row of %s's notes failed: %v", table, err)
		}
	}
}

func TestBlueprintMistakesFailBeforeAnySQL(t *testing.T) {
	conn := open(t, "sqlite::memory:")

	err := conn.Schema().Create(t.Context(), "schematest_mistakes", func(table *db.Blueprint) {
		table.ID()
		table.Foreign("user_id")
	})
	if err == nil || !strings.Contains(err.Error(), "`schematest_mistakes_user_id_foreign` references no table") {
		t.Errorf("a foreign key without a table failed with %v", err)
	}
	if has, _ := conn.Schema().HasTable(t.Context(), "schematest_mistakes"); has {
		t.Error("the table was created anyway")
	}

	err = conn.Schema().Create(t.Context(), "schematest_mistakes", func(table *db.Blueprint) { table.String("token").Fixed() })
	if err == nil || !strings.Contains(err.Error(), "Fixed is for Binary columns") {
		t.Errorf("Fixed on a string column failed with %v, want an error", err)
	}

	err = conn.Schema().Create(t.Context(), "schematest_fulltext_mod", func(table *db.Blueprint) { table.Text("body").FullText() })
	if err == nil || !strings.Contains(err.Error(), "full-text indexes") {
		t.Errorf("Column.FullText on SQLite returned %v, want an error", err)
	}
	if has, _ := conn.Schema().HasTable(t.Context(), "schematest_fulltext_mod"); has {
		t.Error("Column.FullText created the table on SQLite anyway")
	}

	err = conn.Schema().Create(t.Context(), "schematest_spatial_mod", func(table *db.Blueprint) { table.Geometry("location").SpatialIndex() })
	if err == nil || !strings.Contains(err.Error(), "spatial indexes") {
		t.Errorf("Column.SpatialIndex on SQLite returned %v, want an error", err)
	}
	if has, _ := conn.Schema().HasTable(t.Context(), "schematest_spatial_mod"); has {
		t.Error("Column.SpatialIndex created the table on SQLite anyway")
	}
}

func TestChecksRefuseRowsThatBreakThemUntilDropped(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_products", func(table *db.Blueprint) {
			table.ID()
			table.Integer("price")
			table.Check("dbtest_products_price_check", "price >= 0")
		})
		products := db.Table("dbtest_products").On(conn)
		if err := products.Insert(ctx, db.Values{"price": 5}); err != nil {
			t.Fatal(err)
		}
		if err := products.Insert(ctx, db.Values{"price": -1}); err == nil {
			t.Error("a negative price was inserted, want the check to refuse it")
		}

		err := conn.Schema().Alter(ctx, "dbtest_products", func(table *db.Blueprint) {
			table.DropCheck("dbtest_products_price_check")
			table.Check("dbtest_products_price_cap", "price < 1000")
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := products.Insert(ctx, db.Values{"price": -1}); err != nil {
			t.Errorf("a negative price failed after its check was dropped: %v", err)
		}
		if err := products.Insert(ctx, db.Values{"price": 2000}); err == nil {
			t.Error("a price of 2000 was inserted, want the added check to refuse it")
		}
		if count, err := products.Count(ctx); err != nil || count != 2 {
			t.Errorf("the table holds %d rows (%v), want the 2 inserted before and after the change", count, err)
		}
	})
}

func TestWithoutForeignKeyConstraintsDeletesParentsBeforeChildren(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_owners", func(table *db.Blueprint) {
			table.ID()
		})
		create(t, conn, "dbtest_pets", func(table *db.Blueprint) {
			table.ID()
			table.ForeignID("owner_id").References("dbtest_owners").Deferrable()
		})
		var owner int64
		if conn.Dialect() == db.SQLServer {
			if err := db.Transaction(ctx, func(ctx context.Context) error {
				if _, err := db.From(ctx).Exec(ctx, "set identity_insert [dbtest_owners] on"); err != nil {
					return err
				}
				owner = insert(t, db.From(ctx), "dbtest_owners", db.Values{"id": 1})
				_, err := db.From(ctx).Exec(ctx, "set identity_insert [dbtest_owners] off")
				return err
			}); err != nil {
				t.Fatal(err)
			}
		} else {
			owner = insert(t, conn, "dbtest_owners", db.Values{"id": 1})
		}
		insert(t, conn, "dbtest_pets", db.Values{"owner_id": owner})

		err := conn.Schema().WithoutForeignKeyConstraints(ctx, func(ctx context.Context) error {
			if _, err := db.Table("dbtest_owners").Delete(ctx); err != nil {
				return err
			}
			_, err := db.Table("dbtest_pets").Delete(ctx)
			return err
		})
		if err != nil {
			t.Fatalf("deleting the owners before their pets failed: %v", err)
		}

		if err := db.Table("dbtest_pets").On(conn).Insert(ctx, db.Values{"owner_id": 99}); db.FailureOf(err) != db.ForeignKeyViolation {
			t.Errorf("an orphan inserted afterward failed with %v, want the checks back on", err)
		}

		err = conn.Schema().WithoutForeignKeyConstraints(ctx, func(ctx context.Context) error {
			return db.Table("dbtest_pets").Insert(ctx, db.Values{"owner_id": 99})
		})
		if conn.Dialect() == db.MySQL || conn.Dialect() == db.MariaDB {
			if err != nil {
				t.Errorf("MySQL refused an orphan with the checks off: %v", err)
			}
		} else if err == nil {
			t.Error("an orphan left when the work ended committed, want the check at the end to refuse it")
		}
	})
}

func TestSchemaInspectionReadsTablesColumnsIndexesAndForeignKeys(t *testing.T) {
	eachIsolatedDatabase(t, func(t *testing.T, conn *db.DB, _ string) {
		ctx := conn.Context(t.Context())
		schema := conn.Schema()
		create(t, conn, "teams", func(table *db.Blueprint) {
			table.ID()
		})
		create(t, conn, "members", func(table *db.Blueprint) {
			table.ID()
			table.String("email").Unique().Comment("Where invitations go")
			table.ForeignID("team_id").Constrained().CascadeOnDelete()
			table.NullableMorphs("invitable")
		})
		if _, err := conn.Exec(ctx, "create view member_emails as select email from members"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = conn.Exec(context.Background(), "drop view if exists member_emails") })

		tables, err := schema.Tables(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, table := range tables {
			names = append(names, table.Name)
		}
		if diff := cmp.Diff([]string{"members", "teams"}, names); diff != "" {
			t.Errorf("tables differ (-want +got):\n%s", diff)
		}
		views, err := schema.Views(ctx)
		if err != nil || len(views) != 1 || views[0].Name != "member_emails" || !strings.Contains(strings.ToLower(views[0].Definition), "email") {
			t.Errorf("Views = %+v (%v), want member_emails", views, err)
		}
		for view, want := range map[string]bool{"member_emails": true, "MEMBER_EMAILS": true, "members": false} {
			if got, err := schema.HasView(ctx, view); err != nil || got != want {
				t.Errorf("HasView(%q) = %t (%v), want %t", view, got, err, want)
			}
		}
		for _, c := range []struct {
			columns []string
			want    bool
		}{{[]string{"email", "TEAM_ID"}, true}, {[]string{"email", "missing"}, false}, {nil, true}} {
			if got, err := schema.HasColumns(ctx, "members", c.columns...); err != nil || got != c.want {
				t.Errorf("HasColumns(%v) = %t (%v), want %t", c.columns, got, err, c.want)
			}
		}

		columns, err := schema.Columns(ctx, "members")
		if err != nil {
			t.Fatal(err)
		}
		names = nil
		for _, column := range columns {
			names = append(names, column.Name)
		}
		if diff := cmp.Diff([]string{"id", "email", "team_id", "invitable_type", "invitable_id"}, names); diff != "" {
			t.Errorf("columns differ (-want +got):\n%s", diff)
		}
		if !columns[0].AutoIncrement || columns[1].AutoIncrement || columns[1].Nullable || !columns[3].Nullable || !columns[4].Nullable {
			t.Errorf("columns are %+v, want only id auto-incrementing and the morphs nullable", columns)
		}
		if conn.Dialect() != db.SQLite && columns[1].Comment != "Where invitations go" {
			t.Errorf("email's comment is %q, want the one the blueprint gave it", columns[1].Comment)
		}

		indexes, err := schema.Indexes(ctx, "members")
		if err != nil {
			t.Fatal(err)
		}
		primary := slices.IndexFunc(indexes, func(index db.IndexInfo) bool { return index.Primary })
		if primary < 0 || !slices.Equal(indexes[primary].Columns, []string{"id"}) {
			t.Errorf("indexes are %+v, want a primary key on id", indexes)
		}
		checks := []struct {
			unique  bool
			columns []string
			want    bool
		}{
			{true, []string{"email"}, true},
			{true, []string{"members_email_unique"}, true},
			{false, []string{"invitable_type", "invitable_id"}, true},
			{false, []string{"members_invitable_type_invitable_id_index"}, true},
			{true, []string{"invitable_type", "invitable_id"}, false},
			{false, []string{"invitable_id", "invitable_type"}, false},
		}
		for _, c := range checks {
			has := schema.HasIndex
			if c.unique {
				has = schema.HasUnique
			}
			if got, err := has(ctx, "members", c.columns...); err != nil || got != c.want {
				t.Errorf("has index (unique %t) %v = %t (%v), want %t", c.unique, c.columns, got, err, c.want)
			}
		}

		keys, err := schema.ForeignKeys(ctx, "members")
		if err != nil {
			t.Fatal(err)
		}
		if len(keys) != 1 || !slices.Equal(keys[0].Columns, []string{"team_id"}) || keys[0].ForeignTable != "teams" ||
			!slices.Equal(keys[0].ForeignColumns, []string{"id"}) || keys[0].OnDelete != "cascade" {
			t.Errorf("foreign keys are %+v, want team_id referencing teams.id, cascading on delete", keys)
		}
		if conn.Dialect() != db.SQLite && keys[0].Name != "members_team_id_foreign" {
			t.Errorf("the foreign key is named %q, want members_team_id_foreign", keys[0].Name)
		}

		err = schema.Alter(ctx, "members", func(table *db.Blueprint) { table.DropMorphs("invitable") })
		if err != nil {
			t.Fatal(err)
		}
		if has, err := schema.HasIndex(ctx, "members", "invitable_type", "invitable_id"); err != nil || has {
			t.Errorf("after DropMorphs, the morphs' index exists = %t (%v)", has, err)
		}
		if has, err := schema.HasColumn(ctx, "members", "invitable_id"); err != nil || has {
			t.Errorf("after DropMorphs, invitable_id exists = %t (%v)", has, err)
		}

		if conn.Dialect() != db.Postgres {
			if _, err := schema.Types(ctx); err == nil {
				t.Error("Types succeeded outside PostgreSQL, want an error")
			}
			return
		}
		if _, err := conn.Exec(ctx, "create type mood as enum ('happy', 'sad')"); err != nil {
			t.Fatal(err)
		}
		types, err := schema.Types(ctx)
		if err != nil || !slices.Contains(types, db.TypeInfo{Name: "mood", Schema: "public", Kind: "enum"}) {
			t.Errorf("Types = %+v (%v), want the mood enum", types, err)
		}
	})
}

func TestSetAndSpatialColumns(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		mysql := conn.Dialect() == db.MySQL || conn.Dialect() == db.MariaDB
		if !mysql {
			err := conn.Schema().Create(ctx, "dbtest_places", func(table *db.Blueprint) { table.Set("tags", "a") })
			if err == nil || !strings.Contains(err.Error(), "MySQL and MariaDB") {
				t.Errorf("a set column outside MySQL was created with %v, want an error", err)
			}
		}
		if conn.Dialect() == db.SQLite {
			err := conn.Schema().Create(ctx, "dbtest_places", func(table *db.Blueprint) {
				table.Geometry("location")
				table.SpatialIndex("location")
			})
			if err == nil || !strings.Contains(err.Error(), "SQLite") {
				t.Errorf("a spatial index on SQLite was created with %v, want an error", err)
			}
		}
		if !mysql {
			// PostgreSQL needs PostGIS for spatial columns, which the test
			// server doesn't have.
			return
		}

		create(t, conn, "dbtest_places", func(table *db.Blueprint) {
			table.ID()
			table.Set("amenities", "parking", "wifi", "pool")
			table.Geometry("location")
			table.Geography("area").Nullable()
			table.SpatialIndex("location")
		})
		err := db.Table("dbtest_places").On(conn).Insert(ctx, db.Values{"amenities": "wifi,parking", "location": db.Raw("ST_GeomFromText('POINT(1 2)')")})
		if err != nil {
			t.Fatal(err)
		}
		amenities, err := db.Table("dbtest_places").On(conn).Value[string](ctx, "amenities")
		if err != nil || amenities != "parking,wifi" {
			t.Errorf("amenities = %q (%v), want parking,wifi in the set's order", amenities, err)
		}
		if err := db.Table("dbtest_places").On(conn).Insert(ctx, db.Values{"amenities": "spa", "location": db.Raw("ST_GeomFromText('POINT(1 2)')")}); err == nil {
			t.Error("a value outside the set was inserted, want it refused")
		}
		if has, err := conn.Schema().HasIndex(ctx, "dbtest_places", "dbtest_places_location_spatialindex"); err != nil || !has {
			t.Errorf("the spatial index exists = %t (%v)", has, err)
		}
	})
}

func TestTimeColumnsKeepTheConnectionsPrecisionAndTruncate(t *testing.T) {
	for _, c := range []struct {
		name      string
		precision time.Duration
		want      time.Time
	}{
		// Rounding would read 12:00:00.123457, and with whole seconds,
		// 12:00:01, a moment after the time was written.
		{"microseconds", 0, time.Date(2026, 11, 10, 12, 0, 0, 123_456_000, time.UTC)},
		{"milliseconds", time.Millisecond, time.Date(2026, 11, 10, 12, 0, 0, 123_000_000, time.UTC)},
		{"whole seconds", time.Second, time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, u := range databaseURLs(t) {
				t.Run(u.name, func(t *testing.T) {
					if u.url == "" {
						t.Skip("no database URL is set")
					}
					conn, err := db.Open(db.Config{URL: u.url, TimePrecision: c.precision}, drivers...)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = conn.Close() })
					testTimePrecision(t, conn, c.want)
				})
			}
		})
	}

	if _, err := db.Open(db.Config{URL: "sqlite::memory:", TimePrecision: 5 * time.Millisecond}, drivers...); err == nil || !strings.Contains(err.Error(), "power of ten") {
		t.Errorf("a precision of 5ms opened with %v, want an error that asks for a power of ten", err)
	}
}

func testTimePrecision(t *testing.T, conn *db.DB, want time.Time) {
	ctx := conn.Context(t.Context())
	create(t, conn, "dbtest_moments", func(table *db.Blueprint) {
		table.ID()
		table.Timestamp("at")
		table.DateTime("local")
	})

	written := time.Date(2026, 11, 10, 12, 0, 0, 999_999_999, time.UTC).Add(-876_543_210)
	if err := db.Table("dbtest_moments").Insert(ctx, db.Values{"at": written, "local": &written}); err != nil {
		t.Fatal(err)
	}
	type momentRow struct{ At, Local time.Time }
	got, err := db.Table("dbtest_moments").Select("at", "local").First[momentRow](ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !got.At.Equal(want) || !got.Local.Equal(want) {
		t.Errorf("wrote %v and read %v and %v, want %v", written, got.At, got.Local, want)
	}
	if found, err := db.Table("dbtest_moments").Where("at", "<=", written).Exists(ctx); err != nil || !found {
		t.Errorf("the row isn't at or before the time it was written at (%v)", err)
	}
}

func TestColumnIndexModifiersPlacementAndLargeTableOptions(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		schema := conn.Schema()
		create(t, conn, "dbtest_articles", func(table *db.Blueprint) {
			table.ID()
			table.String("title")
			table.Text("body")
			table.Binary("digest").Length(16).Fixed()
		})

		err := schema.Alter(ctx, "dbtest_articles", func(table *db.Blueprint) {
			table.After("id", func(table *db.Blueprint) {
				table.String("slug").Nullable().Instant()
				table.String("subtitle").Nullable().Lock(db.LockNone)
			})
			table.Index("title").Lock(db.LockShared)
		})
		if err != nil {
			t.Fatal(err)
		}
		columns, err := schema.Columns(ctx, "dbtest_articles")
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, column := range columns {
			names = append(names, column.Name)
		}
		want := []string{"id", "title", "body", "digest", "slug", "subtitle"}
		if conn.Dialect() == db.MySQL || conn.Dialect() == db.MariaDB {
			want = []string{"id", "slug", "subtitle", "title", "body", "digest"}
			if digest := columns[5]; digest.Type != "binary(16)" {
				t.Errorf("a fixed binary column is %s, want binary(16)", digest.Type)
			}
		}
		if diff := cmp.Diff(want, names); diff != "" {
			t.Errorf("columns differ (-want +got):\n%s", diff)
		}
		if has, err := schema.HasIndex(ctx, "dbtest_articles", "title"); err != nil || !has {
			t.Errorf("the index built under a lock exists = %t (%v)", has, err)
		}

		if err := schema.Alter(ctx, "dbtest_articles", func(table *db.Blueprint) { table.DropColumn("subtitle").Instant() }); err != nil {
			t.Fatal(err)
		}
		if has, err := schema.HasColumn(ctx, "dbtest_articles", "subtitle"); err != nil || has {
			t.Errorf("after an instant drop, subtitle exists = %t (%v)", has, err)
		}

		if conn.Dialect() == db.SQLite || conn.Dialect() == db.SQLServer {
			return
		}
		err = schema.Alter(ctx, "dbtest_articles", func(table *db.Blueprint) {
			table.Text("summary").Nullable().FullText()
		})
		if err != nil {
			t.Fatal(err)
		}
		if has, err := schema.HasIndex(ctx, "dbtest_articles", "dbtest_articles_summary_fulltext"); err != nil || !has {
			t.Errorf("the column's full-text index exists = %t (%v)", has, err)
		}
	})
}
