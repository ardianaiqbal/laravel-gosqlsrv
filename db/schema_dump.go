package db

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A SchemaDump is a database's schema, followed by the rows of its
// migrations table, that [DB.DumpSchema] writes and [Migrator.Schema] loads.
type SchemaDump struct {
	// Path names the dump in messages, such as
	// database/schema/default-schema.sql. A path ending in .dump is a
	// pg_dump archive, which pg_restore loads. Any other path holds SQL.
	Path string
	// Contents is the dump itself.
	Contents []byte
}

// DumpSchema writes the database's schema to the file at path, followed by
// the rows of its migrations table unless withoutMigrationData is true. It
// runs the database's command-line client, which must be installed: pg_dump
// for PostgreSQL, mysqldump for MySQL and MariaDB, and sqlite3 for SQLite.
// The client gets the password through PGPASSWORD or a temporary MySQL
// option file, never its arguments. It reads the schema from the writer,
// never a read replica.
func (d *DB) DumpSchema(ctx context.Context, path string, withoutMigrationData bool) error {
	d = d.Writer()
	switch {
	case d.err != nil:
		return d.err
	case d.tx != nil:
		return errors.New("db: dumping a schema needs a connection pool, but this DB is a transaction")
	}

	migrationData := false
	if !withoutMigrationData {
		var err error
		if migrationData, err = d.Schema().HasTable(ctx, migrationsTable); err != nil {
			return err
		}
	}

	var dump []byte
	var err error
	switch d.dialect {
	case Postgres:
		dump, err = d.dumpPostgres(ctx, migrationData)
	case MySQL, MariaDB:
		dump, err = d.dumpMySQL(ctx, migrationData)
	case SQLServer:
		dump, err = d.dumpSQLServer(ctx, migrationData)
	default:
		dump, err = d.dumpSQLite(ctx, migrationData)
	}
	if err != nil {
		return err
	}

	return os.WriteFile(path, dump, 0o644)
}

// loadSchema runs a schema dump on the database with its command-line
// client, or on an in-memory SQLite database, on the database itself.
func (d *DB) loadSchema(ctx context.Context, dump SchemaDump) error {
	switch d.dialect {
	case Postgres:
		args, env, err := d.postgresArguments()
		if err != nil {
			return err
		}
		// Without ON_ERROR_STOP, psql exits with 0 after a statement fails.
		client, flags := "psql", []string{"-v", "ON_ERROR_STOP=1", "--file=-"}
		if strings.HasSuffix(dump.Path, ".dump") {
			client, flags = "pg_restore", []string{"--no-owner", "--no-acl", "--clean", "--if-exists"}
		}
		_, err = run(ctx, client, slices.Concat(flags, args), env, dump.Contents)
		d.closeIdleConnections()

		return err
	case MySQL, MariaDB:
		options, database, err := d.mysqlOptions()
		if err != nil {
			return err
		}
		defer os.Remove(options)
		_, err = run(ctx, "mysql", []string{"--defaults-extra-file=" + options, "--database=" + database}, nil, dump.Contents)

		return err
	case SQLServer:
		return d.loadSQLServer(ctx, dump)
	}

	path, memory := d.sqlitePath()
	if memory {
		// The in-memory database belongs to the pool's connection, which
		// sqlite3 can't reach.
		_, err := d.pool.ExecContext(ctx, string(dump.Contents))

		return d.wrap("load the schema dump", err)
	}
	_, err := run(ctx, "sqlite3", []string{path}, nil, dump.Contents)

	return err
}

// closeIdleConnections closes the pool's idle connections after a client
// changed the tables. A connection's prepared statements describe the
// tables as they were, so the first query of each on a table with other
// column types would fail with "cached plan must not change result type".
// The connection that holds the migration lock isn't idle, so it keeps it.
func (d *DB) closeIdleConnections() {
	d.pool.SetMaxIdleConns(0)
	d.pool.SetMaxIdleConns(d.pool.Stats().MaxOpenConnections)
}

