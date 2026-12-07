package db

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// TableInfo describes a table returned by [SchemaBuilder.Tables].
type TableInfo struct {
	// Name is the table name.
	Name string
	// Schema is the PostgreSQL schema, the MySQL or MariaDB database name, or
	// "main" on SQLite.
	Schema string
}

// ViewInfo describes a view returned by [SchemaBuilder.Views].
type ViewInfo struct {
	// Name is the view name.
	Name string
	// Schema is the schema or database containing the view, or "main" on
	// SQLite.
	Schema string
	// Definition is the view's SQL definition as reported by the database.
	// SQLite returns the full CREATE VIEW statement.
	Definition string
}

// ColumnInfo describes a column returned by [SchemaBuilder.Columns].
type ColumnInfo struct {
	// Name is the column name.
	Name string
	// Type is the database-specific column type, such as
	// "character varying(255)" on PostgreSQL or "varchar(255)" on MySQL.
	Type string
	// Nullable reports whether the column accepts NULL.
	Nullable bool
	// Default is the column's SQL default expression, or nil if none is set.
	Default *string
	// AutoIncrement reports whether the database generates sequential values
	// for this column automatically.
	AutoIncrement bool
	// Comment is the column's comment, or empty if unset.
	Comment string
}

// IndexInfo describes an index or primary key returned by
// [SchemaBuilder.Indexes].
type IndexInfo struct {
	// Name is the index name. On SQLite, an integer primary key column is
	// reported with the name "primary".
	Name string
	// Columns lists the indexed columns in order. Expression indexes, such as
	// PostgreSQL full-text indexes, have an empty slice.
	Columns []string
	// Unique reports whether the index enforces uniqueness.
	Unique bool
	// Primary reports whether this index is the table's primary key.
	Primary bool
}

// ForeignKeyInfo describes a foreign key constraint returned by
// [SchemaBuilder.ForeignKeys].
type ForeignKeyInfo struct {
	// Name is the constraint name, or empty on SQLite because SQLite does not
	// store foreign key constraint names.
	Name string
	// Columns lists the local columns participating in the foreign key.
	Columns []string
	// ForeignSchema is the schema or database of the referenced table, or
	// "main" on SQLite.
	ForeignSchema string
	// ForeignTable is the name of the referenced table.
	ForeignTable string
	// ForeignColumns lists the referenced columns on ForeignTable in order.
	ForeignColumns []string
	// OnUpdate is the referential action on parent key updates: "no action",
	// "restrict", "cascade", "set null", or "set default".
	OnUpdate string
	// OnDelete is the referential action on parent row deletes: "no action",
	// "restrict", "cascade", "set null", or "set default".
	OnDelete string
}

// TypeInfo describes a user-defined PostgreSQL type returned by
// [SchemaBuilder.Types].
type TypeInfo struct {
	// Name is the type name.
	Name string
	// Schema is the PostgreSQL schema containing the type.
	Schema string
	// Kind is one of "base", "composite", "domain", "enum", "range", or
	// "multirange".
	Kind string
}

// Tables returns metadata for every table in the database, ordered by name. On
// PostgreSQL, Tables inspects every schema on the current search path.
func (s *SchemaBuilder) Tables(ctx context.Context) ([]TableInfo, error) {
	query := map[Dialect]string{
		Postgres: `select c.relname as name, n.nspname as schema from pg_class c join pg_namespace n on n.oid = c.relnamespace
			where c.relkind in ('r', 'p') and n.nspname = any(current_schemas(false)) order by n.nspname, c.relname`,
		MySQL: "select table_name as `name`, table_schema as `schema` from information_schema.tables " +
			"where table_schema = database() and table_type in ('BASE TABLE', 'SYSTEM VERSIONED') order by table_name",
		SQLite: `select name, schema from pragma_table_list where schema = 'main' and type in ('table', 'virtual')
			and name not like 'sqlite\_%' escape '\' order by name`,
		SQLServer: "select t.name as name, schema_name(t.schema_id) as [schema] from sys.tables t where t.schema_id = schema_id() order by t.name",
	}[s.dialect()]

	return s.db.Select[TableInfo](ctx, query)
}

