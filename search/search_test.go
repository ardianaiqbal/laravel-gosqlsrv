package search_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
	"go.laravel.com/event"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/pagination"
	"go.laravel.com/queuetest"
	"go.laravel.com/search"
)

type author struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (author) TableName() string { return "searchtest_authors" }

type post struct {
	ID        int64     `json:"id"`
	UserID    int64     `json:"user_id" search:"filterable"`
	Title     string    `json:"title" search:"text,weight=3"`
	Slug      string    `json:"slug" search:"prefix,filterable"`
	Body      string    `json:"body" search:"fulltext"`
	Published bool      `json:"published" search:"filterable"`
	Views     int64     `json:"views"`
	CreatedAt time.Time `json:"created_at" search:"filterable,sortable"`
	UpdatedAt time.Time `json:"updated_at"`
	User      *author   `json:"user,omitzero" model:"belongs_to,foreign_key=user_id"`
}

func (post) TableName() string { return "searchtest_posts" }

// published is a post whose index holds only the published rows.
type published struct {
	ID        int64     `json:"id"`
	Title     string    `json:"title" search:"text"`
	Published bool      `json:"published"`
	Views     int64     `json:"views"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (published) TableName() string   { return "searchtest_posts" }
func (published) SearchIndex() string { return "published_posts" }

func (published) SearchIndexed(q *model.Builder[published]) *model.Builder[published] {
	return q.WhereEq("published", true)
}

// counted is a published post that reindexes only when its title changes.
type counted published

func (counted) TableName() string   { return "searchtest_posts" }
func (counted) SearchIndex() string { return "counted_posts" }

func (counted) SearchIndexed(q *model.Builder[counted]) *model.Builder[counted] {
	return q.WhereEq("published", true)
}

func (counted) SearchNeedsReindex(e model.Updated[counted]) bool {
	_, ok := e.Changed("title")
	return ok
}

var drivers = []db.Driver{sqlite.Driver, postgres.Driver, mysql.Driver, sqlserver.Driver}

// databases are the databases that tests run on: SQLite, and PostgreSQL,
// MySQL, MariaDB, and SQL Server when LARAVEL_TEST_POSTGRES_URL,
// LARAVEL_TEST_MYSQL_URL, LARAVEL_TEST_MARIADB_URL, and
// LARAVEL_TEST_SQLSERVER_URL are set.
func databases(t *testing.T) []struct{ name, url string } {
	return []struct{ name, url string }{
		{"sqlite", "sqlite://" + filepath.Join(t.TempDir(), "database.sqlite")},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"mariadb", os.Getenv("LARAVEL_TEST_MARIADB_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	}
}

// eachDatabase runs test on each of [databases], with empty author and post
// tables and a configuration for an application on them.
func eachDatabase(t *testing.T, test func(t *testing.T, cfg *config.Config, conn *db.DB)) {
	t.Helper()
	for _, u := range databases(t) {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			conn, err := db.Open(db.Config{URL: u.url}, drivers...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			createTables(t, conn)

			cfg := laraveltest.Config()
			cfg.Database.URL = u.url
			test(t, cfg, conn)
		})
	}
}

// sqliteConfig returns a configuration for an application on a new SQLite
// database, whose tables each of create makes.
func sqliteConfig(t *testing.T, create ...func(t *testing.T, conn *db.DB)) *config.Config {
	t.Helper()
	file := "sqlite://" + filepath.Join(t.TempDir(), "database.sqlite")
	conn, err := db.Open(db.Config{URL: file}, drivers...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	for _, create := range create {
		create(t, conn)
	}
	cfg := laraveltest.Config()
	cfg.Database.URL = file

	return cfg
}

func createTables(t *testing.T, conn *db.DB) {
	t.Helper()
	ctx, schema := t.Context(), conn.Schema()
	order := []string{"searchtest_authors", "searchtest_posts", "searchtest_jobs", "searchtest_failed_jobs", "searchtest_cache", "searchtest_cache_locks"}
	for _, name := range slices.Backward(order) {
		if err := schema.DropIfExists(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	tables := map[string]func(table *db.Blueprint){
		"searchtest_authors": func(table *db.Blueprint) {
			table.ID()
			table.String("name")
		},
		"searchtest_posts": func(table *db.Blueprint) {
			table.ID()
			table.BigInteger("user_id")
			table.String("title")
			table.String("slug")
			table.Text("body")
			table.Boolean("published")
			table.BigInteger("views").Default(0)
			table.Timestamps()
			if conn.Dialect() != db.SQLite && conn.Dialect() != db.SQLServer {
				table.FullText("body")
			}
		},
		"searchtest_jobs": func(table *db.Blueprint) {
			table.ID()
			table.String("queue").Index()
			table.LongText("payload")
			table.Integer("attempts").Default(0)
			table.Timestamp("reserved_at").Nullable()
			table.Timestamp("available_at")
			table.Timestamp("created_at")
		},
		"searchtest_cache": func(table *db.Blueprint) {
			table.String("key").Primary()
			table.MediumText("value")
			table.Timestamp("expiration").Index()
		},
		"searchtest_cache_locks": func(table *db.Blueprint) {
			table.String("key").Primary()
			table.String("owner")
			table.Timestamp("expiration").Index()
		},
		"searchtest_failed_jobs": func(table *db.Blueprint) {
			table.ID()
			table.String("uuid").Unique()
			table.Text("connection")
			table.Text("queue")
			table.LongText("payload")
			table.LongText("exception")
			table.Timestamp("failed_at")
		},
	}
	for _, name := range order {
		if err := schema.Create(ctx, name, tables[name]); err != nil {
			t.Fatal(err)
		}
	}
}

func useDatabaseQueue(cfg *config.Config) {
	cfg.Queue.Default = "database"
	jobs := cfg.Queue.Connections["database"]
	jobs.Table = "searchtest_jobs"
	cfg.Queue.Connections["database"] = jobs
	cfg.Queue.Failed.Table = "searchtest_failed_jobs"
}

func newClient(t *testing.T, cfg *config.Config) *laraveltest.Client {
	t.Helper()

	return laraveltest.New(t, laravel.Options{
		Config:     cfg,
		Drivers:    drivers,
		Searchable: []any{post{}, published{}, counted{}},
	})
}

// seed creates Taylor, Abigail, and their posts.
func seed(t *testing.T, ctx context.Context) (taylor, abigail author, posts []post) {
	t.Helper()
	taylor, abigail = author{Name: "Taylor"}, author{Name: "Abigail"}
	for _, a := range []*author{&taylor, &abigail} {
		if err := model.Create(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	for i, p := range []post{
		{UserID: taylor.ID, Title: "Hello World", Slug: "hello-world", Body: "A first post.", Published: true},
		{UserID: taylor.ID, Title: "Carbonara at home", Slug: "carbonara", Body: "Guanciale, eggs, and pecorino.", Published: true},
		{UserID: abigail.ID, Title: "Weeknight dinners", Slug: "weeknight-dinners", Body: "Carbonara takes fifteen minutes.", Published: true},
		{UserID: abigail.ID, Title: "Draft about carbonara", Slug: "draft", Body: "Unfinished.", Published: false},
	} {
		p.CreatedAt = at.AddDate(0, 0, i)
		if err := model.Create(ctx, &p); err != nil {
			t.Fatal(err)
		}
		posts = append(posts, p)
	}

	return taylor, abigail, posts
}

func titlesOf[T any](models []T) []string {
	out := make([]string, len(models))
	for i, m := range models {
		out[i] = reflect.ValueOf(m).FieldByName("Title").String()
	}

	return out
}

func sortedTitles[T any](models []T) []string {
	out := titlesOf(models)
	slices.Sort(out)

	return out
}

func mustTitles[T any](t *testing.T, models []T, err error) []string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}

	return titlesOf(models)
}

func mustSortedTitles[T any](t *testing.T, models []T, err error) []string {
	t.Helper()
	out := mustTitles(t, models, err)
	slices.Sort(out)

	return out
}

func TestTheDatabaseEngineMatchesEachTaggedTextField(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		ctx := newClient(t, cfg).Context()
		seed(t, ctx)

		for _, test := range []struct {
			terms string
			want  []string
		}{
			// The title contains the terms, without regard to case.
			{"hello", []string{"Hello World"}},
			// The slug starts with the terms, and "dinners" is only in its middle.
			{"weeknight", []string{"Weeknight dinners"}},
			{"dinners", []string{"Weeknight dinners"}},
			// "carbonara" is in two titles and, as a word, in a body.
			{"carbonara", []string{"Carbonara at home", "Draft about carbonara", "Weeknight dinners"}},
			// "eggs" is a word of the body only.
			{"eggs", []string{"Carbonara at home"}},
		} {
			found, err := search.Query[post](test.terms).Get(ctx)
			if got := mustSortedTitles(t, found, err); !slices.Equal(got, test.want) {
				t.Errorf("searching %q found %q, want %q", test.terms, got, test.want)
			}
		}

		// "world" is in the middle of a slug, which matches from its start.
		found, err := search.Query[post]("-world").Get(ctx)
		if got := mustTitles(t, found, err); len(got) != 0 {
			t.Errorf("searching the middle of a prefix field found %q, want nothing", got)
		}
	})
}

func TestSearchesFilterSortAndLimit(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		ctx := newClient(t, cfg).Context()
		taylor, abigail, posts := seed(t, ctx)
		carbonara := search.Query[post]("carbonara")
		onlyAbigails := func(b *search.Builder[post]) *search.Builder[post] { return b.WhereEq("user_id", abigail.ID) }

		for name, test := range map[string]struct {
			query *search.Builder[post]
			want  []string
		}{
			"WhereEq":    {carbonara.WhereEq("published", true), []string{"Carbonara at home", "Weeknight dinners"}},
			"WhereNe":    {carbonara.WhereNe("user_id", abigail.ID), []string{"Carbonara at home"}},
			"WhereIn":    {carbonara.WhereIn("user_id", []int64{taylor.ID, abigail.ID}), []string{"Carbonara at home", "Draft about carbonara", "Weeknight dinners"}},
			"WhereNotIn": {carbonara.WhereNotIn("id", []int64{posts[1].ID}), []string{"Draft about carbonara", "Weeknight dinners"}},
			"WhereGe":    {carbonara.WhereGe("created_at", posts[2].CreatedAt), []string{"Draft about carbonara", "Weeknight dinners"}},
			"WhereLt":    {carbonara.WhereLt("created_at", posts[2].CreatedAt), []string{"Carbonara at home"}},
			"When false": {carbonara.When(false, onlyAbigails), []string{"Carbonara at home", "Draft about carbonara", "Weeknight dinners"}},
			"When true":  {carbonara.When(true, onlyAbigails), []string{"Draft about carbonara", "Weeknight dinners"}},
		} {
			found, err := test.query.Get(ctx)
			if got := mustSortedTitles(t, found, err); !slices.Equal(got, test.want) {
				t.Errorf("%s found %q, want %q", name, got, test.want)
			}
		}

		oldest, err := carbonara.Oldest("created_at").Limit(2).Get(ctx)
		if err != nil || len(oldest) != 2 || oldest[0].Title != "Carbonara at home" || oldest[1].Title != "Weeknight dinners" {
			t.Errorf("the two oldest are %+v (%v), want Carbonara at home, then Weeknight dinners", oldest, err)
		}
		latest, err := carbonara.Latest("created_at").First(ctx)
		if err != nil || latest.Title != "Draft about carbonara" {
			t.Errorf("the latest is %q (%v), want Draft about carbonara", latest.Title, err)
		}
		keys, err := carbonara.OrderByDesc("id").Keys(ctx)
		if want := []any{posts[3].ID, posts[2].ID, posts[1].ID}; err != nil || !slices.Equal(keys, want) {
			t.Errorf("Keys returned %v (%v), want %v", keys, err, want)
		}
		withUser, err := carbonara.WhereEq("user_id", taylor.ID).With("user").First(ctx)
		if err != nil || withUser.User == nil || withUser.User.Name != "Taylor" {
			t.Errorf("With loaded %+v (%v), want the post's author", withUser.User, err)
		}
	})
}

func TestTheDatabaseEngineRanksFullTextMatches(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		if conn.Dialect() == db.SQLite || conn.Dialect() == db.SQLServer {
			t.Skip("no full-text search to rank by")
		}
		ctx := newClient(t, cfg).Context()
		_, _, posts := seed(t, ctx)
		long := post{UserID: posts[0].UserID, Title: "Pasta", Slug: "pasta", Body: "Carbonara, carbonara, and more carbonara."}
		if err := model.Create(ctx, &long); err != nil {
			t.Fatal(err)
		}

		// The body that says carbonara three times ranks first, though its key
		// is the newest. Titles that only contain it rank last, newest first.
		keys, err := search.Query[post]("carbonara").Keys(ctx)
		if want := []any{long.ID, posts[2].ID, posts[3].ID, posts[1].ID}; err != nil || !slices.Equal(keys, want) {
			t.Errorf("the keys are %v (%v), want %v", keys, err, want)
		}
	})
}

// bodyOnly is a post whose only searchable field is fulltext, which
// PostgreSQL indexes directly without a union.
type bodyOnly struct {
	ID   int64  `json:"id"`
	Body string `json:"body" search:"fulltext"`
}

func (bodyOnly) TableName() string   { return "searchtest_posts" }
func (bodyOnly) SearchIndex() string { return "body_only_posts" }

// indexedMixedPost mixes text and fulltext with a SearchIndexed scope so tests
// verify the scope and outer filters apply to both union branches on PostgreSQL.
type indexedMixedPost struct {
	ID        int64   `json:"id"`
	UserID    int64   `json:"user_id" search:"filterable"`
	Title     string  `json:"title" search:"text"`
	Body      string  `json:"body" search:"fulltext"`
	Published bool    `json:"published"`
	User      *author `json:"user,omitzero" model:"belongs_to,foreign_key=user_id"`
}

func (indexedMixedPost) TableName() string   { return "searchtest_posts" }
func (indexedMixedPost) SearchIndex() string { return "indexed_mixed_posts" }

func (indexedMixedPost) SearchIndexed(q *model.Builder[indexedMixedPost]) *model.Builder[indexedMixedPost] {
	return q.WhereEq("published", true).With("user")
}

func TestTheDatabaseEngineUsesThePostgresFullTextIndexBesideLikeMatches(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		client := laraveltest.New(t, laravel.Options{
			Config:     cfg,
			Drivers:    drivers,
			Searchable: []any{post{}, bodyOnly{}, indexedMixedPost{}},
		})
		ctx := client.Context()
		taylor, _, _ := seed(t, ctx)

		mixed := search.Query[indexedMixedPost]("carbonara").WhereEq("user_id", taylor.ID)
		got, err := mixed.Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Title != "Carbonara at home" || got[0].User == nil || got[0].User.Name != "Taylor" {
			t.Fatalf("filtered mixed SearchIndexed query returned %+v, want Carbonara at home with Taylor loaded", got)
		}

		sql, args, err := search.DatabaseSQL(ctx, mixed)
		if err != nil {
			t.Fatal(err)
		}
		if conn.Dialect() != db.Postgres {
			if strings.Contains(sql, " union ") || strings.Contains(sql, " in (") {
				t.Errorf("%s should keep a plain OR without a union or subquery:\n%s", conn.Dialect(), sql)
			}
			return
		}

		likesBranch, fullTextBranch, ok := strings.Cut(sql, " union ")
		if !ok {
			t.Fatalf("PostgreSQL mixed search should union the like and full-text keys:\n%s", sql)
		}
		for _, branch := range []string{likesBranch, fullTextBranch} {
			if !strings.Contains(branch, `"searchtest_posts"."user_id"`) {
				t.Errorf("outer filter missing from union branch:\n%s", sql)
			}
			if !strings.Contains(branch, `"searchtest_posts"."published"`) {
				t.Errorf("SearchIndexed filter missing from union branch:\n%s", sql)
			}
		}

		fullTextOnlySQL, _, err := search.DatabaseSQL(ctx, search.Query[bodyOnly]("carbonara"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(fullTextOnlySQL, " union ") {
			t.Errorf("a fulltext-only model needs no union:\n%s", fullTextOnlySQL)
		}

		err = db.Transaction(ctx, func(ctx context.Context) error {
			if _, err := db.Exec(ctx, "set local enable_seqscan = off"); err != nil {
				return err
			}
			lines, err := db.Select[string](ctx, "explain "+sql, args...)
			if plan := strings.Join(lines, "\n"); err == nil && !strings.Contains(plan, "searchtest_posts_body_fulltext") {
				t.Errorf("the search didn't use searchtest_posts_body_fulltext:\n%s\n%s", sql, plan)
			}

			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// postFields holds a post's columns, which shared embeds with its ID.
type postFields struct {
	ID    int64  `json:"id"`
	Title string `json:"title" search:"text"`
	Slug  string `json:"slug" search:"filterable"`
}

type shared struct {
	postFields
	UserID    int64     `json:"user_id"`
	Body      string    `json:"body"`
	Published bool      `json:"published"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (shared) TableName() string   { return "searchtest_posts" }
func (shared) SearchIndex() string { return "shared_posts" }

func TestAModelsKeyMayComeFromAnEmbeddedStruct(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{shared{}}})
		ctx := client.Context()
		first := shared{postFields: postFields{Title: "Carbonara at home", Slug: "carbonara"}}
		second := shared{postFields: postFields{Title: "Carbonara for two", Slug: "for-two"}}
		for _, p := range []*shared{&first, &second} {
			if err := model.Create(ctx, p); err != nil {
				t.Fatal(err)
			}
		}

		keys, err := search.Query[shared]("carbonara").Keys(ctx)
		if want := []any{second.ID, first.ID}; err != nil || !slices.Equal(keys, want) {
			t.Errorf("the database engine found %v, %v, want %v, newest first", keys, err, want)
		}
		index := newMemory(t, client)
		if err := search.Sync(ctx, []shared{first, second}); err != nil {
			t.Fatal(err)
		}
		index.AssertIndexed(first)
		index.AssertIndexed(second)
	})
}