func (d *DB) dumpPostgres(ctx context.Context, migrationData bool) ([]byte, error) {
	args, env, err := d.postgresArguments()
	if err != nil {
		return nil, err
	}
	base := []string{"--no-owner", "--no-acl"}

	dump, err := run(ctx, "pg_dump", slices.Concat(base, args, []string{"--schema-only"}), env, nil)
	if err != nil || !migrationData {
		return dump, err
	}

	// pg_dump's search path is empty, so the table needs its schema.
	schema, err := d.SelectOne[string](ctx, "select current_schema()")
	if err != nil {
		return nil, err
	}
	data, err := run(ctx, "pg_dump", slices.Concat(base, args, []string{"-t", schema + "." + migrationsTable, "--data-only"}), env, nil)

	return append(dump, data...), err
}

// postgresArguments returns the connection arguments of pg_dump, pg_restore,
// and psql, and their environment, which holds the password.
func (d *DB) postgresArguments() (args, env []string, err error) {
	u, err := url.Parse(d.url)
	if err != nil {
		return nil, nil, fmt.Errorf("db: the database URL isn't valid: %w", errors.Unwrap(err))
	}
	query := u.Query()
	user, password := query.Get("user"), query.Get("password")
	if u.User != nil {
		user = u.User.Username()
		if p, ok := u.User.Password(); ok {
			password = p
		}
	}

	for flag, value := range map[string]string{
		"--host":     cmp.Or(u.Hostname(), query.Get("host")),
		"--port":     cmp.Or(u.Port(), query.Get("port")),
		"--username": user,
		"--dbname":   cmp.Or(strings.TrimPrefix(u.Path, "/"), query.Get("dbname")),
	} {
		if value != "" {
			args = append(args, flag+"="+value)
		}
	}
	slices.Sort(args)
	if password != "" {
		env = append(env, "PGPASSWORD="+password)
	}
	if mode := query.Get("sslmode"); mode != "" {
		env = append(env, "PGSSLMODE="+mode)
	}

	return args, env, nil
}

// mysqlColumnStatistics and mysqlGTIDs are the mysqldump options that a
// client which doesn't know them rejects, such as MariaDB's.
const (
	mysqlColumnStatistics = "--column-statistics=0"
	mysqlGTIDs            = "--set-gtid-purged=OFF"
)

func (d *DB) dumpMySQL(ctx context.Context, migrationData bool) ([]byte, error) {
	options, database, err := d.mysqlOptions()
	if err != nil {
		return nil, err
	}
	defer os.Remove(options)

	base := []string{"--defaults-extra-file=" + options, "--no-tablespaces", "--skip-add-locks", "--skip-comments", "--skip-set-charset", "--tz-utc", mysqlColumnStatistics}
	if d.dialect != MariaDB {
		base = append(base, mysqlGTIDs)
	}
	base = append(base, database)

	// mysqldump retries without each option that the client rejects.
	mysqldump := func(args ...string) ([]byte, error) {
		for {
			out, err := run(ctx, "mysqldump", slices.Concat(base, args), nil, nil)
			message := fmt.Sprint(err)
			switch {
			case err != nil && slices.Contains(base, mysqlColumnStatistics) && (strings.Contains(message, "column-statistics") || strings.Contains(message, "column_statistics")):
				base = slices.DeleteFunc(base, func(arg string) bool { return arg == mysqlColumnStatistics })
			case err != nil && slices.Contains(base, mysqlGTIDs) && strings.Contains(message, "set-gtid-purged"):
				base = slices.DeleteFunc(base, func(arg string) bool { return arg == mysqlGTIDs })
			default:
				return out, err
			}
		}
	}

	dump, err := mysqldump("--routines", "--no-data")
	if err != nil {
		return nil, err
	}
	dump = regexp.MustCompile(`(?i)\s+AUTO_INCREMENT=[0-9]+`).ReplaceAll(dump, nil)
	if !migrationData {
		return dump, nil
	}
	data, err := mysqldump(migrationsTable, "--no-create-info", "--skip-extended-insert", "--skip-routines", "--compact", "--complete-insert")

	return append(dump, data...), err
}