// Views returns metadata for every view in the database, ordered by name.
func (s *SchemaBuilder) Views(ctx context.Context) ([]ViewInfo, error) {
	query := map[Dialect]string{
		Postgres: `select viewname as name, schemaname as schema, definition from pg_views
			where schemaname = any(current_schemas(false)) order by schemaname, viewname`,
		MySQL: "select table_name as `name`, table_schema as `schema`, view_definition as `definition` " +
			"from information_schema.views where table_schema = database() order by table_name",
		SQLite: "select name, 'main' as schema, sql as definition from sqlite_master where type = 'view' order by name",
		SQLServer: "select v.name as name, schema_name(v.schema_id) as [schema], m.definition as definition from sys.views v " +
			"join sys.sql_modules m on m.object_id = v.object_id where v.schema_id = schema_id() order by v.name",
	}[s.dialect()]

	return s.db.Select[ViewInfo](ctx, query)
}

// Types returns metadata for user-defined types (such as enums and domains) in
// a PostgreSQL database, ordered by name. On other dialects, Types returns an
// error.
func (s *SchemaBuilder) Types(ctx context.Context) ([]TypeInfo, error) {
	if s.db.dialect != Postgres {
		return nil, errors.New("db: only PostgreSQL has user-defined types")
	}

	return s.db.Select[TypeInfo](ctx, `select t.typname as name, n.nspname as schema,
		case t.typtype when 'b' then 'base' when 'c' then 'composite' when 'd' then 'domain' when 'e' then 'enum' when 'r' then 'range' else 'multirange' end as kind
		from pg_type t join pg_namespace n on n.oid = t.typnamespace left join pg_class c on c.oid = t.typrelid
		where (t.typrelid = 0 or c.relkind = 'c') and t.typtype <> 'p'
		and not (t.typinput = 'array_in'::regproc and t.typoutput = 'array_out'::regproc)
		and not exists (select 1 from pg_depend d where d.objid = t.oid and d.deptype = 'e')
		and n.nspname = any(current_schemas(false)) order by n.nspname, t.typname`)
}

// Columns returns metadata for every column of table in table order.
func (s *SchemaBuilder) Columns(ctx context.Context, table string) ([]ColumnInfo, error) {
	switch s.dialect() {
	case Postgres:
		return s.db.Select[ColumnInfo](ctx, `select a.attname as name, format_type(a.atttypid, a.atttypmod) as type,
			not a.attnotnull as nullable, case when a.attgenerated = '' then pg_get_expr(d.adbin, d.adrelid) end as default,
			(a.attidentity <> '' or coalesce(pg_get_expr(d.adbin, d.adrelid) like 'nextval(%', false)) as auto_increment,
			coalesce(col_description(a.attrelid, a.attnum), '') as comment
			from pg_attribute a left join pg_attrdef d on d.adrelid = a.attrelid and d.adnum = a.attnum
			where a.attrelid = to_regclass(?) and a.attnum > 0 and not a.attisdropped order by a.attnum`, s.db.quote(table))
	case MySQL:
		return s.db.Select[ColumnInfo](ctx, "select column_name as `name`, column_type as `type`, (is_nullable = 'YES') as `nullable`, "+
			"column_default as `default`, (extra like '%auto_increment%') as `auto_increment`, column_comment as `comment` "+
			"from information_schema.columns where table_schema = database() and table_name = ? order by ordinal_position", table)
	case SQLServer:
		schemaName, tableName := sqlServerSplitTable(table)
		schemaExpr := "schema_name()"
		args := []any{tableName}
		if schemaName != "" {
			schemaExpr = "?"
			args = append(args, schemaName)
		}
		type sqlColRow struct {
			Name          string
			TypeName      string
			MaxLength     int
			Precision     int
			Scale         int
			Nullable      bool
			Default       *string
			AutoIncrement bool
			Comment       string
		}
		rows, err := s.db.Select[sqlColRow](ctx,
			"select col.name as name, type.name as type_name, col.max_length as max_length, "+
				"col.precision as precision, col.scale as scale, cast(col.is_nullable as bit) as nullable, "+
				"def.definition as [default], cast(col.is_identity as bit) as auto_increment, "+
				"coalesce(cast(prop.value as nvarchar(max)), N'') as comment "+
				"from sys.columns col "+
				"join sys.types type on col.user_type_id = type.user_type_id "+
				"join sys.objects obj on col.object_id = obj.object_id "+
				"join sys.schemas scm on obj.schema_id = scm.schema_id "+
				"left join sys.default_constraints def on col.default_object_id = def.object_id and col.object_id = def.parent_object_id "+
				"left join sys.extended_properties prop on obj.object_id = prop.major_id and col.column_id = prop.minor_id and prop.name = N'MS_Description' "+
				"where obj.type in ('U', 'V') and obj.name = ? and scm.name = "+schemaExpr+" order by col.column_id",
			args...,
		)
		if err != nil {
			return nil, err
		}
		columns := make([]ColumnInfo, len(rows))
		for i, r := range rows {
			columns[i] = ColumnInfo{
				Name:          r.Name,
				Type:          sqlServerFormatType(r.TypeName, r.MaxLength, r.Precision, r.Scale),
				Nullable:      r.Nullable,
				Default:       r.Default,
				AutoIncrement: r.AutoIncrement,
				Comment:       r.Comment,
			}
		}
		return columns, nil
	default:
		return s.db.Select[ColumnInfo](ctx, `select name, type, ("notnull" = 0) as nullable, dflt_value as "default",
			(pk = 1 and lower(type) = 'integer' and (select sql from sqlite_master where type = 'table' and name = ? collate nocase) like '%autoincrement%') as auto_increment,
			'' as comment from pragma_table_xinfo(?) where hidden <> 1 order by cid`, table, table)
	}
}

