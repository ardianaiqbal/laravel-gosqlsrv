package laravel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/crypt"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
)

func createTable(name string) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		return db.From(ctx).Schema().Create(ctx, name, func(table *db.Blueprint) { table.ID() })
	}
}

var commandMigrations = []db.Migration{
	{Name: "2026_11_10_120000_create_users_table", Run: createTable("users")},
	{Name: "2026_11_10_130000_create_posts_table", Run: createTable("posts")},
}

// migratingApp returns an application rooted at dir with the migrations,
// on the database that databaseURL names.
func migratingApp(t *testing.T, dir, databaseURL string, env config.Environment, migrations []db.Migration) *App {
	t.Helper()

	cfg := config.Default()
	cfg.App.Env = env
	cfg.App.Key = crypt.GenerateKey(cfg.App.Cipher)
	cfg.App.BasePath = dir
	cfg.Database.URL = databaseURL
	app, err := New(Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver, postgres.Driver, mysql.Driver, sqlserver.Driver}, Migrations: migrations})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })

	return app
}

// answering runs a command whose prompts read input, and returns what it
// wrote to each stream.
func answering(t *testing.T, app *App, input string, args ...string) (stdout, stderr string, err error) {
	t.Helper()

	var out, errs bytes.Buffer
	output := console.New(nil, &out, &errs)
	if input != "" {
		output.Input = strings.NewReader(input)
	}
	err = app.run(t.Context(), "app", args, output)

	return out.String(), errs.String(), err
}

func TestMigrateRunsThePendingMigrationsAndStatusListsThem(t *testing.T) {
	dir := t.TempDir()
	databaseURL := "sqlite:" + filepath.Join(dir, "database.sqlite")
	app := migratingApp(t, dir, databaseURL, config.Local, commandMigrations[:1])

	_, stderr, err := runCommand(t, app, "migrate")
	if err != nil || stderr != "Migrating `2026_11_10_120000_create_users_table`...\n1 migration ran.\n" {
		t.Errorf("migrate printed %q with error %v", stderr, err)
	}

	app = migratingApp(t, dir, databaseURL, config.Local, commandMigrations)
	if _, stderr, err := runCommand(t, app, "migrate"); err != nil || !strings.HasSuffix(stderr, "1 migration ran.\n") {
		t.Errorf("the second migrate printed %q with error %v", stderr, err)
	}
	if _, stderr, err := runCommand(t, app, "migrate"); err != nil || stderr != "No pending migrations found.\n" {
		t.Errorf("the third migrate printed %q with error %v", stderr, err)
	}

	// An older migration added later is out of order, and one whose file
	// isn't listed gets a warning.
	app = migratingApp(t, dir, databaseURL, config.Local, append(commandMigrations[1:], db.Migration{Name: "2026_11_09_090000_create_teams_table", Run: createTable("teams")}))
	migrations := filepath.Join(dir, "database", "migrations")
	if err := os.MkdirAll(migrations, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(migrations, "2026_11_11_080000_create_tags_table.go"), []byte("package migrations\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := runCommand(t, app, "migrate:status")
	want := "" +
		"Migration                             Batch  Status\n" +
		"2026_11_09_090000_create_teams_table         pending, out of order\n" +
		"2026_11_10_120000_create_users_table  1      ran, not registered\n" +
		"2026_11_10_130000_create_posts_table  2      ran\n"
	if err != nil || stdout != want {
		t.Errorf("migrate:status printed:\n%s\nwith error %v, want:\n%s", stdout, err, want)
	}
	if stderr != "The migration in `database/migrations/2026_11_11_080000_create_tags_table.go` isn't in `All`, so `migrate` doesn't run it.\n" {
		t.Errorf("migrate:status warned %q", stderr)
	}
}

func TestMigrateFreshDropsTheTablesAndMigratesAgain(t *testing.T) {
	dir := t.TempDir()
	app := migratingApp(t, dir, "sqlite:"+filepath.Join(dir, "database.sqlite"), config.Local, commandMigrations)
	if _, _, err := runCommand(t, app, "migrate"); err != nil {
		t.Fatal(err)
	}
	if err := db.Table("users").Insert(app.Context(t.Context()), db.Values{"id": 1}); err != nil {
		t.Fatal(err)
	}

	_, stderr, err := runCommand(t, app, "migrate:fresh")
	want := "Dropping all tables...\nMigrating `2026_11_10_120000_create_users_table`...\nMigrating `2026_11_10_130000_create_posts_table`...\n2 migrations ran.\n"
	if err != nil || stderr != want {
		t.Errorf("migrate:fresh printed %q with error %v", stderr, err)
	}
	if count, err := db.Table("users").Count(app.Context(t.Context())); err != nil || count != 0 {
		t.Errorf("%d users (%v) after migrate:fresh, want 0", count, err)
	}
}

func TestMigrateRunsOnTheConnectionThatDatabaseNames(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.App.Env = config.Local
	cfg.App.Key = crypt.GenerateKey(cfg.App.Cipher)
	cfg.App.BasePath = dir
	cfg.Database.URL = "sqlite:" + filepath.Join(dir, "database.sqlite")
	cfg.Database.Connections = map[string]config.Connection{"reporting": {URL: "sqlite:" + filepath.Join(dir, "reporting.sqlite")}}
	app, err := New(Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Migrations: commandMigrations})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })

	if _, stderr, err := runCommand(t, app, "migrate", "--database", "reporting"); err != nil || !strings.HasSuffix(stderr, "2 migrations ran.\n") {
		t.Errorf("migrate --database reporting printed %q with error %v", stderr, err)
	}
	if has, err := db.From(db.Connection(app.Context(t.Context()), "reporting")).Schema().HasTable(t.Context(), "users"); err != nil || !has {
		t.Errorf("the reporting database has a users table: %t (%v), want true", has, err)
	}
	if has, err := db.From(app.Context(t.Context())).Schema().HasTable(t.Context(), "users"); err != nil || has {
		t.Errorf("the default database has a users table: %t (%v), want false", has, err)
	}

	stdout, _, err := runCommand(t, app, "migrate:status", "--database", "reporting")
	if err != nil || !strings.Contains(stdout, "2026_11_10_130000_create_posts_table  1      ran") {
		t.Errorf("migrate:status --database reporting printed:\n%s\nwith error %v", stdout, err)
	}
	if _, stderr, err := runCommand(t, app, "migrate:fresh", "--database", "reporting"); err != nil || !strings.HasSuffix(stderr, "2 migrations ran.\n") {
		t.Errorf("migrate:fresh --database reporting printed %q with error %v", stderr, err)
	}

	_, _, err = runCommand(t, app, "migrate", "--database", "reports")
	if err == nil || err.Error() != "database connection `reports` isn't defined; the connections are `reporting`" {
		t.Errorf("migrate --database reports failed with %v", err)
	}
}

