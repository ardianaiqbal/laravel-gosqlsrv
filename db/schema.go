package db

import (
	"context"
	"slices"
	"strings"
)

// SchemaBuilder creates, alters, drops, and inspects tables across all
// supported dialects from a single Go API. Obtain one from [DB.Schema], or use
// package schema to run operations directly on a context's connection:
//
//	err := conn.Schema().Create(ctx, "flights", func(table *db.Blueprint) {
//		table.ID()
//		table.String("name")
//		table.String("airline")
//		table.Timestamps()
//	})
//
// The callback passed to [SchemaBuilder.Create] and [SchemaBuilder.Alter]
// records the blueprint before executing any SQL, so validation mistakes such
// as a foreign key without a target table fail before the database is touched.
type SchemaBuilder struct {
	db *DB
}

// Schema returns a [SchemaBuilder] bound to d's writer, or to the transaction
// d represents. For context-based migrations, use package schema instead.
func (d *DB) Schema() *SchemaBuilder {
	return &SchemaBuilder{db: d.Writer()}
}

// Create creates a new table using the columns, indexes, and foreign keys added
// to the [Blueprint] inside define.
func (s *SchemaBuilder) Create(ctx context.Context, table string, define func(table *Blueprint)) error {
	b, err := s.blueprint(table, true, define)
	if err != nil {
		return err
	}

	statements, err := b.createSQL()
	if err != nil {
		return err
	}

	return s.run(ctx, statements)
}

// Alter modifies an existing table using the changes recorded in define.
// Columns defined on the [Blueprint] are added unless marked with
// [Column.Change], and drop or rename methods modify existing columns, indexes,
// and constraints:
//
//	err := conn.Schema().Alter(ctx, "users", func(table *db.Blueprint) {
//		table.Integer("votes").Default(0)
//		table.RenameColumn("bio", "about")
//		table.DropColumn("legacy_flags")
//	})
//
// On SQLite, adding a nullable column, renaming a column, and adding or
// dropping an index run in place. Any other change rebuilds the table along
// with its rows, indexes, and triggers. Rebuilding requires foreign key checks
// to be off so referencing rows are not deleted or orphaned; migrations handle
// this automatically, and Alter handles it when run on a connection pool.
// Inside an open transaction with foreign key checks enabled, Alter returns an
// error if another table references the rebuilt table.
func (s *SchemaBuilder) Alter(ctx context.Context, table string, define func(table *Blueprint)) error {
	b, err := s.blueprint(table, false, define)
	if err != nil {
		return err
	}
	if s.db.dialect == SQLite {
		return s.alterSQLite(ctx, b)
	}

	var statements []string
	for _, command := range b.commands {
		more, err := b.alterSQL(command)
		if err != nil {
			return err
		}
		statements = append(statements, more...)
	}

	return s.run(ctx, statements)
}

func (s *SchemaBuilder) blueprint(table string, creating bool, define func(table *Blueprint)) (*Blueprint, error) {
	if s.db.err != nil {
		return nil, s.db.err
	}

	b := &Blueprint{table: table, dialect: s.db.dialect, creating: creating, timePrecision: s.db.digits}
	define(b)

	return b, b.finish()
}

// run runs DDL statements as written, since a default or a comment may hold
// a question mark.
func (s *SchemaBuilder) run(ctx context.Context, statements []string) error {
	for _, statement := range statements {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}

	return nil
}

// Rename renames an existing table from its current name to to. Existing
// indexes and foreign keys keep their original names, such as
// posts_user_id_foreign.
func (s *SchemaBuilder) Rename(ctx context.Context, from, to string) error {
	statement := "alter table " + s.db.quote(from) + " rename to " + s.db.quote(to)
	switch s.db.dialect {
	case MySQL, MariaDB:
		statement = "rename table " + s.db.quote(from) + " to " + s.db.quote(to)
	case SQLServer:
		statement = "exec sp_rename " + sqlServerLiteral(from) + ", " + sqlServerLiteral(to)
	}

	return s.run(ctx, []string{statement})
}

// Drop removes a table and all of its rows. It returns an error if the table
// does not exist.
func (s *SchemaBuilder) Drop(ctx context.Context, table string) error {
	return s.run(ctx, []string{"drop table " + s.db.quote(table)})
}

// DropIfExists removes a table and all of its rows if the table exists, and
// does nothing otherwise.
func (s *SchemaBuilder) DropIfExists(ctx context.Context, table string) error {
	return s.run(ctx, []string{"drop table if exists " + s.db.quote(table)})
}