// Indexes returns metadata for every index and primary key of table, ordered by
// name.
func (s *SchemaBuilder) Indexes(ctx context.Context, table string) ([]IndexInfo, error) {
	type indexRow struct {
		Name    string
		Columns string
		Unique  bool
		Primary bool
	}
	var rows []indexRow
	var err error
	switch s.dialect() {
	case Postgres:
		rows, err = s.db.Select[indexRow](ctx, `select ic.relname as name, coalesce((select string_agg(a.attname, ',' order by k.position)
			from unnest(i.indkey::int2[]) with ordinality as k(attnum, position)
			join pg_attribute a on a.attrelid = i.indrelid and a.attnum = k.attnum), '') as columns,
			i.indisunique as unique, i.indisprimary as primary
			from pg_index i join pg_class ic on ic.oid = i.indexrelid where i.indrelid = to_regclass(?) order by ic.relname`, s.db.quote(table))
	case MySQL:
		rows, err = s.db.Select[indexRow](ctx, "select index_name as `name`, group_concat(column_name order by seq_in_index separator ',') as `columns`, "+
			"(min(non_unique) = 0) as `unique`, (index_name = 'PRIMARY') as `primary` from information_schema.statistics "+
			"where table_schema = database() and table_name = ? group by index_name order by index_name", table)
	case SQLServer:
		schemaName, tableName := sqlServerSplitTable(table)
		schemaExpr := "schema_name()"
		args := []any{tableName}
		if schemaName != "" {
			schemaExpr = "?"
			args = append(args, schemaName)
		}
		type sqlIndexRow struct {
			Name    string
			ColName string
			Unique  bool
			Primary bool
		}
		raw, err := s.db.Select[sqlIndexRow](ctx,
			"select idx.name as name, col.name as col_name, cast(idx.is_unique as bit) as [unique], cast(idx.is_primary_key as bit) as [primary] "+
				"from sys.indexes idx "+
				"join sys.objects obj on idx.object_id = obj.object_id "+
				"join sys.schemas scm on obj.schema_id = scm.schema_id "+
				"join sys.index_columns idxcol on idx.object_id = idxcol.object_id and idx.index_id = idxcol.index_id "+
				"join sys.columns col on idxcol.object_id = col.object_id and idxcol.column_id = col.column_id "+
				"where obj.type = 'U' and idx.type > 0 and idxcol.is_included_column = 0 and obj.name = ? and scm.name = "+schemaExpr+" "+
				"order by idx.name, idxcol.key_ordinal",
			args...,
		)
		if err != nil {
			return nil, err
		}
		var indexes []IndexInfo
		byName := make(map[string]int)
		for _, r := range raw {
			if i, ok := byName[r.Name]; ok {
				indexes[i].Columns = append(indexes[i].Columns, r.ColName)
				continue
			}
			byName[r.Name] = len(indexes)
			indexes = append(indexes, IndexInfo{Name: r.Name, Columns: []string{r.ColName}, Unique: r.Unique, Primary: r.Primary})
		}
		return indexes, nil
	default:
		rows, err = s.db.Select[indexRow](ctx, `select l.name as name, coalesce((select group_concat(name, ',') from
			(select name from pragma_index_info(l.name) order by seqno)), '') as columns, l."unique" as "unique", (l.origin = 'pk') as "primary"
			from pragma_index_list(?) l order by l.name`, table)
	}
	if err != nil {
		return nil, err
	}

	indexes := make([]IndexInfo, len(rows))
	for i, row := range rows {
		indexes[i] = IndexInfo{Name: row.Name, Columns: splitList(row.Columns), Unique: row.Unique, Primary: row.Primary}
	}

	// A SQLite table's integer primary key is its rowid, which has no index.
	if s.db.dialect == SQLite && !slices.ContainsFunc(indexes, func(index IndexInfo) bool { return index.Primary }) {
		key, err := s.db.Select[string](ctx, "select name from pragma_table_xinfo(?) where pk > 0 order by pk", table)
		if err != nil {
			return nil, err
		}
		if len(key) > 0 {
			indexes = append(indexes, IndexInfo{Name: "primary", Columns: key, Unique: true, Primary: true})
		}
	}

	return indexes, nil
}