func TestMigrateAsksBeforeChangingAProductionDatabase(t *testing.T) {
	dir := t.TempDir()
	app := migratingApp(t, dir, "sqlite:"+filepath.Join(dir, "database.sqlite"), config.Production, commandMigrations)

	for _, input := range []string{"", "n\n"} {
		stdout, stderr, err := answering(t, app, input, "migrate")
		if !errors.Is(err, errCancelled) || !strings.HasPrefix(stderr, "The application is in production.\n") || !strings.HasSuffix(stderr, "Command cancelled.\n") || stdout != "" {
			t.Errorf("with input %q, migrate printed %q and %q and returned %v", input, stdout, stderr, err)
		}
	}
	if has, err := db.From(app.Context(t.Context())).Schema().HasTable(t.Context(), "users"); err != nil || has {
		t.Fatalf("HasTable(users) = %t (%v) after cancelling", has, err)
	}

	if _, stderr, err := answering(t, app, "yes\n", "migrate"); err != nil || !strings.HasSuffix(stderr, "2 migrations ran.\n") {
		t.Errorf("migrate after yes printed %q with error %v", stderr, err)
	}
	if _, stderr, err := runCommand(t, app, "migrate:fresh", "--force"); err != nil || strings.Contains(stderr, "production") {
		t.Errorf("migrate:fresh --force printed %q with error %v", stderr, err)
	}
}