func TestAnEmptySearchListsEveryIndexedRowThatPassesTheFilters(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		ctx := newClient(t, cfg).Context()
		taylor, _, _ := seed(t, ctx)

		for _, terms := range []string{"", "   "} {
			got, err := search.Query[post](terms).WhereEq("user_id", taylor.ID).OrderBy("created_at").Get(ctx)
			if names := mustTitles(t, got, err); !slices.Equal(names, []string{"Hello World", "Carbonara at home"}) {
				t.Errorf("searching %q for Taylor's posts found %q, want both, oldest first", terms, names)
			}
		}
		got, err := search.Query[published]("").Get(ctx)
		if names := mustTitles(t, got, err); !slices.Equal(names, []string{"Weeknight dinners", "Carbonara at home", "Hello World"}) {
			t.Errorf("an empty search of the published posts found %q, want them newest first", names)
		}
		page, err := search.Query[post]("").Paginate(ctx, pagination.Page{Number: 1, Size: 3})
		if err != nil || page.Total() != 4 || len(page.Items()) != 3 {
			t.Errorf("the first page of an empty search has %d of %d posts, %v, want 3 of 4", len(page.Items()), page.Total(), err)
		}
	})
}

func TestSearchesNeedTaggedFiltersAndSorts(t *testing.T) {
	ctx := newClient(t, laraveltest.Config()).Context()

	for name, test := range map[string]struct {
		query *search.Builder[post]
		want  string
	}{
		"filter":   {search.Query[post]("hi").WhereEq("views", 3), "search: a search of `search_test.post` can't filter on `views`, which isn't tagged `search:\"filterable\"`; add `filterable` to the search tag of `search_test.post`'s `Views` field"},
		"sort":     {search.Query[post]("hi").OrderBy("title"), "search: a search of `search_test.post` can't sort on `title`, which isn't tagged `search:\"sortable\"`; add `sortable` to the search tag of `search_test.post`'s `Title` field"},
		"column":   {search.Query[post]("hi").WhereEq("titel", 3), "search: `search_test.post` has no column `titel`"},
		"no slice": {search.Query[post]("hi").WhereIn("user_id", 5), "search: WhereIn takes a slice of values for `user_id`, but got 5, an int"},
		// The database runs no request, so an engine's own filter would
		// silently drop.
		"options": {search.Query[post]("hi").Options(map[string]any{"filter": "user_id = 1"}), "search: the `database` engine runs `search.Query[search_test.post]` as a query of the model's table, so it has no request for Options; use the Where methods and Limit, or set SEARCH_ENGINE to an engine that keeps an index"},
	} {
		if _, err := test.query.Get(ctx); err == nil || err.Error() != test.want {
			t.Errorf("%s returned %v, want %q", name, err, test.want)
		}
	}
	type unlisted struct{ ID int64 }
	if _, err := search.Query[unlisted]("hi").Get(ctx); err == nil || !strings.Contains(err.Error(), "list search_test.unlisted{} in laravel.Options.Searchable") {
		t.Errorf("searching an unlisted model returned %v", err)
	}
}