func splitList(list string) []string {
	if list == "" {
		return nil
	}

	return strings.Split(list, ",")
}

// HasIndex reports whether table has an index matching either a single index
// name or an ordered list of column names:
//
//	conn.Schema().HasIndex(ctx, "users", "users_email_unique")
//	conn.Schema().HasIndex(ctx, "users", "team_id", "created_at")
func (s *SchemaBuilder) HasIndex(ctx context.Context, table string, nameOrColumns ...string) (bool, error) {
	return s.hasIndex(ctx, table, nameOrColumns, false)
}

// HasUnique reports whether table has a unique index matching either a single
// index name or an ordered list of column names, as [SchemaBuilder.HasIndex]
// does.
func (s *SchemaBuilder) HasUnique(ctx context.Context, table string, nameOrColumns ...string) (bool, error) {
	return s.hasIndex(ctx, table, nameOrColumns, true)
}

func (s *SchemaBuilder) hasIndex(ctx context.Context, table string, nameOrColumns []string, unique bool) (bool, error) {
	indexes, err := s.Indexes(ctx, table)
	if err != nil {
		return false, err
	}

	return slices.ContainsFunc(indexes, func(index IndexInfo) bool {
		named := len(nameOrColumns) == 1 && strings.EqualFold(index.Name, nameOrColumns[0])
		return (named || slices.Equal(index.Columns, nameOrColumns)) && (index.Unique || !unique)
	}), nil
}