func TestMigrateCreatesAMissingDatabase(t *testing.T) {
	serverURL := os.Getenv("LARAVEL_TEST_POSTGRES_URL")
	if serverURL == "" {
		t.Skip("no database URL is set")
	}
	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	name := "laravel_missing_" + strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")
	u.Path = "/" + name
	t.Cleanup(func() {
		server, err := db.Open(db.Config{URL: serverURL}, postgres.Driver)
		if err == nil {
			_, _ = server.Exec(context.Background(), "drop database if exists "+server.Dialect().Quote(name)+" with (force)")
			_ = server.Close()
		}
	})
	app := migratingApp(t, t.TempDir(), u.String(), config.Local, commandMigrations)

	if _, _, err := runCommand(t, app, "migrate:status"); err == nil || err.Error() != "database `"+name+"` doesn't exist on connection `default`; run `migrate` to create it" {
		t.Errorf("migrate:status failed with %v", err)
	}
	_, _, err = runCommand(t, app, "migrate")
	if err == nil || err.Error() != "database `"+name+"` doesn't exist on connection `default`; use `--force` to create it" {
		t.Errorf("migrate without a terminal failed with %v", err)
	}
	if _, stderr, err := answering(t, app, "n\n", "migrate"); !errors.Is(err, errCancelled) || !strings.HasPrefix(stderr, "Database `"+name+"` doesn't exist on connection `default`.\n") {
		t.Errorf("declining printed %q and returned %v", stderr, err)
	}

	_, stderr, err := answering(t, app, "\n", "migrate")
	if err != nil || !strings.Contains(stderr, "Database `"+name+"` created.\n") || !strings.HasSuffix(stderr, "2 migrations ran.\n") {
		t.Errorf("accepting the default printed %q with error %v", stderr, err)
	}
}