func TestLimitIsPositive(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Search.Engine = "discard"
	ctx := newClient(t, cfg).Context()

	for _, n := range []int{0, -1} {
		want := fmt.Sprintf("search: Limit takes a positive number of models, but the search of `search_test.post` passed %d; pass at least 1, or remove Limit", n)
		if _, err := search.Query[post]("hi").Limit(n).Get(ctx); err == nil || err.Error() != want {
			t.Errorf("Limit(%d) returned %v, want %q", n, err, want)
		}
	}
}

func TestEnginesWithoutIndexesHaveNoIndexToChange(t *testing.T) {
	for _, engine := range []string{"database", "discard"} {
		cfg := laraveltest.Config()
		cfg.Search.Engine = engine
		client := newClient(t, cfg)
		nothing := "The `" + engine + "` engine keeps no indexes, so there's nothing to do."
		client.Command("search:index").AssertSuccessful().AssertErrorOutputContains(nothing)
		client.Command("search:index post").AssertSuccessful().AssertErrorOutputContains(nothing)
		client.Command("search:import post").AssertSuccessful().AssertErrorOutputContains(nothing)
		client.Command("search:flush post").AssertSuccessful().AssertErrorOutputContains(nothing)
		client.Command("search:delete-index post").AssertSuccessful().AssertErrorOutputContains(nothing)
		// An old index's name succeeds so a deploy script that deletes it runs
		// on every engine, while commands taking a model still reject unknown ones.
		client.Command("search:delete-index old_posts").AssertSuccessful().AssertErrorOutputContains(nothing)
		client.Command("search:index Nope").AssertFailed().AssertErrorOutputContains("no searchable model is called `Nope`; the searchable models are `search_test.post`")
		client.Command("search:flush Nope").AssertFailed().AssertErrorOutputContains("no searchable model is called `Nope`; the searchable models are `search_test.post`")
	}
}