// ForeignKeys returns metadata for every foreign key constraint on table.
func (s *SchemaBuilder) ForeignKeys(ctx context.Context, table string) ([]ForeignKeyInfo, error) {
	type fkRow struct {
		Name           string
		Columns        string
		ForeignSchema  string
		ForeignTable   string
		ForeignColumns string
		OnUpdate       string
		OnDelete       string
	}
	var rows []fkRow
	var err error
	switch s.dialect() {
	case Postgres:
		action := func(column string) string {
			return "case " + column + " when 'r' then 'restrict' when 'c' then 'cascade' when 'n' then 'set null' when 'd' then 'set default' else 'no action' end"
		}
		rows, err = s.db.Select[fkRow](ctx, `select c.conname as name, string_agg(la.attname, ',' order by k.ord) as columns,
			fn.nspname as foreign_schema, fc.relname as foreign_table, string_agg(fa.attname, ',' order by k.ord) as foreign_columns,
			`+action("c.confupdtype")+` as on_update, `+action("c.confdeltype")+` as on_delete
			from pg_constraint c join pg_class fc on fc.oid = c.confrelid join pg_namespace fn on fn.oid = fc.relnamespace
			join lateral unnest(c.conkey) with ordinality as k(num, ord) on true
			join pg_attribute la on la.attrelid = c.conrelid and la.attnum = k.num
			join pg_attribute fa on fa.attrelid = c.confrelid and fa.attnum = c.confkey[k.ord]
			where c.contype = 'f' and c.conrelid = to_regclass(?)
			group by c.conname, fn.nspname, fc.relname, c.confupdtype, c.confdeltype order by c.conname`, s.db.quote(table))
	case MySQL:
		rows, err = s.db.Select[fkRow](ctx, "select kc.constraint_name as `name`, "+
			"group_concat(kc.column_name order by kc.ordinal_position separator ',') as `columns`, "+
			"kc.referenced_table_schema as `foreign_schema`, kc.referenced_table_name as `foreign_table`, "+
			"group_concat(kc.referenced_column_name order by kc.ordinal_position separator ',') as `foreign_columns`, "+
			"lower(rc.update_rule) as `on_update`, lower(rc.delete_rule) as `on_delete` "+
			"from information_schema.key_column_usage kc join information_schema.referential_constraints rc "+
			"on rc.constraint_schema = kc.constraint_schema and rc.constraint_name = kc.constraint_name "+
			"where kc.table_schema = database() and kc.table_name = ? and kc.referenced_table_name is not null "+
			"group by kc.constraint_name, kc.referenced_table_schema, kc.referenced_table_name, rc.update_rule, rc.delete_rule "+
			"order by kc.constraint_name", table)
	case SQLServer:
		schemaName, tableName := sqlServerSplitTable(table)
		schemaExpr := "schema_name()"
		args := []any{tableName}
		if schemaName != "" {
			schemaExpr = "?"
			args = append(args, schemaName)
		}
		type sqlFKRow struct {
			Name          string
			ColName       string
			ForeignSchema string
			ForeignTable  string
			ForeignCol    string
			OnUpdate      string
			OnDelete      string
		}
		raw, err := s.db.Select[sqlFKRow](ctx,
			"select fk.name as name, lc.name as col_name, fs.name as foreign_schema, ft.name as foreign_table, fc.name as foreign_col, "+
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
				"where lt.name = ? and ls.name = "+schemaExpr+" order by fk.name, fkc.constraint_column_id",
			args...,
		)
		if err != nil {
			return nil, err
		}
		var keys []ForeignKeyInfo
		byName := make(map[string]int)
		for _, r := range raw {
			if i, ok := byName[r.Name]; ok {
				keys[i].Columns = append(keys[i].Columns, r.ColName)
				keys[i].ForeignColumns = append(keys[i].ForeignColumns, r.ForeignCol)
				continue
			}
			byName[r.Name] = len(keys)
			keys = append(keys, ForeignKeyInfo{
				Name:           r.Name,
				Columns:        []string{r.ColName},
				ForeignSchema:  r.ForeignSchema,
				ForeignTable:   r.ForeignTable,
				ForeignColumns: []string{r.ForeignCol},
				OnUpdate:       r.OnUpdate,
				OnDelete:       r.OnDelete,
			})
		}
		return keys, nil
	default:
		// SQLite numbers a table's foreign keys from the last one declared.
		rows, err = s.db.Select[fkRow](ctx, `select '' as name, group_concat("from", ',') as columns, 'main' as foreign_schema,
			"table" as foreign_table, group_concat("to", ',') as foreign_columns, lower(on_update) as on_update, lower(on_delete) as on_delete
			from (select * from pragma_foreign_key_list(?) order by id desc, seq)
			group by id, "table", on_update, on_delete order by id desc`, table)
	}
	if err != nil {
		return nil, err
	}

	keys := make([]ForeignKeyInfo, len(rows))
	for i, row := range rows {
		keys[i] = ForeignKeyInfo{
			Name: row.Name, Columns: splitList(row.Columns),
			ForeignSchema: row.ForeignSchema, ForeignTable: row.ForeignTable, ForeignColumns: splitList(row.ForeignColumns),
			OnUpdate: row.OnUpdate, OnDelete: row.OnDelete,
		}
	}

	return keys, nil
}

func sqlServerFormatType(typeName string, maxLength, precision, scale int) string {
	switch typeName {
	case "nchar", "nvarchar":
		if maxLength == -1 {
			return typeName + "(max)"
		}
		return fmt.Sprintf("%s(%d)", typeName, maxLength/2)
	case "binary", "varbinary", "char", "varchar":
		if maxLength == -1 {
			return typeName + "(max)"
		}
		return fmt.Sprintf("%s(%d)", typeName, maxLength)
	case "decimal", "numeric":
		return fmt.Sprintf("%s(%d,%d)", typeName, precision, scale)
	case "datetime2", "datetimeoffset", "time":
		return fmt.Sprintf("%s(%d)", typeName, scale)
	case "float":
		return fmt.Sprintf("float(%d)", precision)
	default:
		return typeName
	}
}