// HasTable reports whether the named table exists in the database.
func (s *SchemaBuilder) HasTable(ctx context.Context, table string) (bool, error) {
	query := map[Dialect]string{
		Postgres:  "select count(*) from information_schema.tables where table_schema = current_schema() and table_name = ? and table_type = 'BASE TABLE'",
		MySQL:     "select count(*) from information_schema.tables where table_schema = database() and table_name = ? and table_type = 'BASE TABLE'",
		SQLite:    "select count(*) from sqlite_master where type = 'table' and name = ?",
		SQLServer: "select count(*) from information_schema.tables where table_schema = schema_name() and table_name = ? and table_type = 'BASE TABLE'",
	}[s.dialect()]

	return s.exists(ctx, query, table)
}

// HasColumn reports whether the named table has the given column.
func (s *SchemaBuilder) HasColumn(ctx context.Context, table, column string) (bool, error) {
	query := map[Dialect]string{
		Postgres:  "select count(*) from information_schema.columns where table_schema = current_schema() and table_name = ? and column_name = ?",
		MySQL:     "select count(*) from information_schema.columns where table_schema = database() and table_name = ? and column_name = ?",
		SQLite:    "select count(*) from pragma_table_xinfo(?) where name = ?",
		SQLServer: "select count(*) from information_schema.columns where table_schema = schema_name() and table_name = ? and column_name = ?",
	}[s.dialect()]

	return s.exists(ctx, query, table, column)
}

// HasColumns reports whether the named table has every listed column, matching
// column names case-insensitively.
func (s *SchemaBuilder) HasColumns(ctx context.Context, table string, columns ...string) (bool, error) {
	existing, err := s.Columns(ctx, table)
	if err != nil {
		return false, err
	}

	return !slices.ContainsFunc(columns, func(column string) bool {
		return !slices.ContainsFunc(existing, func(c ColumnInfo) bool { return strings.EqualFold(c.Name, column) })
	}), nil
}

// HasView reports whether the database has a view with the given name, matching
// case-insensitively.
func (s *SchemaBuilder) HasView(ctx context.Context, view string) (bool, error) {
	views, err := s.Views(ctx)
	if err != nil {
		return false, err
	}

	return slices.ContainsFunc(views, func(v ViewInfo) bool { return strings.EqualFold(v.Name, view) }), nil
}

// EnsureVectorExtension installs the pgvector extension on PostgreSQL if it is
// not already present so migrations can create [Blueprint.Vector] columns.
// MariaDB includes vector support natively, so EnsureVectorExtension is a no-op
// there. It returns an error on other dialects or if the PostgreSQL role lacks
// permission to create extensions.
func (s *SchemaBuilder) EnsureVectorExtension(ctx context.Context) error {
	switch s.db.dialect {
	case Postgres:
		_, err := s.db.Exec(ctx, "create extension if not exists vector")
		return err
	case MariaDB:
		return nil
	}

	return vectorError(s.db.dialect)
}

// dialect returns MySQL for MariaDB, whose catalog queries are the same.
func (s *SchemaBuilder) dialect() Dialect {
	if s.db.dialect == MariaDB {
		return MySQL
	}

	return s.db.dialect
}

func (s *SchemaBuilder) exists(ctx context.Context, query string, args ...any) (bool, error) {
	count, err := s.db.SelectOne[int64](ctx, query, args...)
	if err != nil {
		return false, err
	}

	return count > 0, nil
}

// WithoutForeignKeyConstraints runs fn inside a transaction with foreign key
// checks disabled so seeders or commands can truncate or populate tables in any
// order. Checks are restored when the transaction finishes, even if fn returns
// an error:
//
//	err := db.From(ctx).Schema().WithoutForeignKeyConstraints(ctx, func(ctx context.Context) error {
//		if _, err := db.Table("posts").Delete(ctx); err != nil {
//			return err
//		}
//		_, err := db.Table("users").Delete(ctx)
//		return err
//	})
//
// Leave all foreign key references valid before fn returns on PostgreSQL and
// SQLite. SQLite verifies all references before committing, and PostgreSQL
// defers only constraints created with [ForeignKey.Deferrable] until fn
// returns while checking non-deferrable constraints immediately. On SQLite,
// foreign key checks cannot be toggled inside an already-open transaction.
//
// The context passed to fn is bound to the transaction, as in [Transaction].
func (s *SchemaBuilder) WithoutForeignKeyConstraints(ctx context.Context, fn func(ctx context.Context) error) error {
	return s.withoutForeignKeys(ctx, func(tx *DB) error { return fn(tx.Context(ctx)) })
}