func TestPercentAndUnderscoreInTheTermsMatchOnlyThemselves(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		client := newClient(t, cfg)
		ctx := client.Context()
		for _, p := range []post{
			{Title: "snake_case names", Slug: "snake_case"},
			{Title: "snakeXcase names", Slug: "snakeXcase"},
			{Title: "100% juice", Slug: "100%-juice"},
			{Title: "1000 juices", Slug: "1000-juices"},
			{Title: `C:\temp files`, Slug: `c:\temp`},
			{Title: "C:temp files", Slug: "c:temp"},
		} {
			if err := model.Create(ctx, &p); err != nil {
				t.Fatal(err)
			}
		}

		for _, test := range []struct {
			terms string
			want  []string
		}{
			{"snake_case", []string{"snake_case names"}},
			{"100%", []string{"100% juice"}},
			{`c:\temp`, []string{`C:\temp files`}},
		} {
			found, err := search.Query[post](test.terms).Get(ctx)
			if got := mustSortedTitles(t, found, err); !slices.Equal(got, test.want) {
				t.Errorf("searching %q found %q, want %q", test.terms, got, test.want)
			}
		}
	})
}

func TestTiesStayInKeyOrderAfterExplicitOrders(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		ctx := newClient(t, cfg).Context()
		at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
		var keys []any
		for _, title := range []string{"Tied one", "Tied two", "Tied three"} {
			p := post{Title: title, Slug: "tied", CreatedAt: at}
			if err := model.Create(ctx, &p); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, p.ID)
		}

		got, err := search.Query[post]("tied").Oldest("created_at").Keys(ctx)
		if want := []any{keys[2], keys[1], keys[0]}; err != nil || !slices.Equal(got, want) {
			t.Errorf("the tied posts' keys are %v (%v), want the newest key first, %v", got, err, want)
		}
	})
}