// mysqlOptions writes the connection's credentials to a temporary option
// file that only its owner can read, for mysqldump and mysql to read with
// --defaults-extra-file, and returns its path and the database's name. The
// caller removes the file.
func (d *DB) mysqlOptions() (path, database string, err error) {
	u, err := url.Parse(d.url)
	if err != nil {
		return "", "", fmt.Errorf("db: the database URL isn't valid: %w", errors.Unwrap(err))
	}
	user, password := "", ""
	if u.User != nil {
		user = u.User.Username()
		password, _ = u.User.Password()
	}

	// Go's MySQL driver connects over TCP, so the client does too, even
	// to localhost.
	options := fmt.Sprintf("[client]\nprotocol=tcp\nhost=%s\nport=%s\nuser=%s\npassword=%s\n",
		optionValue(cmp.Or(u.Hostname(), "127.0.0.1")), optionValue(cmp.Or(u.Port(), "3306")), optionValue(user), optionValue(password))

	file, err := os.CreateTemp("", "laravel-mysql-*.cnf")
	if err != nil {
		return "", "", err
	}
	_, err = file.WriteString(options)
	if err := errors.Join(err, file.Close()); err != nil {
		_ = os.Remove(file.Name())
		return "", "", err
	}

	return file.Name(), strings.TrimPrefix(u.Path, "/"), nil
}

// optionValue quotes a value for a MySQL option file.
func optionValue(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

func (d *DB) dumpSQLite(ctx context.Context, migrationData bool) ([]byte, error) {
	path, memory := d.sqlitePath()
	if memory {
		return nil, errors.New("db: sqlite3 can't open an in-memory database, so it can't dump one")
	}

	schema, err := run(ctx, "sqlite3", []string{path, ".schema --indent"}, nil, nil)
	if err != nil {
		return nil, err
	}
	schema = regexp.MustCompile(`(?is)CREATE TABLE sqlite_.+?\);[\r\n]+`).ReplaceAll(schema, nil)

	// The virtual tables create their shadow tables themselves.
	shadows, err := d.Select[string](ctx, "select name from pragma_table_list where schema = 'main' and type = 'shadow'")
	if err != nil {
		return nil, err
	}
	for _, name := range shadows {
		schema = regexp.MustCompile(`(?m)^CREATE TABLE IF NOT EXISTS (['"])`+regexp.QuoteMeta(name)+`['"][^;]*;\r?\n`).ReplaceAll(schema, nil)
	}
	dump := append(schema, '\n')
	if !migrationData {
		return dump, nil
	}

	data, err := run(ctx, "sqlite3", []string{path, ".dump '" + migrationsTable + "'"}, nil, nil)
	if err != nil {
		return nil, err
	}
	insert := regexp.MustCompile(`(?i)^\s*(--|INSERT\s)`)
	for line := range strings.Lines(string(data)) {
		if insert.MatchString(line) {
			dump = append(dump, strings.TrimRight(line, "\r\n")+"\n"...)
		}
	}

	return dump, nil
}

// sqlitePath returns the path of the SQLite database file, resolved as the
// driver resolves it, or reports that the database is in memory.
func (d *DB) sqlitePath() (path string, memory bool) {
	rest := strings.TrimPrefix(strings.TrimPrefix(d.url, "sqlite:"), "//")
	path, _, _ = strings.Cut(rest, "?")
	if path == ":memory:" {
		return "", true
	}
	if !filepath.IsAbs(path) && d.basePath != "" {
		path = filepath.Join(d.basePath, path)
	}

	return path, false
}

// clients names the package that installs each command-line client.
var clients = map[string]string{
	"pg_dump":    "PostgreSQL's client, such as the `postgresql-client` package",
	"pg_restore": "PostgreSQL's client, such as the `postgresql-client` package",
	"psql":       "PostgreSQL's client, such as the `postgresql-client` package",
	"mysqldump":  "the MySQL or MariaDB client, such as the `mysql-client` package",
	"mysql":      "the MySQL or MariaDB client, such as the `mysql-client` package",
	"sqlite3":    "the `sqlite3` package",
}

// run runs a database's command-line client with stdin as its input, and
// returns its output.
func run(ctx context.Context, client string, args, env []string, stdin []byte) ([]byte, error) {
	path, err := exec.LookPath(client)
	if err != nil {
		return nil, fmt.Errorf("db: schema dumps need `%s`, which isn't installed; install %s", client, clients[client])
	}

	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("db: `%s` failed: %s", client, cmp.Or(strings.TrimSpace(stderr.String()), err.Error()))
	}

	return stdout.Bytes(), nil
}