// withoutForeignKeys runs fn as [SchemaBuilder.WithoutForeignKeyConstraints]
// does, with the transaction.
func (s *SchemaBuilder) withoutForeignKeys(ctx context.Context, fn func(tx *DB) error) error {
	switch s.dialect() {
	case SQLite:
		return s.db.sqliteWithoutForeignKeys(ctx, true, fn)
	case Postgres:
		return s.db.transaction(ctx, func(tx *DB) error {
			if _, err := tx.ExecContext(ctx, "set constraints all deferred"); err != nil {
				return err
			}
			if err := fn(tx); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "set constraints all immediate")
			return err
		})
	case SQLServer:
		return s.db.transaction(ctx, func(tx *DB) error {
			type sqlTable struct {
				Schema string
				Name   string
			}
			tables, err := tx.Select[sqlTable](ctx, "select schema_name(schema_id) as [schema], name from sys.tables where schema_id = schema_id()")
			if err != nil {
				return err
			}
			for _, t := range tables {
				if _, err := tx.ExecContext(ctx, "alter table "+SQLServer.quotePart(t.Schema)+"."+SQLServer.quotePart(t.Name)+" nocheck constraint all"); err != nil {
					return err
				}
			}
			defer func() {
				noCancel := context.WithoutCancel(ctx)
				for _, t := range tables {
					_, _ = tx.ExecContext(noCancel, "alter table "+SQLServer.quotePart(t.Schema)+"."+SQLServer.quotePart(t.Name)+" with check check constraint all")
				}
			}()

			return fn(tx)
		})
	}

	// The setting is per connection, so it changes on the transaction's.
	return s.db.transaction(ctx, func(tx *DB) error {
		if _, err := tx.ExecContext(ctx, "set foreign_key_checks = 0"); err != nil {
			return err
		}
		defer func() { _, _ = tx.ExecContext(context.WithoutCancel(ctx), "set foreign_key_checks = 1") }()

		return fn(tx)
	})
}

// postgresRelationsQuery lists DROP ... IF EXISTS statements for every
// materialized view, view, table, and foreign table in the search path's
// schemas that no extension owns.
const postgresRelationsQuery = `select case c.relkind when 'm' then 1 when 'v' then 2 when 'r' then 3 when 'p' then 3 else 4 end as rank,
	case c.relkind
		when 'm' then 'drop materialized view if exists '
		when 'v' then 'drop view if exists '
		when 'f' then 'drop foreign table if exists '
		else 'drop table if exists '
	end || format('%I.%I', n.nspname, c.relname) as statement
	from pg_class c join pg_namespace n on n.oid = c.relnamespace
	where c.relkind in ('m', 'v', 'r', 'p', 'f') and n.nspname = any(current_schemas(false))
	and not exists (select 1 from pg_depend d where d.classid = 'pg_class'::regclass and d.objid = c.oid and d.deptype = 'e')`

// postgresOtherObjectsQuery lists DROP ... IF EXISTS statements for the
// routines, domains, types, and standalone sequences in the search path's
// schemas that no extension owns.
const postgresOtherObjectsQuery = `select 5 as rank,
	'drop routine if exists ' || format('%I.%I(%s)', n.nspname, p.proname, pg_get_function_identity_arguments(p.oid)) as statement
	from pg_proc p join pg_namespace n on n.oid = p.pronamespace
	where p.prokind in ('f', 'p', 'a', 'w') and n.nspname = any(current_schemas(false))
	and not exists (select 1 from pg_depend d where d.classid = 'pg_proc'::regclass and d.objid = p.oid and d.deptype = 'e')
	union all
	select case t.typtype when 'd' then 6 else 7 end,
	case t.typtype when 'd' then 'drop domain if exists ' else 'drop type if exists ' end || format('%I.%I', n.nspname, t.typname)
	from pg_type t join pg_namespace n on n.oid = t.typnamespace
	left join pg_class c on c.oid = t.typrelid
	where n.nspname = any(current_schemas(false)) and (t.typtype in ('e', 'd', 'r') or (t.typtype = 'c' and c.relkind = 'c'))
	and not exists (select 1 from pg_depend d where d.classid = 'pg_type'::regclass and d.objid = t.oid and d.deptype = 'e')
	union all
	select 8, 'drop sequence if exists ' || format('%I.%I', n.nspname, c.relname)
	from pg_class c join pg_namespace n on n.oid = c.relnamespace
	where n.nspname = any(current_schemas(false)) and c.relkind = 'S'
	and not exists (select 1 from pg_depend d where d.classid = 'pg_class'::regclass and d.objid = c.oid
		and (d.deptype = 'e' or (d.deptype in ('a', 'i') and d.refclassid = 'pg_class'::regclass)))`