func TestQueuedSyncsOfAppsWithOtherPrefixesDontReplaceEachOther(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		// Both applications share the same jobs and cache tables.
		cfg.Search.Queue = true
		useDatabaseQueue(cfg)
		cfg.Cache.Store = "database"
		cfg.Cache.Table, cfg.Cache.LockTable = "searchtest_cache", "searchtest_cache_locks"
		other := *cfg
		cfg.Search.Prefix, other.Search.Prefix = "blog_", "docs_"

		var clients []*laraveltest.Client
		for _, c := range []*config.Config{cfg, &other} {
			client := newClient(t, c)
			newMemory(t, client)
			clients = append(clients, client)
		}
		p := post{Title: "Shared", Slug: "shared"}
		if err := model.Create(clients[0].Context(), &p); err != nil {
			t.Fatal(err)
		}
		if err := model.Update(clients[1].Context(), &p, db.Values{"title": "Shared by both"}); err != nil {
			t.Fatal(err)
		}
		clients[0].AssertDatabaseCount("searchtest_jobs", 2)

		if _, err := db.Table("searchtest_jobs").On(conn).Update(t.Context(), db.Values{"available_at": time.Now()}); err != nil {
			t.Fatal(err)
		}
		clients[0].Command("queue:work --stop-when-empty").AssertSuccessful().AssertErrorOutputMissing("debounced")
	})
}