func TestMakeMigrationWritesTheFileAndListsIt(t *testing.T) {
	dir := t.TempDir()
	app := migratingApp(t, dir, "", config.Local, nil)

	_, stderr, err := runCommand(t, app, "make:migration", "create_flights_table")
	if err != nil || !regexp.MustCompile("^Migration created at `database/migrations/\\d{4}_\\d{2}_\\d{2}_\\d{6}_create_flights_table.go`.\n$").MatchString(stderr) {
		t.Fatalf("make:migration printed %q with error %v", stderr, err)
	}
	if _, _, err := runCommand(t, app, "make:migration", "AddStatusToFlightsTable"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCommand(t, app, "make:migration", "backfill_statuses"); err != nil {
		t.Fatal(err)
	}

	migrations := filepath.Join(dir, "database", "migrations")
	files, _ := filepath.Glob(filepath.Join(migrations, "*.go"))
	if len(files) != 4 {
		t.Fatalf("make:migration wrote %v", files)
	}
	for _, file := range files {
		if _, err := parser.ParseFile(token.NewFileSet(), file, nil, 0); err != nil {
			t.Errorf("%s doesn't parse: %v", file, err)
		}
	}

	contents := func(glob string) string {
		t.Helper()
		matches, _ := filepath.Glob(filepath.Join(migrations, glob))
		if len(matches) != 1 {
			t.Fatalf("%s matches %v", glob, matches)
		}
		source, err := os.ReadFile(matches[0])
		if err != nil {
			t.Fatal(err)
		}

		return string(source)
	}
	for glob, want := range map[string]string{
		"*_create_flights_table.go":        "func createFlightsTable(ctx context.Context) error {\n\treturn schema.Create(ctx, \"flights\", func(table *schema.Blueprint) {\n\t\ttable.ID()\n\t\ttable.Timestamps()\n\t})\n}\n",
		"*_add_status_to_flights_table.go": "func addStatusToFlightsTable(ctx context.Context) error {\n\treturn schema.Alter(ctx, \"flights\", func(table *schema.Blueprint) {\n\t})\n}\n",
		"*_backfill_statuses.go":           "func backfillStatuses(ctx context.Context) error {\n\treturn nil\n}\n",
	} {
		if source := contents(glob); !strings.HasPrefix(source, "package migrations\n") || !strings.HasSuffix(source, want) {
			t.Errorf("%s is:\n%s\nwant it to end with:\n%s", glob, source, want)
		}
	}

	list := contents("migrations.go")
	entries := regexp.MustCompile(`\{Name: "\d{4}_\d{2}_\d{2}_\d{6}_(\w+)", Run: (\w+)\},`).FindAllStringSubmatch(list, -1)
	var got []string
	for _, entry := range entries {
		got = append(got, entry[1]+"="+entry[2])
	}
	if want := "create_flights_table=createFlightsTable add_status_to_flights_table=addStatusToFlightsTable backfill_statuses=backfillStatuses"; strings.Join(got, " ") != want {
		t.Errorf("migrations.go lists %v, want %s:\n%s", got, want, list)
	}
	if !regexp.MustCompile(`\{\n(\t\{Name: [^\n]*\},\n){3}\}\n$`).MatchString(list) {
		t.Errorf("migrations.go lists its migrations with lines between them:\n%s", list)
	}

	// A name that's taken, that can't be a Go function, or that would make
	// the file a test file, fails.
	for _, name := range []string{"create_flights_table", "2fa_codes", "type", "create_ab_test"} {
		if _, _, err := runCommand(t, app, "make:migration", name); err == nil {
			t.Errorf("make:migration %s succeeded", name)
		}
	}
	if _, _, err := runCommand(t, app, "make:migration"); err == nil || !strings.HasPrefix(err.Error(), "missing required argument `<NAME>`") {
		t.Errorf("make:migration without a name failed with %v", err)
	}
}

func TestCtrlCStopsAPromptThatNobodyAnswers(t *testing.T) {
	dir := t.TempDir()
	app := migratingApp(t, dir, "sqlite:"+filepath.Join(dir, "database.sqlite"), config.Production, commandMigrations)

	unanswered, _ := io.Pipe()
	read, write := io.Pipe()
	output := console.New(unanswered, io.Discard, write)

	done := make(chan error, 1)
	go func() {
		done <- app.run(t.Context(), "app", []string{"migrate"}, output)
		write.Close()
	}()

	var printed []byte
	for !bytes.Contains(printed, []byte("Are you sure")) {
		chunk := make([]byte, 256)
		n, err := read.Read(chunk)
		if err != nil {
			t.Fatalf("migrate stopped before it asked: %v", <-done)
		}
		printed = append(printed, chunk[:n]...)
	}
	go io.Copy(io.Discard, read)
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		if !errors.Is(err, errInterrupted) {
			t.Errorf("migrate returned %v, want errInterrupted", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the prompt kept waiting after SIGINT")
	}
	if has, err := db.From(app.Context(t.Context())).Schema().HasTable(t.Context(), "users"); err != nil || has {
		t.Errorf("HasTable(users) = %t (%v) after Ctrl+C", has, err)
	}
}

// eachNewDatabase runs test on a new SQLite file, and on a new PostgreSQL and
// MySQL database when LARAVEL_TEST_POSTGRES_URL and LARAVEL_TEST_MYSQL_URL
// are set.
func eachNewDatabase(t *testing.T, test func(t *testing.T, databaseURL string)) {
	for _, server := range []struct{ connection, url string }{
		{"sqlite", "sqlite:database.sqlite"},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	} {
		t.Run(server.connection, func(t *testing.T) {
			if server.url == "" {
				t.Skip("no database URL is set")
			}
			if server.connection == "sqlite" {
				test(t, server.url)
				return
			}

			u, err := url.Parse(server.url)
			if err != nil {
				t.Fatal(err)
			}
			name := "laravel_dump_" + strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")
			if q := u.Query(); q.Has("database") {
				q.Set("database", name)
				u.RawQuery = q.Encode()
			} else {
				u.Path = "/" + name
			}
			if err := db.CreateDatabase(t.Context(), db.Config{URL: u.String()}, mysql.Driver, postgres.Driver, sqlserver.Driver); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				conn, err := db.Open(db.Config{URL: server.url}, mysql.Driver, postgres.Driver, sqlserver.Driver)
				if err == nil {
					drop := "drop database if exists " + conn.Dialect().Quote(name)
					if conn.Dialect() == db.SQLServer {
						drop = fmt.Sprintf("if db_id(N'%s') is not null begin alter database %s set single_user with rollback immediate; drop database %s; end", name, conn.Dialect().Quote(name), conn.Dialect().Quote(name))
					}
					_, _ = conn.Exec(context.Background(), drop)
					_ = conn.Close()
				}
			})
			test(t, u.String())
		})
	}
}

