package db

import (
	"cmp"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// Migration defines a single schema change that [Migrator.Migrate] runs once
// in ascending name order and records in the migrations table:
//
//	var All = []db.Migration{
//		{Name: "2026_11_10_120000_create_posts_table", Run: createPostsTable},
//	}
//
//	func createPostsTable(ctx context.Context) error {
//		return schema.Create(ctx, "posts", func(table *schema.Blueprint) {
//			table.ID()
//			table.String("title")
//			table.Timestamps()
//		})
//	}
type Migration struct {
	// Name uniquely identifies the migration in the migrations table. Prefixing
	// names with a timestamp ensures they run in creation order.
	Name string
	// Run applies the schema changes. Its ctx is bound to a transaction that
	// also records the migration, so schema calls, queries, and model writes
	// join it and roll back together on failure. On MySQL and MariaDB, DDL
	// statements commit implicitly, so a failing migration can leave earlier
	// DDL statements applied.
	Run func(ctx context.Context) error
	// NoTransaction runs the migration on the connection pool instead of inside
	// a transaction. Use it for statements that cannot run in a transaction,
	// such as building a PostgreSQL index with [Index.Online]. Because each
	// statement commits on its own and the migration is recorded only after Run
	// returns nil, write NoTransaction migrations to be idempotent.
	NoTransaction bool
}

// Migrator executes pending [Migration] entries against a database connection
// pool:
//
//	ran, err := db.Migrator{DB: conn, Migrations: migrations.All}.Migrate(ctx)
type Migrator struct {
	// DB is the target database connection pool. Passing a transaction causes
	// [Migrator.Migrate] and [Migrator.Fresh] to return an error.
	DB *DB
	// Migrations lists the application's migrations in any order.
	Migrations []Migration
	// Starting, when non-nil, is called with each migration's name immediately
	// before it runs.
	Starting func(name string)
	// Schema, when non-nil, is the schema dump that [Migrator.Migrate] and
	// [Migrator.Fresh] load into a database whose migrations table has no
	// rows, such as a new database, before they run the migrations that are
	// still pending. Loading drops the migrations table first, since the dump
	// creates it with the rows of the migrations it squashes.
	Schema *SchemaDump
	// Loading, when non-nil, is called with the path of [Migrator.Schema]
	// immediately before it loads.
	Loading func(path string)
}

// migrationsTable is the table that records which migrations have run.
const migrationsTable = "migrations"

// Migrate runs every pending migration in ascending name order and returns the
// number of migrations applied. All migrations applied in a single call share
// one batch number. If a migration fails, Migrate stops immediately while
// keeping earlier migrations applied.
//
// Migrate acquires a database lock for its duration so concurrent deployments
// do not run the same migration twice: an advisory lock on PostgreSQL, a named
// lock on MySQL and MariaDB (requiring at least two pool connections), and
// SQLite's write lock per migration.
func (m Migrator) Migrate(ctx context.Context) (int, error) {
	return m.migrate(ctx, false)
}

// Fresh drops every table and view in the database using
// [SchemaBuilder.DropAllTables], then runs every migration from scratch and
// returns the number applied. On PostgreSQL, Fresh also drops materialized
// views, foreign tables, types (enums included), domains, functions,
// procedures, aggregates, and sequences that no table owns in the schemas of
// the search path, so migrations and schema dumps can create them again. It
// leaves extensions and their objects.
func (m Migrator) Fresh(ctx context.Context) (int, error) {
	return m.migrate(ctx, true)
}

// migrate runs the pending migrations under the migration lock, after
// dropping everything when fresh is set.
func (m Migrator) migrate(ctx context.Context, fresh bool) (int, error) {
	m.DB = m.DB.Writer()
	unlock, err := m.lock(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()

	if fresh {
		if m.DB.dialect == Postgres {
			if err := m.DB.Schema().dropPostgresAll(ctx); err != nil {
				return 0, err
			}
		} else if err := m.DB.Schema().DropAllTables(ctx); err != nil {
			return 0, err
		}
	}
	if err := m.createTable(ctx); err != nil {
		return 0, err
	}
	ran, err := m.ran(ctx)
	if err != nil {
		return 0, err
	}
	if len(ran) == 0 && m.Schema != nil {
		if m.Loading != nil {
			m.Loading(m.Schema.Path)
		}
		if ran, err = m.loadSchema(ctx); err != nil {
			return 0, fmt.Errorf("loading the schema dump `%s` failed: %w", m.Schema.Path, err)
		}
	}

	batch := 1
	for _, record := range ran {
		batch = max(batch, record.Batch+1)
	}

	count := 0
	for _, migration := range m.sorted() {
		if _, done := ran[migration.Name]; done {
			continue
		}
		if m.Starting != nil {
			m.Starting(migration.Name)
		}

		switch err := m.run(ctx, migration, batch); {
		case errors.Is(err, errRanElsewhere):
		case err != nil:
			return count, fmt.Errorf("migration `%s` failed: %w", migration.Name, err)
		default:
			count++
		}
	}

	return count, nil
}

// loadSchema loads the schema dump in place of the migrations table, and
// returns the migrations it records.
func (m Migrator) loadSchema(ctx context.Context) (map[string]migrationRecord, error) {
	if err := m.DB.Schema().DropIfExists(ctx, migrationsTable); err != nil {
		return nil, err
	}
	if err := m.DB.loadSchema(ctx, *m.Schema); err != nil {
		return nil, err
	}
	// A dump without migration data may have no migrations table.
	if err := m.createTable(ctx); err != nil {
		return nil, err
	}

	return m.ran(ctx)
}

// errRanElsewhere is a migration that another process ran while this one
// waited for SQLite's write lock.
var errRanElsewhere = errors.New("db: the migration ran in another process")

// run runs one migration and records it with the batch number.
func (m Migrator) run(ctx context.Context, migration Migration, batch int) error {
	record := func(conn *DB) error {
		return Table(migrationsTable).On(conn).Insert(ctx, Values{"migration": migration.Name, "batch": batch})
	}

	if migration.NoTransaction {
		if err := migration.Run(m.DB.Context(ctx)); err != nil {
			return err
		}

		return record(m.DB)
	}

	transaction := m.DB.transaction
	if m.DB.dialect == SQLite {
		// SQLite's guide to schema changes turns foreign key checks off, so
		// rebuilding a table doesn't delete the rows that refer to it. The
		// checks run once, before the commit.
		transaction = func(ctx context.Context, fn func(tx *DB) error) error {
			return m.DB.sqliteWithoutForeignKeys(ctx, true, fn)
		}
	}

	return transaction(ctx, func(tx *DB) error {
		// On SQLite, the transaction's write lock is what keeps two
		// processes from running one migration, so the record is read again
		// under it.
		if done, err := Table(migrationsTable).On(tx).Where("migration", "=", migration.Name).Exists(ctx); err != nil || done {
			return cmp.Or(err, errRanElsewhere)
		}
		if err := migration.Run(tx.Context(ctx)); err != nil {
			return err
		}

		return record(tx)
	})
}

// createTable creates the migrations table, with Laravel's columns, when
// it doesn't exist.
func (m Migrator) createTable(ctx context.Context) error {
	return m.DB.transaction(ctx, func(tx *DB) error {
		exists, err := tx.Schema().HasTable(ctx, migrationsTable)
		if err != nil || exists {
			return err
		}

		return tx.Schema().Create(ctx, migrationsTable, func(table *Blueprint) {
			table.Increments("id")
			table.String("migration")
			table.Integer("batch")
		})
	})
}

type migrationRecord struct {
	Migration string
	Batch     int
}

// ran returns the migrations the database has run, by name.
func (m Migrator) ran(ctx context.Context) (map[string]migrationRecord, error) {
	records, err := Table(migrationsTable).On(m.DB).OrderBy("id").Get[migrationRecord](ctx)
	if err != nil {
		return nil, err
	}

	ran := make(map[string]migrationRecord, len(records))
	for _, record := range records {
		ran[record.Migration] = record
	}

	return ran, nil
}

// sorted returns the migrations in name order.
func (m Migrator) sorted() []Migration {
	return slices.SortedFunc(slices.Values(m.Migrations), func(a, b Migration) int { return strings.Compare(a.Name, b.Name) })
}

// check reports a migration list that can't run: one without a name or a
// function, or two with one name.
func (m Migrator) check() error {
	seen := map[string]bool{}
	for _, migration := range m.Migrations {
		switch {
		case migration.Name == "":
			return errors.New("db: a migration has no name")
		case migration.Run == nil:
			return fmt.Errorf("db: the migration `%s` has no Run function", migration.Name)
		case seen[migration.Name]:
			return fmt.Errorf("db: two migrations are named `%s`", migration.Name)
		}
		seen[migration.Name] = true
	}

	return nil
}

// MigrationStatus reports whether a migration has run and whether it is still
// registered in [Migrator.Migrations].
type MigrationStatus struct {
	// Name is the migration's unique name.
	Name string
	// Batch is the batch number in which the migration ran, or 0 if it is
	// pending.
	Batch int
	// Registered reports whether the migration appears in [Migrator.Migrations].
	// It is false for migrations recorded in the database that are no longer
	// registered, such as a renamed or removed migration.
	Registered bool
}

// Status returns the status of every registered or previously recorded
// migration in ascending name order.
func (m Migrator) Status(ctx context.Context) ([]MigrationStatus, error) {
	if err := m.check(); err != nil {
		return nil, err
	}
	m.DB = m.DB.Writer()

	ran := map[string]migrationRecord{}
	exists, err := m.DB.Schema().HasTable(ctx, migrationsTable)
	if err != nil {
		return nil, err
	}
	if exists {
		if ran, err = m.ran(ctx); err != nil {
			return nil, err
		}
	}

	var statuses []MigrationStatus
	for _, migration := range m.Migrations {
		statuses = append(statuses, MigrationStatus{Name: migration.Name, Batch: ran[migration.Name].Batch, Registered: true})
		delete(ran, migration.Name)
	}
	for name, record := range ran {
		statuses = append(statuses, MigrationStatus{Name: name, Batch: record.Batch})
	}
	slices.SortFunc(statuses, func(a, b MigrationStatus) int { return strings.Compare(a.Name, b.Name) })

	return statuses, nil
}

// migrationLock is the PostgreSQL advisory lock that Migrate holds: laravel
// in ASCII.
const migrationLock = 0x6c61726176656c

// lock takes the migration lock in a transaction of its own, and returns the
// function that releases it. SQLite has no lock that outlives a transaction,
// so there each migration's transaction holds the write lock instead.
func (m Migrator) lock(ctx context.Context) (unlock func(), err error) {
	if err := m.check(); err != nil {
		return nil, err
	}
	d := m.DB
	switch {
	case d.err != nil:
		return nil, d.err
	case d.tx != nil:
		return nil, errors.New("db: migrations need a connection pool, but this DB is a transaction")
	}

	var acquire, release string
	switch d.dialect {
	case Postgres:
		// A pooler such as PgBouncer can run a session lock's unlock on
		// another server connection and leave the lock held. A transaction
		// keeps one server connection, and its lock ends with it. The
		// transaction sits idle while the migrations run, so it turns off
		// the idle-in-transaction timeout.
		acquire = fmt.Sprintf("select 1 from set_config('idle_in_transaction_session_timeout', '0', true), pg_advisory_xact_lock(%d)", migrationLock)
	case MySQL, MariaDB:
		// A named lock is server-wide, so its name includes the database.
		name := "left(concat('laravel_migrations:', database()), 64)"
		acquire, release = "select get_lock("+name+", 86400)", "select release_lock("+name+")"
	case SQLServer:
		acquire = "declare @result int; exec @result = sp_getapplock @Resource = N'laravel_migrations', @LockMode = 'Exclusive', @LockOwner = 'Transaction', @LockTimeout = 86400000; select case when @result >= 0 then 1 else 0 end;"
	default:
		return func() {}, nil
	}
	if d.pool.Stats().MaxOpenConnections == 1 {
		return nil, errors.New("db: migrations need two or more connections, one of them to hold the migration lock: set DB_MAX_CONNECTIONS to 2 or more")
	}

	conn, err := d.pool.Conn(ctx)
	if err != nil {
		return nil, d.wrap("connect", err)
	}
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		_ = conn.Close()

		return nil, d.wrap("begin", err)
	}

	// pg_advisory_xact_lock waits as long as it takes, and get_lock returns
	// 0 when its wait times out.
	acquired := int64(1)
	if err := tx.QueryRowContext(ctx, acquire).Scan(&acquired); err != nil || acquired != 1 {
		_ = tx.Rollback()
		_ = conn.Close()

		return nil, cmp.Or(d.wrap(acquire, err), errors.New("db: another migrate held the migration lock for a day"))
	}

	return func() {
		var err error
		if release != "" {
			_, err = tx.ExecContext(context.WithoutCancel(ctx), release)
		}
		_ = tx.Rollback()
		if err != nil {
			// The lock stays with the connection, so the pool mustn't
			// keep it.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}, nil
}

// CreateDatabase creates the database named in cfg.URL on its server, using the
// URL's credentials to connect to an administrative database first. The user in
// cfg.URL must have permission to create databases. Because SQLite creates its
// database file automatically when opened, CreateDatabase supports only
// PostgreSQL, MySQL, and MariaDB URLs and returns an error for other schemes.
func CreateDatabase(ctx context.Context, cfg Config, drivers ...Driver) error {
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return fmt.Errorf("db: the database URL isn't valid: %w", errors.Unwrap(err))
	}

	scheme := strings.ToLower(u.Scheme)
	name := strings.TrimPrefix(u.Path, "/")
	server := *u
	switch scheme {
	case "postgres", "postgresql":
		server.Path = "/postgres"
	case "mysql", "mariadb":
		server.Path = "/"
	case "sqlserver", "mssql":
		q := server.Query()
		if dbName, key, ok := queryValueFold(q, "database"); ok {
			name = dbName
			q.Set(key, "master")
			server.RawQuery = q.Encode()
		} else {
			server.Path = ""
			q.Set("database", "master")
			server.RawQuery = q.Encode()
		}
	default:
		return fmt.Errorf("db: Laravel creates PostgreSQL, MySQL, MariaDB, and SQL Server databases, not %s ones", u.Scheme)
	}
	if name == "" {
		return errors.New("db: the database URL doesn't name a database to create")
	}

	serverConfig := cfg
	serverConfig.URL = server.String()
	serverConfig.MaxConnections = 1
	conn, err := Open(serverConfig, drivers...)
	if err != nil {
		return err
	}
	defer conn.Close()

	_, err = conn.ExecContext(ctx, "create database "+conn.dialect.quotePart(name))
	if err != nil && reachable(ctx, cfg, drivers) {
		// Another process created it first.
		return nil
	}
	if err == nil && conn.dialect == SQLServer {
		_, _ = conn.ExecContext(ctx, "alter database "+conn.dialect.quotePart(name)+" set read_committed_snapshot on")
	}

	return err
}

func queryValueFold(q url.Values, name string) (val, actualKey string, ok bool) {
	for k, vals := range q {
		if strings.EqualFold(k, name) && len(vals) > 0 {
			return vals[0], k, true
		}
	}

	return "", "", false
}

func reachable(ctx context.Context, cfg Config, drivers []Driver) bool {
	conn, err := Open(cfg, drivers...)
	if err != nil {
		return false
	}
	defer conn.Close()

	_, err = conn.ExecContext(ctx, "select 1")

	return err == nil
}