func TestPaginatorsKeepTheRequestsQueryString(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		ctx := newClient(t, cfg).Context()
		seed(t, ctx)
		link, _ := url.Parse("/posts?q=carbonara&sort=new")
		page := pagination.Page{Number: 1, Size: 2, URL: link}

		posts, err := search.Query[post]("carbonara").Paginate(ctx, page)
		if err != nil {
			t.Fatal(err)
		}
		if posts.Total() != 3 || len(posts.Items()) != 2 || posts.NextPageURL() != "/posts?q=carbonara&sort=new&page=2" {
			t.Errorf("the page has %d of %d posts and links %q, want 2 of 3 and /posts?q=carbonara&sort=new&page=2", len(posts.Items()), posts.Total(), posts.NextPageURL())
		}
		simple, err := search.Query[post]("carbonara").SimplePaginate(ctx, page)
		if err != nil {
			t.Fatal(err)
		}
		if len(simple.Items()) != 2 || simple.NextPageURL() != "/posts?q=carbonara&sort=new&page=2" {
			t.Errorf("the simple page has %d posts and links %q", len(simple.Items()), simple.NextPageURL())
		}
	})
}

func TestTheDatabaseEngineSearchesOnlyTheRowsSearchIndexedKeeps(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		ctx := newClient(t, cfg).Context()
		seed(t, ctx)

		found, err := search.Query[published]("carbonara").Get(ctx)
		if got, want := mustSortedTitles(t, found, err), []string{"Carbonara at home"}; !slices.Equal(got, want) {
			t.Errorf("found %q, want only the published title match %q", got, want)
		}
	})
}

func TestNewNamesTheFieldsOfBadTags(t *testing.T) {
	type untagged struct {
		ID    int64
		Title string
	}
	type misspelled struct {
		ID    int64
		Title string `search:"text"`
		Done  bool   `search:"filtr"`
	}
	type textNumber struct {
		ID    int64
		Votes int64 `search:"text"`
	}
	type textKey struct {
		ID    int64  `search:"text"`
		Title string `search:"text"`
	}
	for _, test := range []struct {
		model any
		want  string
	}{
		{untagged{}, `search: search_test.untagged has no field that a search matches: tag the fields to search with search:"text", search:"prefix", or search:"fulltext", such as a Title string field`},
		{misspelled{}, `search: search_test.misspelled.Done has the search tag option "filtr", which isn't one of text, prefix, fulltext, weight=N with N at least 1, filterable, and sortable`},
		{textNumber{}, "search: search_test.textNumber.Votes is tagged to match text, but it's a int64: tag a string field"},
		{textKey{}, "search: search_test.textKey.ID is the model's key, which a search doesn't match as text: remove its text, prefix, or fulltext tag, and look a row up by its key in your handler when a query is an ID"},
		{documented{}, "search: search_test.ticketDocument.ID is the model's key, which a search doesn't match as text"},
		{undimensioned{}, "search: search_test.undimensioned's SearchEmbeddingDimensions returns 0, but an embedding has at least 1 dimension"},
	} {
		_, err := laravel.New(laravel.Options{Config: laraveltest.Config(), Searchable: []any{test.model}})
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("New returned %v, want an error containing %q", err, test.want)
		}
	}
}

func TestNewRejectsAModelListedTwice(t *testing.T) {
	_, err := laravel.New(laravel.Options{Config: laraveltest.Config(), Searchable: []any{post{}, post{}}})
	if want := "search: laravel.Options.Searchable lists search_test.post twice: list it once"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("New returned %v, want an error containing %q", err, want)
	}
}

// undimensioned embeds into embeddings of no dimensions.
type undimensioned struct {
	ID    int64
	Title string `search:"text"`
}

func (undimensioned) SearchEmbeddingDimensions() int { return 0 }