func (d *DB) dumpSQLServer(ctx context.Context, migrationData bool) ([]byte, error) {
	type sqlTable struct {
		ObjectID int64  `db:"object_id"`
		Schema   string `db:"schema"`
		Name     string `db:"name"`
	}
	tables, err := d.Select[sqlTable](ctx, "select t.object_id as object_id, schema_name(t.schema_id) as [schema], t.name as name from sys.tables t where t.schema_id = schema_id() order by t.name")
	if err != nil {
		return nil, err
	}

	type sqlColumn struct {
		Name         string  `db:"name"`
		TypeName     string  `db:"type_name"`
		MaxLength    int     `db:"max_length"`
		Precision    int     `db:"precision"`
		Scale        int     `db:"scale"`
		Nullable     bool    `db:"nullable"`
		Collation    *string `db:"collation_name"`
		DefaultName  *string `db:"default_name"`
		DefaultDef   *string `db:"default_def"`
		IsIdentity   bool    `db:"is_identity"`
		SeedValue    int64   `db:"seed_value"`
		IncrementVal int64   `db:"increment_value"`
		ComputedDef  *string `db:"computed_def"`
		IsPersisted  bool    `db:"is_persisted"`
		Comment      *string `db:"comment"`
	}
	type sqlIndexRow struct {
		Name      string  `db:"name"`
		ColName   string  `db:"col_name"`
		Unique    bool    `db:"is_unique"`
		Primary   bool    `db:"is_primary_key"`
		TypeDesc  string  `db:"type_desc"`
		HasFilter bool    `db:"has_filter"`
		FilterDef *string `db:"filter_definition"`
	}
	type sqlCheck struct {
		Name       string `db:"name"`
		Definition string `db:"definition"`
	}

	var batches []string
	for _, tbl := range tables {
		qTable := SQLServer.quotePart(tbl.Schema) + "." + SQLServer.quotePart(tbl.Name)
		cols, err := d.Select[sqlColumn](ctx,
			"select col.name as name, type.name as type_name, col.max_length as max_length, "+
				"col.precision as precision, col.scale as scale, cast(col.is_nullable as bit) as nullable, "+
				"col.collation_name as collation_name, def.name as default_name, def.definition as default_def, "+
				"cast(col.is_identity as bit) as is_identity, "+
				"cast(coalesce(ic.seed_value, 1) as bigint) as seed_value, "+
				"cast(coalesce(ic.increment_value, 1) as bigint) as increment_value, "+
				"com.definition as computed_def, cast(coalesce(com.is_persisted, 0) as bit) as is_persisted, "+
				"cast(prop.value as nvarchar(max)) as comment "+
				"from sys.columns col "+
				"join sys.types type on col.user_type_id = type.user_type_id "+
				"left join sys.default_constraints def on col.default_object_id = def.object_id and col.object_id = def.parent_object_id "+
				"left join sys.identity_columns ic on col.object_id = ic.object_id and col.column_id = ic.column_id "+
				"left join sys.computed_columns com on col.object_id = com.object_id and col.column_id = com.column_id "+
				"left join sys.extended_properties prop on col.object_id = prop.major_id and col.column_id = prop.minor_id and prop.name = N'MS_Description' "+
				"where col.object_id = @p1 order by col.column_id",
			tbl.ObjectID,
		)
		if err != nil {
			return nil, err
		}

		idxRows, err := d.Select[sqlIndexRow](ctx,
			"select idx.name as name, col.name as col_name, cast(idx.is_unique as bit) as is_unique, "+
				"cast(idx.is_primary_key as bit) as is_primary_key, idx.type_desc as type_desc, "+
				"cast(idx.has_filter as bit) as has_filter, idx.filter_definition as filter_definition "+
				"from sys.indexes idx "+
				"join sys.index_columns idxcol on idx.object_id = idxcol.object_id and idx.index_id = idxcol.index_id "+
				"join sys.columns col on idxcol.object_id = col.object_id and idxcol.column_id = col.column_id "+
				"where idx.object_id = @p1 and idx.type > 0 and idxcol.is_included_column = 0 "+
				"order by idx.is_primary_key desc, idx.name, idxcol.key_ordinal",
			tbl.ObjectID,
		)
		if err != nil {
			return nil, err
		}

		checks, err := d.Select[sqlCheck](ctx,
			"select name, definition from sys.check_constraints where parent_object_id = @p1 order by name",
			tbl.ObjectID,
		)
		if err != nil {
			return nil, err
		}

		type idxGroup struct {
			Name      string
			Columns   []string
			Unique    bool
			Primary   bool
			TypeDesc  string
			FilterDef string
		}
		var groups []idxGroup
		idxByName := make(map[string]int)
		for _, r := range idxRows {
			if i, ok := idxByName[r.Name]; ok {
				groups[i].Columns = append(groups[i].Columns, r.ColName)
				continue
			}
			filter := ""
			if r.HasFilter && r.FilterDef != nil {
				filter = *r.FilterDef
			}
			idxByName[r.Name] = len(groups)
			groups = append(groups, idxGroup{
				Name:      r.Name,
				Columns:   []string{r.ColName},
				Unique:    r.Unique,
				Primary:   r.Primary,
				TypeDesc:  r.TypeDesc,
				FilterDef: filter,
			})
		}

		var defs []string
		for _, col := range cols {
			if col.ComputedDef != nil {
				def := SQLServer.quotePart(col.Name) + " as " + *col.ComputedDef
				if col.IsPersisted {
					def += " persisted"
				}
				defs = append(defs, def)
				continue
			}
			colType := sqlServerFormatType(col.TypeName, col.MaxLength, col.Precision, col.Scale)
			if col.TypeName == "float" && col.Precision == 53 {
				colType = "float"
			}
			def := SQLServer.quotePart(col.Name) + " " + colType
			if col.Collation != nil && *col.Collation != "" {
				def += " collate " + *col.Collation
			}
			if col.IsIdentity {
				def += fmt.Sprintf(" identity(%d, %d)", col.SeedValue, col.IncrementVal)
			}
			if col.Nullable {
				def += " null"
			} else {
				def += " not null"
			}
			if col.DefaultDef != nil {
				def += " default " + *col.DefaultDef
			}
			defs = append(defs, def)
		}

		var nonPKIndexes []idxGroup
		for _, g := range groups {
			if g.Primary {
				defs = append(defs, "constraint "+SQLServer.quotePart(g.Name)+" primary key ("+quoteAll(SQLServer, g.Columns)+")")
				continue
			}
			nonPKIndexes = append(nonPKIndexes, g)
		}
		for _, ck := range checks {
			defs = append(defs, "constraint "+SQLServer.quotePart(ck.Name)+" check "+ck.Definition)
		}

		var sb strings.Builder
		sb.WriteString("create table ")
		sb.WriteString(qTable)
		sb.WriteString(" (\n  ")
		sb.WriteString(strings.Join(defs, ",\n  "))
		sb.WriteString("\n);")

		for _, g := range nonPKIndexes {
			sb.WriteByte('\n')
			switch {
			case strings.EqualFold(g.TypeDesc, "SPATIAL"):
				sb.WriteString("create spatial index ")
			case g.Unique:
				sb.WriteString("create unique index ")
			default:
				sb.WriteString("create index ")
			}
			sb.WriteString(SQLServer.quotePart(g.Name))
			sb.WriteString(" on ")
			sb.WriteString(qTable)
			sb.WriteString(" (")
			sb.WriteString(quoteAll(SQLServer, g.Columns))
			sb.WriteByte(')')
			if g.FilterDef != "" {
				sb.WriteString(" where ")
				sb.WriteString(g.FilterDef)
			}
			sb.WriteByte(';')
		}

		tblComments, err := d.Select[string](ctx,
			"select cast(value as nvarchar(max)) from sys.extended_properties where major_id = @p1 and minor_id = 0 and name = N'MS_Description'",
			tbl.ObjectID,
		)
		if err != nil {
			return nil, err
		}
		if len(tblComments) > 0 {
			sb.WriteByte('\n')
			sb.WriteString("exec sys.sp_addextendedproperty @name = N'MS_Description', @value = ")
			sb.WriteString(sqlServerLiteral(tblComments[0]))
			sb.WriteString(", @level0type = N'SCHEMA', @level0name = ")
			sb.WriteString(sqlServerLiteral(tbl.Schema))
			sb.WriteString(", @level1type = N'TABLE', @level1name = ")
			sb.WriteString(sqlServerLiteral(tbl.Name))
			sb.WriteByte(';')
		}
		for _, col := range cols {
			if col.Comment != nil && *col.Comment != "" {
				sb.WriteByte('\n')
				sb.WriteString("exec sys.sp_addextendedproperty @name = N'MS_Description', @value = ")
				sb.WriteString(sqlServerLiteral(*col.Comment))
				sb.WriteString(", @level0type = N'SCHEMA', @level0name = ")
				sb.WriteString(sqlServerLiteral(tbl.Schema))
				sb.WriteString(", @level1type = N'TABLE', @level1name = ")
				sb.WriteString(sqlServerLiteral(tbl.Name))
				sb.WriteString(", @level2type = N'COLUMN', @level2name = ")
				sb.WriteString(sqlServerLiteral(col.Name))
				sb.WriteByte(';')
			}
		}

		batches = append(batches, sb.String())
	}

	type sqlFKRow struct {
		ParentSchema  string `db:"parent_schema"`
		ParentTable   string `db:"parent_table"`
		Name          string `db:"name"`
		ColName       string `db:"col_name"`
		ForeignSchema string `db:"foreign_schema"`
		ForeignTable  string `db:"foreign_table"`
		ForeignCol    string `db:"foreign_col"`
		OnUpdate      string `db:"on_update"`
		OnDelete      string `db:"on_delete"`
	}
	fkRows, err := d.Select[sqlFKRow](ctx,
		"select ls.name as parent_schema, lt.name as parent_table, fk.name as name, lc.name as col_name, "+
			"fs.name as foreign_schema, ft.name as foreign_table, fc.name as foreign_col, "+
			"lower(replace(fk.update_referential_action_desc, '_', ' ')) as on_update, "+
			"lower(replace(fk.delete_referential_action_desc, '_', ' ')) as on_delete "+
			"from sys.foreign_keys fk "+
			"join sys.foreign_key_columns fkc on fkc.constraint_object_id = fk.object_id "+
			"join sys.tables lt on lt.object_id = fk.parent_object_id "+
			"join sys.schemas ls on lt.schema_id = ls.schema_id "+
			"join sys.columns lc on fkc.parent_object_id = lc.object_id and fkc.parent_column_id = lc.column_id "+
			"join sys.tables ft on ft.object_id = fk.referenced_object_id "+
			"join sys.schemas fs on ft.schema_id = fs.schema_id "+
			"join sys.columns fc on fkc.referenced_object_id = fc.object_id and fkc.referenced_column_id = fc.column_id "+
			"where lt.schema_id = schema_id() order by lt.name, fk.name, fkc.constraint_column_id",
	)
	if err != nil {
		return nil, err
	}
	type fkGroup struct {
		ParentSchema   string
		ParentTable    string
		Name           string
		Columns        []string
		ForeignSchema  string
		ForeignTable   string
		ForeignColumns []string
		OnUpdate       string
		OnDelete       string
	}
	var fks []fkGroup
	fkIdx := make(map[string]int)
	for _, r := range fkRows {
		key := r.ParentSchema + "." + r.ParentTable + "." + r.Name
		if i, ok := fkIdx[key]; ok {
			fks[i].Columns = append(fks[i].Columns, r.ColName)
			fks[i].ForeignColumns = append(fks[i].ForeignColumns, r.ForeignCol)
			continue
		}
		fkIdx[key] = len(fks)
		fks = append(fks, fkGroup{
			ParentSchema:   r.ParentSchema,
			ParentTable:    r.ParentTable,
			Name:           r.Name,
			Columns:        []string{r.ColName},
			ForeignSchema:  r.ForeignSchema,
			ForeignTable:   r.ForeignTable,
			ForeignColumns: []string{r.ForeignCol},
			OnUpdate:       r.OnUpdate,
			OnDelete:       r.OnDelete,
		})
	}
	if len(fks) > 0 {
		var sb strings.Builder
		for i, fk := range fks {
			if i > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString("alter table ")
			sb.WriteString(SQLServer.quotePart(fk.ParentSchema) + "." + SQLServer.quotePart(fk.ParentTable))
			sb.WriteString(" add constraint ")
			sb.WriteString(SQLServer.quotePart(fk.Name))
			sb.WriteString(" foreign key (")
			sb.WriteString(quoteAll(SQLServer, fk.Columns))
			sb.WriteString(") references ")
			sb.WriteString(SQLServer.quotePart(fk.ForeignSchema) + "." + SQLServer.quotePart(fk.ForeignTable))
			sb.WriteString(" (")
			sb.WriteString(quoteAll(SQLServer, fk.ForeignColumns))
			sb.WriteByte(')')
			if fk.OnDelete != "" && fk.OnDelete != "no action" {
				sb.WriteString(" on delete ")
				sb.WriteString(fk.OnDelete)
			}
			if fk.OnUpdate != "" && fk.OnUpdate != "no action" {
				sb.WriteString(" on update ")
				sb.WriteString(fk.OnUpdate)
			}
			sb.WriteByte(';')
		}
		batches = append(batches, sb.String())
	}

	views, err := d.Select[string](ctx,
		"select m.definition from sys.views v join sys.sql_modules m on m.object_id = v.object_id where v.schema_id = schema_id() order by v.name",
	)
	if err != nil {
		return nil, err
	}
	for _, def := range views {
		batches = append(batches, strings.TrimSpace(def))
	}

	if migrationData {
		records, err := d.Select[migrationRecord](ctx, "select migration, batch from "+SQLServer.Quote(migrationsTable)+" order by id")
		if err != nil {
			return nil, err
		}
		if len(records) > 0 {
			var sb strings.Builder
			for i, rec := range records {
				if i > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString("insert into ")
				sb.WriteString(SQLServer.Quote(migrationsTable))
				sb.WriteString(" ([migration], [batch]) values (")
				sb.WriteString(sqlServerLiteral(rec.Migration))
				sb.WriteString(", ")
				sb.WriteString(strconv.Itoa(rec.Batch))
				sb.WriteString(");")
			}
			batches = append(batches, sb.String())
		}
	}

	if len(batches) == 0 {
		return nil, nil
	}

	return []byte(strings.Join(batches, "\nGO\n") + "\n"), nil
}