func TestSchemaDumpPrunesTheMigrationsAndMigrateLoadsTheDump(t *testing.T) {
	eachNewDatabase(t, func(t *testing.T, databaseURL string) {
		dir := t.TempDir()
		migrations := filepath.Join(dir, "database", "migrations")
		if err := os.MkdirAll(migrations, 0o755); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{
			"migrations.go": "package migrations\n\nimport \"go.laravel.com/db\"\n\n// All are the migrations.\nvar All = []db.Migration{\n\t{Name: \"2026_11_10_120000_create_users_table\", Run: createUsersTable},\n}\n",
			"2026_11_10_120000_create_users_table.go": "package migrations\n",
			"2026_11_10_110000_create_teams_table.go": "package migrations\n",
			"helpers.go":         "package migrations\n",
			"migrations_test.go": "package migrations\n",
			"testdata/keep.sql":  "",
		}
		for name, contents := range files {
			_ = os.MkdirAll(filepath.Dir(filepath.Join(migrations, name)), 0o755)
			if err := os.WriteFile(filepath.Join(migrations, name), []byte(contents), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		app := migratingApp(t, dir, databaseURL, config.Local, commandMigrations[:1])
		if _, _, err := runCommand(t, app, "migrate"); err != nil {
			t.Fatal(err)
		}

		// helpers.go goes too, but isn't a migration, so it isn't counted.
		_, stderr, err := runCommand(t, app, "schema:dump", "--prune")
		if err != nil || stderr != "Database schema dumped to `database/schema/default-schema.sql`.\n2 migrations pruned.\n" {
			t.Fatalf("schema:dump --prune printed %q with error %v", stderr, err)
		}
		left, _ := filepath.Glob(filepath.Join(migrations, "*"))
		if want := []string{"migrations.go", "migrations_test.go", "testdata"}; len(left) != len(want) || filepath.Base(left[0]) != want[0] || filepath.Base(left[1]) != want[1] || filepath.Base(left[2]) != want[2] {
			t.Errorf("--prune left %v, want %v", left, want)
		}
		if list, _ := os.ReadFile(filepath.Join(migrations, "migrations.go")); string(list) != "package migrations\n\nimport \"go.laravel.com/db\"\n\n// All are the migrations.\nvar All = []db.Migration{}\n" {
			t.Errorf("--prune left migrations.go as:\n%s", list)
		}
		// Without DB_CONNECTION, the default connection is named default.
		path := filepath.Join(dir, "database", "schema", "default-schema.sql")
		if dump, err := os.ReadFile(path); err != nil || !bytes.Contains(bytes.ToLower(dump), []byte("2026_11_10_120000_create_users_table")) {
			t.Fatalf("the dump at %s (%v) doesn't record the migration:\n%s", path, err, dump)
		}

		if _, stderr, err := runCommand(t, app, "schema:dump", "--path", "dumps/schema.sql"); err != nil || stderr != "Database schema dumped to `dumps/schema.sql`.\n" {
			t.Errorf("schema:dump --path printed %q with error %v", stderr, err)
		}

		// The users migration is squashed into the dump, which migrate:fresh
		// loads before the posts migration that's still pending.
		app = migratingApp(t, dir, databaseURL, config.Local, commandMigrations[1:])
		stdout, stderr, err := runCommand(t, app, "migrate:status")
		if want := "Migration                             Batch  Status\n2026_11_10_130000_create_posts_table         pending\n"; err != nil || stdout != want || stderr != "\n1 migration is squashed into the schema dump.\n" {
			t.Errorf("migrate:status printed:\n%s%s\nwith error %v, want:\n%s", stdout, stderr, err, want)
		}

		_, stderr, err = runCommand(t, app, "migrate:fresh")
		want := "Dropping all tables...\nLoading schema dump `database/schema/default-schema.sql`...\nMigrating `2026_11_10_130000_create_posts_table`...\n1 migration ran.\n"
		if err != nil || stderr != want {
			t.Fatalf("migrate:fresh printed %q with error %v, want %q", stderr, err, want)
		}
		type ranMigration struct {
			Migration string
			Batch     int
		}
		ran, err := db.Table("migrations").OrderBy("id").Get[ranMigration](app.Context(t.Context()))
		if err != nil || len(ran) != 2 || ran[0].Batch != 1 || ran[1].Migration != "2026_11_10_130000_create_posts_table" || ran[1].Batch != 2 {
			t.Errorf("the migrations table holds %+v (%v)", ran, err)
		}
		appCtx := app.Context(t.Context())
		if db.From(appCtx).Dialect() == db.SQLServer {
			if err := db.Transaction(appCtx, func(ctx context.Context) error {
				if _, err := db.From(ctx).Exec(ctx, "set identity_insert [users] on"); err != nil {
					return err
				}
				if err := db.Table("users").Insert(ctx, db.Values{"id": 1}); err != nil {
					return err
				}
				_, err := db.From(ctx).Exec(ctx, "set identity_insert [users] off")
				return err
			}); err != nil {
				t.Errorf("the dump's users table: %v", err)
			}
		} else if err := db.Table("users").Insert(appCtx, db.Values{"id": 1}); err != nil {
			t.Errorf("the dump's users table: %v", err)
		}

		stdout, stderr, err = runCommand(t, app, "migrate:status")
		if want := "Migration                             Batch  Status\n2026_11_10_130000_create_posts_table  2      ran\n"; err != nil || stdout != want || stderr != "\n1 migration is squashed into the schema dump.\n" {
			t.Errorf("migrate:status after loading printed:\n%s%s\nwith error %v, want:\n%s", stdout, stderr, err, want)
		}
		if stdout, stderr, err := runCommand(t, app, "migrate:status", "-q"); err != nil || stdout != "" || stderr != "" {
			t.Errorf("migrate:status -q printed %q and %q with error %v", stdout, stderr, err)
		}

		// With nothing left to list, the squashed line stands alone.
		squashed := migratingApp(t, dir, databaseURL, config.Local, nil)
		if stdout, stderr, err := runCommand(t, squashed, "migrate:status"); err != nil || stdout != "" || stderr != "2 migrations are squashed into the schema dump.\n" {
			t.Errorf("migrate:status without migrations printed %q and %q with error %v", stdout, stderr, err)
		}
		if _, stderr, err := runCommand(t, app, "migrate"); err != nil || stderr != "No pending migrations found.\n" {
			t.Errorf("migrate after loading printed %q with error %v", stderr, err)
		}
	})
}

func TestMigrateLoadsTheEmbeddedOrGivenDump(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.App.Env = config.Local
	cfg.App.Key = crypt.GenerateKey(cfg.App.Cipher)
	cfg.App.BasePath = dir
	cfg.Database.URL = "sqlite::memory:"
	embedded := fstest.MapFS{
		// The .dump file takes the place of the .sql file, and another
		// connection's dump isn't the default connection's.
		"default-schema.dump":  {Data: []byte("create table flights (id integer primary key);\n")},
		"default-schema.sql":   {Data: []byte("create table trains (id integer primary key);\n")},
		"reporting-schema.sql": {Data: []byte("create table buses (id integer primary key);\n")},
		"sqlite-schema.sql":    {Data: []byte("create table ships (id integer primary key);\n")},
	}
	if err := os.WriteFile(filepath.Join(dir, "given.sql"), []byte("create table ferries (id integer primary key);\ncreate table migrations (id integer primary key autoincrement, migration varchar not null, batch integer not null);\ninsert into migrations (migration, batch) values ('2026_11_10_120000_create_users_table', 1);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tables := func(app *App) string {
		t.Helper()
		names, err := db.From(app.Context(t.Context())).Select[string](t.Context(), "select name from sqlite_master where type = 'table' and name not like 'sqlite_%' order by name")
		if err != nil {
			t.Fatal(err)
		}

		return strings.Join(names, " ")
	}
	open := func(schema fs.FS) *App {
		app, err := New(Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Migrations: commandMigrations, Schema: schema})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = app.Close() })

		return app
	}

	app := open(embedded)
	if _, _, err := runCommand(t, app, "migrate"); err != nil {
		t.Fatal(err)
	}
	if got := tables(app); got != "flights migrations posts users" {
		t.Errorf("migrate with an embedded dump made the tables %s", got)
	}

	// --schema-path reads the file, and --schema-only runs no migrations.
	app = open(embedded)
	_, stderr, err := runCommand(t, app, "migrate:fresh", "--schema-path", "given.sql", "--schema-only")
	if err != nil || stderr != "Dropping all tables...\nLoading schema dump `given.sql`...\n" {
		t.Errorf("migrate:fresh --schema-path given.sql --schema-only printed %q with error %v", stderr, err)
	}
	if got := tables(app); got != "ferries migrations" {
		t.Errorf("migrate:fresh --schema-only made the tables %s", got)
	}
}