func TestModelWritesSyncTheIndex(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		client := newClient(t, cfg)
		index := newMemory(t, client)
		ctx := client.Context()
		_, _, posts := seed(t, ctx)

		index.AssertIndexed(posts[0])
		draft := posts[3]
		if got := index.Documents[post]()[0]; got["title"] != "Draft about carbonara" || got["views"] != nil || got["created_at"] != draft.CreatedAt.Unix() {
			t.Errorf("the newest document is %v, want only the key and tagged fields, with times in Unix seconds", got)
		}

		// The published index holds only the published posts. Writes
		// through published sync it, as writes through post sync post's.
		asPublished := published{ID: draft.ID, Title: draft.Title, Published: false}
		if err := model.Update(ctx, &asPublished, db.Values{"published": true}); err != nil {
			t.Fatal(err)
		}
		index.AssertIndexed(asPublished)
		index.AssertNotIndexed(published{ID: posts[0].ID})
		if err := model.Update(ctx, &asPublished, db.Values{"published": false}); err != nil {
			t.Fatal(err)
		}
		index.AssertNotIndexed(asPublished)

		if err := model.Delete(ctx, &posts[0]); err != nil {
			t.Fatal(err)
		}
		index.AssertNotIndexed(posts[0])
	})
}

func TestUpdatesSyncOnlyWhenTheyChangeWhatTheIndexHolds(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		client := newClient(t, cfg)
		index := newMemory(t, client)
		ctx := client.Context()
		_, _, posts := seed(t, ctx)
		hello := posts[0]
		asCounted := counted{ID: hello.ID, Title: hello.Title, Published: true}
		for _, q := range []any{model.Query[published](), model.Query[counted]()} {
			if err := search.Sync(ctx, q); err != nil {
				t.Fatal(err)
			}
		}

		// Change the rows behind the index's back, so a sync shows in it.
		if _, err := db.Table("searchtest_posts").Where("id", "=", hello.ID).Update(ctx, db.Values{"title": "Changed in place"}); err != nil {
			t.Fatal(err)
		}
		title := func(id int64, documents []map[string]any) any {
			for _, d := range documents {
				if d["id"] == id {
					return d["title"]
				}
			}
			return nil
		}

		// views isn't tagged, so post skips the sync. published has
		// SearchIndexed, whose columns Laravel can't read, so it syncs.
		if err := model.Increment(ctx, &hello, "views", 1); err != nil {
			t.Fatal(err)
		}
		if got := title(hello.ID, index.Documents[post]()); got != "Hello World" {
			t.Errorf("after a views update, the post's document has the title %v, want Hello World", got)
		}
		asPublished := published{ID: hello.ID, Published: true}
		if err := model.Increment(ctx, &asPublished, "views", 1); err != nil {
			t.Fatal(err)
		}
		if got := title(hello.ID, index.Documents[published]()); got != "Changed in place" {
			t.Errorf("after a views update, the published document has the title %v, want the row's Changed in place", got)
		}
		// counted's SearchNeedsReindex skips updates that keep the title.
		if err := model.Increment(ctx, &asCounted, "views", 1); err != nil {
			t.Fatal(err)
		}
		if got := title(hello.ID, index.Documents[counted]()); got != "Hello World" {
			t.Errorf("after a views update, the counted document has the title %v, want Hello World", got)
		}
		if err := model.Update(ctx, &asCounted, db.Values{"title": "Retitled"}); err != nil {
			t.Fatal(err)
		}
		if got := title(hello.ID, index.Documents[counted]()); got != "Retitled" {
			t.Errorf("after a title update, the counted document has the title %v, want Retitled", got)
		}
	})
}

func TestMutedWritesDontSyncUntilSyncRuns(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		client := newClient(t, cfg)
		index := newMemory(t, client)
		ctx := client.Context()

		_, _, posts := seed(t, search.Muted(ctx))
		extra := post{UserID: posts[0].UserID, Title: "Muted events", Slug: "muted"}
		if err := model.Create(event.Muted(ctx), &extra); err != nil {
			t.Fatal(err)
		}
		index.AssertNothingIndexed[post]()

		if err := search.Sync(ctx, posts[1]); err != nil {
			t.Fatal(err)
		}
		index.AssertIndexed(posts[1])
		index.AssertNotIndexed(posts[0])

		if err := search.Sync(ctx, model.Query[post]().WhereEq("user_id", posts[0].UserID)); err != nil {
			t.Fatal(err)
		}
		index.AssertIndexed(posts[0])
		index.AssertIndexed(extra)
		index.AssertNotIndexed(posts[2])

		// A query's delete dispatches no events, so Sync removes the rows.
		if _, err := db.Table("searchtest_posts").Where("id", "=", posts[0].ID).Delete(ctx); err != nil {
			t.Fatal(err)
		}
		if err := search.Sync(ctx, []post{posts[0], posts[1]}); err != nil {
			t.Fatal(err)
		}
		index.AssertNotIndexed(posts[0])
		index.AssertIndexed(posts[1])

		// After a bulk delete, models holding only their keys sync the deleted rows.
		ids, err := model.Query[post]().WhereEq("user_id", posts[0].UserID).Pluck[int64](ctx, "id")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := model.Query[post]().WhereIn("id", ids).Delete(ctx); err != nil {
			t.Fatal(err)
		}
		deleted := make([]post, len(ids))
		for i, id := range ids {
			deleted[i] = post{ID: id}
		}
		if err := search.Sync(ctx, deleted); err != nil {
			t.Fatal(err)
		}
		index.AssertNotIndexed(posts[1])
		index.AssertNotIndexed(extra)
	})
}