func (d *DB) loadSQLServer(ctx context.Context, dump SchemaDump) error {
	for _, batch := range splitSQLServerBatches(string(dump.Contents)) {
		if _, err := d.pool.ExecContext(ctx, batch); err != nil {
			return d.wrap("load the schema dump", err)
		}
	}

	return nil
}

func splitSQLServerBatches(script string) []string {
	var batches []string
	var cur strings.Builder
	inString := false
	inBlockComment := false

	for line := range strings.Lines(script) {
		trimmed := strings.TrimSpace(line)
		if !inString && !inBlockComment && strings.EqualFold(trimmed, "GO") {
			if batch := strings.TrimSpace(cur.String()); batch != "" {
				batches = append(batches, batch)
			}
			cur.Reset()
			continue
		}

		for i := 0; i < len(line); i++ {
			c := line[i]
			switch {
			case inBlockComment:
				if c == '*' && i+1 < len(line) && line[i+1] == '/' {
					inBlockComment = false
					i++
				}
			case inString:
				if c == '\'' {
					if i+1 < len(line) && line[i+1] == '\'' {
						i++
					} else {
						inString = false
					}
				}
			case c == '-' && i+1 < len(line) && line[i+1] == '-':
				i = len(line)
			case c == '/' && i+1 < len(line) && line[i+1] == '*':
				inBlockComment = true
				i++
			case c == '\'':
				inString = true
			}
		}

		cur.WriteString(line)
	}
	if batch := strings.TrimSpace(cur.String()); batch != "" {
		batches = append(batches, batch)
	}

	return batches
}