// dropPostgres runs the DROP ... CASCADE statements produced by query in rank
// order.
func (s *SchemaBuilder) dropPostgres(ctx context.Context, query string) error {
	statements, err := s.db.Select[string](ctx, "select statement || ' cascade' from ("+query+") objects order by rank, statement")
	if err != nil {
		return err
	}

	return s.run(ctx, statements)
}

// dropPostgresAll drops every user-owned relation, routine, domain, type, and
// standalone sequence in the schemas on the PostgreSQL search path.
func (s *SchemaBuilder) dropPostgresAll(ctx context.Context) error {
	return s.dropPostgres(ctx, postgresRelationsQuery+" union all "+postgresOtherObjectsQuery)
}

// DropAllTables drops every table and view in the database along with their
// rows, regardless of what created them. On PostgreSQL, it drops materialized
// views, views, tables, and foreign tables in the schemas on the search path,
// leaving objects owned by extensions intact.
func (s *SchemaBuilder) DropAllTables(ctx context.Context) error {
	switch s.dialect() {
	case Postgres:
		return s.dropPostgres(ctx, postgresRelationsQuery)
	case MySQL:
		type mysqlObject struct {
			Name string `db:"name"`
			Kind string `db:"kind"`
		}
		objects, err := s.db.Select[mysqlObject](ctx, "select table_name as name, table_type as kind from information_schema.tables where table_schema = database()")
		if err != nil || len(objects) == 0 {
			return err
		}

		var views, tables []string
		for _, object := range objects {
			if strings.EqualFold(object.Kind, "VIEW") {
				views = append(views, object.Name)
			} else {
				tables = append(tables, object.Name)
			}
		}

		var statements []string
		if len(views) > 0 {
			statements = append(statements, "drop view if exists "+quoteAll(MySQL, views))
		}
		if len(tables) > 0 {
			statements = append(statements, "drop table if exists "+quoteAll(MySQL, tables))
		}

		return s.withoutForeignKeys(ctx, func(tx *DB) error {
			return tx.Schema().run(ctx, statements)
		})
	case SQLServer:
		type sqlFK struct {
			Schema string
			Table  string
			Name   string
		}
		fks, err := s.db.Select[sqlFK](ctx, "select schema_name(t.schema_id) as [schema], t.name as [table], fk.name as [name] from sys.foreign_keys fk join sys.tables t on t.object_id = fk.parent_object_id where t.schema_id = schema_id()")
		if err != nil {
			return err
		}
		type sqlObj struct {
			Schema string
			Name   string
		}
		views, err := s.db.Select[sqlObj](ctx, "select schema_name(schema_id) as [schema], name from sys.views where schema_id = schema_id()")
		if err != nil {
			return err
		}
		tables, err := s.db.Select[sqlObj](ctx, "select schema_name(schema_id) as [schema], name from sys.tables where schema_id = schema_id()")
		if err != nil {
			return err
		}
		var statements []string
		for _, fk := range fks {
			statements = append(statements, "alter table "+SQLServer.quotePart(fk.Schema)+"."+SQLServer.quotePart(fk.Table)+" drop constraint "+SQLServer.quotePart(fk.Name))
		}
		for _, v := range views {
			statements = append(statements, "drop view if exists "+SQLServer.quotePart(v.Schema)+"."+SQLServer.quotePart(v.Name))
		}
		for _, t := range tables {
			statements = append(statements, "drop table if exists "+SQLServer.quotePart(t.Schema)+"."+SQLServer.quotePart(t.Name))
		}

		return s.run(ctx, statements)
	}

	return s.db.sqliteWithoutForeignKeys(ctx, false, func(tx *DB) error {
		type sqliteObject struct {
			Name string `db:"name"`
			Kind string `db:"type"`
		}
		objects, err := tx.Select[sqliteObject](ctx, "select name, type from sqlite_master where type in ('table', 'view') and name not like 'sqlite\\_%' escape '\\' order by type = 'table'")
		if err != nil {
			return err
		}

		var statements []string
		for _, object := range objects {
			statements = append(statements, "drop "+object.Kind+" if exists "+tx.quote(object.Name))
		}

		return tx.Schema().run(ctx, statements)
	})
}