func TestAFailedQueuedSyncWaitsBeforeItsRetry(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		cfg.Search.Queue, cfg.Search.Engine = true, "down"
		cfg.Search.DebounceFor = 0
		useDatabaseQueue(cfg)
		client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{post{}}, SearchEngines: map[string]search.Engine{"down": down{}}})
		ctx := client.Context()

		row := post{Title: "Down", Slug: "down"}
		if err := model.Create(ctx, &row); err != nil {
			t.Fatal(err)
		}
		bulk := []post{{ID: row.ID}, {ID: row.ID + 1}}
		if err := search.Sync(ctx, bulk); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Table("searchtest_jobs").Update(ctx, db.Values{"available_at": time.Now().Add(-time.Second)}); err != nil {
			t.Fatal(err)
		}

		before := time.Now().Truncate(time.Second)
		client.Command("queue:work --max-jobs 2").AssertSuccessful().
			AssertErrorOutputContains(fmt.Sprintf("search: syncing search_test.post %d: the search service is down", row.ID)).
			AssertErrorOutputContains(fmt.Sprintf("search: syncing 2 search_test.post rows, with the keys %d, %d: the search service is down", row.ID, row.ID+1))
		var waiting []struct {
			Attempts    int       `json:"attempts"`
			AvailableAt time.Time `json:"available_at"`
		}
		if err := db.Table("searchtest_jobs").Select("attempts", "available_at").GetInto(ctx, &waiting); err != nil {
			t.Fatal(err)
		}
		if len(waiting) != 2 {
			t.Fatalf("the queue holds %d jobs, want the row's sync and the bulk sync waiting to retry", len(waiting))
		}
		for _, job := range waiting {
			if job.Attempts != 1 || job.AvailableAt.Before(before.Add(time.Second)) {
				t.Errorf("a failed sync after 1 attempt is available at %v, want at least a second after %v", job.AvailableAt, before)
			}
		}
	})
}

func TestImportAndFlushCommands(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		client := newClient(t, cfg)

		client.Command("search:import post").AssertSuccessful().AssertErrorOutputContains("The `database` engine keeps no indexes, so there's nothing to do.")
		client.Command("search:flush post").AssertSuccessful().AssertErrorOutputContains("The `database` engine keeps no indexes, so there's nothing to do.")
		client.Command("search:import Comment").AssertFailed().AssertErrorOutputContains("no searchable model is called `Comment`; the searchable models are `search_test.post`, `search_test.published`, `search_test.counted`")

		index := newMemory(t, client)
		ctx := client.Context()
		_, _, posts := seed(t, search.Muted(ctx))

		client.Command("search:import published").AssertSuccessful().AssertErrorOutputContains("3 `search_test.published` rows imported into index `published_posts`.")
		index.AssertIndexed(published{ID: posts[0].ID})
		index.AssertNotIndexed(published{ID: posts[3].ID})

		client.Command("search:flush published").AssertSuccessful().AssertErrorOutputContains("Index `published_posts` flushed.")
		index.AssertNothingIndexed[published]()
	})
}

func TestQueuedSyncsCollapseAndReadTheLatestRow(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		cfg.Search.Queue = true
		useDatabaseQueue(cfg)
		client := newClient(t, cfg)
		index := newMemory(t, client)
		ctx := client.Context()

		p := post{Title: "Autosaved", Slug: "autosaved", Published: true}
		if err := model.Create(ctx, &p); err != nil {
			t.Fatal(err)
		}
		for _, title := range []string{"Autosaved again", "Autosaved at last"} {
			if err := model.Update(ctx, &p, db.Values{"title": title}); err != nil {
				t.Fatal(err)
			}
		}
		index.AssertNothingIndexed[post]()
		client.AssertDatabaseCount("searchtest_jobs", 3)

		if _, err := db.Table("searchtest_jobs").Update(ctx, db.Values{"available_at": time.Now()}); err != nil {
			t.Fatal(err)
		}
		client.Command("queue:work --stop-when-empty").AssertSuccessful().AssertErrorOutputContains("laravel.search.sync debounced")

		if got := index.Documents[post](); len(got) != 1 || got[0]["title"] != "Autosaved at last" {
			t.Errorf("the index holds %v, want the post's last title", got)
		}
		client.AssertDatabaseCount("searchtest_failed_jobs", 0)
	})
}

func TestASyncJobWaitsForTheRowsLock(t *testing.T) {
	cfg := sqliteConfig(t, createTables)
	client := newClient(t, cfg)
	newMemory(t, client)
	ctx := client.Context()
	job, lock := search.SyncJobOf(ctx, "post", int64(7))

	row := cache.Lock(lock, time.Minute)
	if held, err := row.Acquire(ctx); err != nil || !held {
		t.Fatalf("the lock wasn't acquired: %v", err)
	}
	queuetest.Attempt(t, ctx, job).AssertReleasedAfter(time.Second)

	if _, err := row.Release(ctx); err != nil {
		t.Fatal(err)
	}
	queuetest.Attempt(t, ctx, job).AssertSucceeded()
}
