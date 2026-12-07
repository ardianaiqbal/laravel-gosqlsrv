package db

import (
	"fmt"
	"strconv"
	"strings"
)

// The SQL each database gets for a blueprint, following the column types and
// statements of Laravel's schema grammars.

func (b *Blueprint) mysql() bool {
	return b.dialect == MySQL || b.dialect == MariaDB
}

func (b *Blueprint) quote(identifier string) string {
	return b.dialect.Quote(identifier)
}

func (b *Blueprint) sqlTable() string {
	if b.dialect == SQLServer && b.temporary && !strings.HasPrefix(b.table, "#") {
		return "#" + b.table
	}

	return b.table
}

// createSQL returns the statements that create the table: the create table
// statement, then its indexes, foreign keys, and comments.
func (b *Blueprint) createSQL() ([]string, error) {
	var definitions []string
	for _, command := range b.commands {
		if command.kind != addColumn {
			continue
		}
		definitions = append(definitions, b.columnSQL(command.column))
	}

	primary := b.primaryKey()
	if b.mysql() && primary != nil {
		definitions = append(definitions, "primary key "+b.algorithm(primary)+"("+quoteAll(b.dialect, primary.columns)+")")
	} else if b.dialect == SQLServer && primary != nil {
		definitions = append(definitions, "constraint "+b.quote(primary.name)+" primary key ("+quoteAll(b.dialect, primary.columns)+")")
	}
	for _, command := range b.commands {
		if command.kind == addCheck {
			definitions = append(definitions, b.checkSQL(command))
		}
	}
	if b.dialect == SQLite {
		// SQLite can't add a foreign key or a primary key to a table that
		// exists, so the create table statement holds them.
		for _, command := range b.commands {
			if command.kind == addForeign {
				definitions = append(definitions, b.foreignKeySQL(command.foreign))
			}
		}
		if primary != nil {
			definitions = append(definitions, "primary key ("+quoteAll(b.dialect, primary.columns)+")")
		}
	}

	create := "create table "
	if b.temporary && b.dialect != SQLServer {
		create = "create temporary table "
	}
	sql := create + b.quote(b.sqlTable()) + " (" + strings.Join(definitions, ", ") + ")"
	if b.mysql() {
		sql += b.mysqlTableOptions()
	}
	statements := []string{sql}

	for _, command := range b.commands {
		switch {
		case command.kind == addColumn:
			statements = append(statements, b.columnExtras(command.column)...)
		case command.kind == addIndex && command.index.kind == primaryIndex && b.dialect != Postgres:
		case command.kind == addForeign && b.dialect == SQLite:
		case command.kind == tableComment, command.kind == addCheck:
		default:
			more, err := b.alterSQL(command)
			if err != nil {
				return nil, err
			}
			statements = append(statements, more...)
		}
	}
	if b.comment != nil && b.dialect == Postgres {
		statements = append(statements, "comment on table "+b.quote(b.table)+" is "+b.literal(*b.comment))
	} else if b.comment != nil && b.dialect == SQLServer {
		statements = append(statements, sqlServerCommentSQL(b.sqlTable(), "", b.comment))
	}

	return statements, nil
}

func (b *Blueprint) mysqlTableOptions() string {
	var options string
	if b.charset != "" {
		options += " default character set " + b.charset
	}
	if b.collation != "" {
		options += " collate " + b.literal(b.collation)
	}
	if b.engine != "" {
		options += " engine = " + b.engine
	}
	if b.comment != nil {
		options += " comment = " + b.literal(*b.comment)
	}

	return options
}

func (b *Blueprint) primaryKey() *Index {
	for _, command := range b.commands {
		if command.kind == addIndex && command.index.kind == primaryIndex {
			return command.index
		}
	}

	return nil
}

// alterSQL returns the statements for one command of [SchemaBuilder.Alter] on
// PostgreSQL, MySQL, and MariaDB, and for the commands SQLite makes in
// place.
func (b *Blueprint) alterSQL(command *schemaCommand) ([]string, error) {
	table := b.quote(b.sqlTable())

	switch command.kind {
	case addColumn:
		definition := b.columnSQL(command.column)
		add := "alter table " + table + " add column "
		if b.mysql() || b.dialect == SQLServer {
			add = "alter table " + table + " add "
		}

		add += definition + algorithmSQL(b.dialect, command.column.instant, command.column.lock)

		return append([]string{add}, b.columnExtras(command.column)...), nil
	case changeColumn:
		return b.changeSQL(command.column)
	case renameColumn:
		if b.dialect == SQLServer {
			return []string{"exec sp_rename " + sqlServerLiteral(table+"."+b.quote(command.name)) + ", " + sqlServerLiteral(command.to) + ", N'COLUMN'"}, nil
		}

		return []string{"alter table " + table + " rename column " + b.quote(command.name) + " to " + b.quote(command.to)}, nil
	case dropColumn:
		if b.dialect == SQLServer {
			return b.sqlServerDropColumn(command.columns), nil
		}
		drop := "drop column "
		if b.mysql() {
			drop = "drop "
		}
		parts := make([]string, len(command.columns))
		for i, column := range command.columns {
			parts[i] = drop + b.quote(column)
		}

		return []string{"alter table " + table + " " + strings.Join(parts, ", ") + algorithmSQL(b.dialect, command.instant, command.lock)}, nil
	case addIndex:
		return b.indexSQL(command.index)
	case addForeign:
		return []string{"alter table " + table + " add " + b.foreignKeySQL(command.foreign) + algorithmSQL(b.dialect, false, command.foreign.lock)}, nil
	case dropPrimary:
		if b.mysql() {
			return []string{"alter table " + table + " drop primary key"}, nil
		}
		if b.dialect == SQLServer {
			obj := sqlServerLiteral(table)
			return []string{
				"declare @pk nvarchar(max) = N''; declare @obj int = object_id(" + obj + "); " +
					"select @pk += N'alter table ' + quotename(object_schema_name(@obj)) + N'.' + quotename(object_name(@obj)) + N' drop constraint ' + quotename(name) + N';' " +
					"from sys.key_constraints where parent_object_id = @obj and type = 'PK'; exec sp_executesql @pk;",
			}, nil
		}

		return []string{"alter table " + table + " drop constraint " + b.quote(b.table+"_pkey")}, nil
	case dropIndex:
		switch {
		case b.mysql():
			return []string{"alter table " + table + " drop index " + b.quote(command.name)}, nil
		case b.dialect == SQLServer:
			return []string{"drop index " + b.quote(command.name) + " on " + table}, nil
		case b.dialect == Postgres && command.index.kind == uniqueIndex:
			return []string{"alter table " + table + " drop constraint " + b.quote(command.name)}, nil
		}

		return []string{"drop index " + b.quote(command.name)}, nil
	case dropForeign:
		if b.mysql() {
			return []string{"alter table " + table + " drop foreign key " + b.quote(command.name)}, nil
		}

		return []string{"alter table " + table + " drop constraint " + b.quote(command.name)}, nil
	case renameIndex:
		if b.mysql() {
			return []string{"alter table " + table + " rename index " + b.quote(command.name) + " to " + b.quote(command.to)}, nil
		}
		if b.dialect == SQLServer {
			return []string{"exec sp_rename " + sqlServerLiteral(table+"."+b.quote(command.name)) + ", " + sqlServerLiteral(command.to) + ", N'INDEX'"}, nil
		}

		return []string{"alter index " + b.quote(command.name) + " rename to " + b.quote(command.to)}, nil
	case addCheck:
		return []string{"alter table " + table + " add " + b.checkSQL(command)}, nil
	case dropCheck:
		if b.dialect == MySQL {
			return []string{"alter table " + table + " drop check " + b.quote(command.name)}, nil
		}

		return []string{"alter table " + table + " drop constraint " + b.quote(command.name)}, nil
	case tableComment:
		switch b.dialect {
		case Postgres:
			return []string{"comment on table " + table + " is " + b.literal(*b.comment)}, nil
		case MySQL, MariaDB:
			return []string{"alter table " + table + " comment = " + b.literal(*b.comment)}, nil
		case SQLServer:
			return []string{sqlServerCommentSQL(b.sqlTable(), "", b.comment)}, nil
		}

		return nil, nil
	}

	return nil, fmt.Errorf("db: the schema command %d has no SQL", command.kind)
}

// columnExtras returns the statements a new column needs after the one that
// adds it: its comment on PostgreSQL and SQL Server, and its starting value.
func (b *Blueprint) columnExtras(c *Column) []string {
	var statements []string
	if c.comment != nil {
		switch b.dialect {
		case Postgres:
			statements = append(statements, "comment on column "+b.quote(b.table)+"."+b.quote(c.name)+" is "+b.literal(*c.comment))
		case SQLServer:
			statements = append(statements, sqlServerCommentSQL(b.sqlTable(), c.name, c.comment))
		}
	}
	if c.autoIncrement && c.startingValue != 0 {
		value := strconv.FormatInt(c.startingValue, 10)
		switch b.dialect {
		case Postgres:
			statements = append(statements, "select setval(pg_get_serial_sequence("+b.literal(b.quote(b.table))+", "+b.literal(c.name)+"), "+value+", false)")
		case MySQL, MariaDB:
			statements = append(statements, "alter table "+b.quote(b.table)+" auto_increment = "+value)
		}
	}

	return statements
}

// changeSQL returns the statements that change a column to its new
// definition. MySQL redefines the column, and PostgreSQL and SQL Server change
// its type, nullability, and default one by one.
func (b *Blueprint) changeSQL(c *Column) ([]string, error) {
	table := b.quote(b.sqlTable())
	if b.mysql() {
		return []string{"alter table " + table + " modify " + b.columnSQL(c) + algorithmSQL(b.dialect, c.instant, c.lock)}, nil
	}
	if b.dialect == SQLServer {
		return b.sqlServerChangeSQL(c)
	}

	if c.generated() {
		return nil, fmt.Errorf("db: PostgreSQL can't change `%s` to a generated column: drop the column and add it again", c.name)
	}

	// An enum's check can't follow the type in alter column, so the check
	// that PostgreSQL named for the column is replaced instead.
	columnType := b.columnType(c)
	check := b.quote(b.table + "_" + c.name + "_check")
	if c.kind == enumColumn {
		columnType = "varchar(255)"
	}

	alter := "alter column " + b.quote(c.name) + " "
	kind := "type " + columnType + b.collate(c)
	if c.using != "" {
		kind += " using " + c.using
	}
	changes := []string{alter + kind, "drop constraint if exists " + check}
	if c.kind == enumColumn {
		changes = append(changes, "add constraint "+check+" "+b.enumCheck(c))
	}
	if c.nullable {
		changes = append(changes, alter+"drop not null")
	} else {
		changes = append(changes, alter+"set not null")
	}
	if value, ok := b.defaultSQL(c); ok {
		changes = append(changes, alter+"set default "+value)
	} else if !c.autoIncrement {
		changes = append(changes, alter+"drop default")
	}

	comment := "NULL"
	if c.comment != nil {
		comment = b.literal(*c.comment)
	}

	return []string{
		"alter table " + table + " " + strings.Join(changes, ", "),
		"comment on column " + table + "." + b.quote(c.name) + " is " + comment,
	}, nil
}

func (b *Blueprint) indexSQL(index *Index) ([]string, error) {
	table, name, columns := b.quote(b.table), b.quote(index.name), quoteAll(b.dialect, index.columns)

	if b.mysql() {
		var kind string
		switch index.kind {
		case primaryIndex:
			kind = "primary key"
		case uniqueIndex:
			kind = "unique " + name
		case plainIndex:
			kind = "index " + name
		case fullTextIndex:
			kind = "fulltext " + name
		case spatialIndex:
			kind = "spatial index " + name
		case vectorIndex:
			kind = "vector index " + name
		}
		sql := "alter table " + table + " add " + kind + " " + b.algorithm(index) + "(" + columns + ")"
		if index.kind == vectorIndex {
			sql += " distance=cosine"
		}
		sql += algorithmSQL(b.dialect, false, index.lock)

		return []string{sql}, nil
	}

	if index.kind == primaryIndex {
		return []string{"alter table " + table + " add primary key (" + columns + ")"}, nil
	}

	if b.dialect == SQLite {
		create := "create index "
		if index.kind == uniqueIndex {
			create = "create unique index "
		}

		return []string{create + name + " on " + table + " (" + columns + ")"}, nil
	}
	if b.dialect == SQLServer {
		switch index.kind {
		case plainIndex:
			return []string{"create index " + name + " on " + table + " (" + columns + ")"}, nil
		case spatialIndex:
			return []string{"create spatial index " + name + " on " + table + " (" + columns + ")"}, nil
		case uniqueIndex:
			sql := "create unique index " + name + " on " + table + " (" + columns + ")"
			if filter := b.sqlServerUniqueFilter(index.columns); filter != "" {
				sql += " where " + filter
			}
			return []string{sql}, nil
		}
	}

	concurrently := ""
	if index.online {
		concurrently = "concurrently "
	}
	using := ""
	if index.algorithm != "" {
		using = " using " + index.algorithm
	}
	switch index.kind {
	case plainIndex:
		return []string{"create index " + concurrently + name + " on " + table + using + " (" + columns + ")"}, nil
	case spatialIndex:
		return []string{"create index " + concurrently + name + " on " + table + " using gist (" + columns + ")"}, nil
	case vectorIndex:
		return []string{"create index " + concurrently + name + " on " + table + " using hnsw (" + columns + " vector_cosine_ops)"}, nil
	case fullTextIndex:
		language, err := searchLanguage(index.language)
		if err != nil {
			return nil, err
		}
		vector := tsvector(b.dialect, language, index.columns)

		return []string{"create index " + concurrently + name + " on " + table + " using gin ((" + vector + "))"}, nil
	}

	// A unique index is a constraint on PostgreSQL, so DropUnique drops the
	// constraint. Building it concurrently or with an algorithm takes an
	// index first, which the constraint then uses.
	if index.online || index.algorithm != "" {
		return []string{
			"create unique index " + concurrently + name + " on " + table + using + " (" + columns + ")",
			"alter table " + table + " add constraint " + name + " unique using index " + name,
		}, nil
	}

	return []string{"alter table " + table + " add constraint " + name + " unique (" + columns + ")"}, nil
}

// algorithm returns MySQL's using clause for an index, with a space after
// it.
func (b *Blueprint) algorithm(index *Index) string {
	if index.algorithm == "" {
		return ""
	}

	return "using " + index.algorithm + " "
}

func (b *Blueprint) foreignKeySQL(fk *ForeignKey) string {
	onDelete, onUpdate := fk.onDelete, fk.onUpdate
	if b.dialect == SQLServer {
		if onDelete == "restrict" {
			onDelete = "no action"
		}
		if onUpdate == "restrict" {
			onUpdate = "no action"
		}
	}
	sql := "constraint " + b.quote(fk.name) + " foreign key (" + quoteAll(b.dialect, fk.columns) + ") references " +
		b.quote(fk.on) + " (" + quoteAll(b.dialect, fk.references) + ")"
	if onDelete != "" {
		sql += " on delete " + onDelete
	}
	if onUpdate != "" {
		sql += " on update " + onUpdate
	}
	if fk.deferrable && !b.mysql() && b.dialect != SQLServer {
		sql += " deferrable"
	}

	return sql
}

func (b *Blueprint) checkSQL(command *schemaCommand) string {
	return "constraint " + b.quote(command.name) + " check (" + command.condition + ")"
}

// columnSQL returns a column's definition: its name, type, and modifiers.
func (b *Blueprint) columnSQL(c *Column) string {
	sql := b.quote(c.name) + " " + b.columnType(c)

	defaultValue, hasDefault := b.defaultSQL(c)
	if c.generated() {
		hasDefault = false
	}

	switch b.dialect {
	case Postgres:
		sql += b.collate(c) + nullability(c, true)
		if hasDefault {
			sql += " default " + defaultValue
		}
		sql += b.generatedSQL(c)
		if c.autoIncrement && c.kind.isInteger() && !c.change && b.primaryKey() == nil {
			sql += " primary key"
		}
	case MySQL, MariaDB:
		if c.unsigned && (c.kind.isInteger() || c.kind == floatColumn || c.kind == doubleColumn || c.kind == decimalColumn) {
			sql += " unsigned"
		}
		if c.charset != "" {
			sql += " character set " + c.charset
		}
		sql += b.collate(c) + b.generatedSQL(c) + nullability(c, !c.generated())
		if hasDefault {
			sql += " default " + defaultValue
		}
		if c.useCurrentOnUpdate {
			sql += " on update " + b.currentTimestamp(c)
		}
		if c.invisible {
			sql += " invisible"
		}
		if c.autoIncrement && c.kind.isInteger() {
			if b.primaryKey() != nil || c.change && !c.primary {
				sql += " auto_increment"
			} else {
				sql += " auto_increment primary key"
			}
		}
		if c.comment != nil {
			sql += " comment " + b.literal(*c.comment)
		}
		if c.after != "" {
			sql += " after " + b.quote(c.after)
		}
		if c.first {
			sql += " first"
		}
	case SQLite:
		if c.autoIncrement && c.kind.isInteger() {
			sql += " primary key autoincrement"
		}
		sql += nullability(c, !c.generated())
		if hasDefault {
			sql += " default " + defaultValue
		}
		sql += b.collate(c) + b.generatedSQL(c)
	case SQLServer:
		if c.generated() {
			return b.quote(c.name) + b.generatedSQL(c)
		}
		sql += b.collate(c)
		if c.autoIncrement && c.kind.isInteger() && !c.change {
			if c.startingValue != 0 {
				sql += fmt.Sprintf(" identity(%d, 1)", c.startingValue)
			} else {
				sql += " identity"
			}
			if b.primaryKey() == nil {
				sql += " constraint " + b.quote(b.table+"_pkey") + " primary key"
			}
		}
		sql += nullability(c, true)
		if hasDefault {
			sql += " default " + defaultValue
		}
		if c.kind == enumColumn {
			sql += " constraint " + b.quote(b.table+"_"+c.name+"_check") + " " + b.enumCheck(c)
		}
	}

	return sql
}

func nullability(c *Column, required bool) string {
	switch {
	case c.nullable:
		return " null"
	case required:
		return " not null"
	}

	return ""
}

func (b *Blueprint) collate(c *Column) string {
	switch {
	case c.collation == "":
		return ""
	case b.dialect == Postgres:
		return " collate " + b.quote(c.collation)
	case b.dialect == SQLServer:
		return " collate " + c.collation
	}

	return " collate " + b.literal(c.collation)
}

func (b *Blueprint) generatedSQL(c *Column) string {
	prefix := " as ("
	if b.dialect == Postgres {
		prefix = " generated always as ("
	}
	switch {
	case c.storedAs != "" && b.dialect == SQLServer:
		return prefix + c.storedAs + ") persisted"
	case c.storedAs != "":
		return prefix + c.storedAs + ") stored"
	case c.virtualAs != "" && b.dialect == Postgres:
		return prefix + c.virtualAs + ") virtual"
	case c.virtualAs != "":
		return prefix + c.virtualAs + ")"
	}

	return ""
}

// defaultSQL returns the SQL of a column's default, and whether it has one.
func (b *Blueprint) defaultSQL(c *Column) (string, bool) {
	if c.defaultValue == nil && c.useCurrent {
		current := b.currentDefault(c)
		return current, current != ""
	}

	var sql string
	switch value := c.defaultValue.(type) {
	case nil:
		return "", false
	case Expr:
		return value.SQL, true
	case bool:
		if b.dialect == SQLServer {
			sql = "0"
			if value {
				sql = "1"
			}
		} else {
			sql = "'0'"
			if value {
				sql = "'1'"
			}
		}
	case string:
		sql = b.literal(value)
	default:
		sql = b.literal(fmt.Sprint(value))
	}

	// MySQL accepts a default for text, binary, and JSON columns only as an
	// expression.
	if b.mysql() && c.kind >= tinyTextColumn && c.kind <= jsonbColumn && c.kind != enumColumn || b.mysql() && c.kind == binaryColumn {
		sql = "(" + sql + ")"
	}

	return sql, true
}

// currentDefault returns the default that UseCurrent gives a column: the
// current date, time, or year.
func (b *Blueprint) currentDefault(c *Column) string {
	switch c.kind {
	case dateColumn:
		if b.mysql() {
			return "(CURDATE())"
		}
		if b.dialect == SQLServer {
			return "cast(sysutcdatetime() as date)"
		}

		return "CURRENT_DATE"
	case yearColumn:
		switch b.dialect {
		case Postgres:
			return "EXTRACT(YEAR FROM CURRENT_DATE)"
		case SQLite:
			return "(CAST(strftime('%Y', 'now') AS INTEGER))"
		case SQLServer:
			return "year(sysutcdatetime())"
		}

		return "(YEAR(CURDATE()))"
	case dateTimeColumn, timestampColumn:
		return b.currentTimestamp(c)
	}

	return ""
}

func (b *Blueprint) currentTimestamp(c *Column) string {
	if b.dialect == SQLServer {
		return "sysutcdatetime()"
	}
	if b.mysql() && c.precision > 0 {
		return "CURRENT_TIMESTAMP(" + strconv.Itoa(c.precision) + ")"
	}

	return "CURRENT_TIMESTAMP"
}

// columnType returns the column's type on the blueprint's database.
func (b *Blueprint) columnType(c *Column) string {
	pg, sqlite, mysql, sqlserver := b.dialect == Postgres, b.dialect == SQLite, b.mysql(), b.dialect == SQLServer
	serial := c.autoIncrement && !c.change

	switch c.kind {
	case integerColumn, mediumIntegerColumn:
		switch {
		case pg && serial:
			return "serial"
		case pg, sqlite:
			return "integer"
		case c.kind == mediumIntegerColumn && mysql:
			return "mediumint"
		}

		return "int"
	case bigIntegerColumn:
		switch {
		case pg && serial:
			return "bigserial"
		case sqlite:
			return "integer"
		}

		return "bigint"
	case smallIntegerColumn, tinyIntegerColumn:
		switch {
		case pg && serial:
			return "smallserial"
		case pg:
			return "smallint"
		case sqlite:
			return "integer"
		case sqlserver && c.kind == tinyIntegerColumn:
			if c.unsigned {
				return "tinyint"
			}
			return "smallint"
		case c.kind == tinyIntegerColumn:
			return "tinyint"
		}

		return "smallint"
	case floatColumn:
		if sqlite {
			return "float"
		}

		return "float(" + strconv.Itoa(c.precision) + ")"
	case doubleColumn:
		if pg {
			return "double precision"
		}
		if sqlserver {
			return "float"
		}

		return "double"
	case decimalColumn:
		if sqlite {
			return "numeric"
		}

		return fmt.Sprintf("decimal(%d, %d)", c.total, c.places)
	case booleanColumn:
		if pg {
			return "boolean"
		}
		if sqlserver {
			return "bit"
		}

		return "tinyint(1)"
	case charColumn:
		if sqlite {
			return "varchar"
		}
		if sqlserver {
			return "nchar(" + strconv.Itoa(c.length) + ")"
		}

		return "char(" + strconv.Itoa(c.length) + ")"
	case stringColumn:
		if sqlite {
			return "varchar"
		}
		if sqlserver {
			return "nvarchar(" + strconv.Itoa(c.length) + ")"
		}

		return "varchar(" + strconv.Itoa(c.length) + ")"
	case tinyTextColumn:
		switch {
		case pg:
			return "varchar(255)"
		case mysql:
			return "tinytext"
		case sqlserver:
			return "nvarchar(255)"
		}

		return "text"
	case textColumn:
		if sqlserver {
			return "nvarchar(max)"
		}

		return "text"
	case mediumTextColumn:
		if mysql {
			return "mediumtext"
		}
		if sqlserver {
			return "nvarchar(max)"
		}

		return "text"
	case longTextColumn:
		if mysql {
			return "longtext"
		}
		if sqlserver {
			return "nvarchar(max)"
		}

		return "text"
	case enumColumn:
		switch {
		case mysql:
			return "enum(" + b.enumValues(c) + ")"
		case pg:
			return "varchar(255) " + b.enumCheck(c)
		case sqlserver:
			return "nvarchar(255)"
		}

		return "varchar " + b.enumCheck(c)
	case jsonColumn:
		if sqlite {
			return "text"
		}
		if sqlserver {
			return "nvarchar(max)"
		}

		return "json"
	case jsonbColumn:
		switch {
		case pg:
			return "jsonb"
		case sqlite:
			return "text"
		case sqlserver:
			return "nvarchar(max)"
		}

		return "json"
	case dateColumn:
		return "date"
	case timeColumn, timeTZColumn:
		switch {
		case pg && c.kind == timeTZColumn:
			return "time(" + strconv.Itoa(c.precision) + ") with time zone"
		case pg:
			return "time(" + strconv.Itoa(c.precision) + ") without time zone"
		case (mysql || sqlserver) && c.precision > 0:
			return "time(" + strconv.Itoa(c.precision) + ")"
		}

		return "time"
	case dateTimeColumn, timestampColumn:
		switch {
		case pg:
			return "timestamp(" + strconv.Itoa(c.precision) + ") without time zone"
		case sqlite:
			return "datetime"
		case sqlserver:
			return "datetime2(" + strconv.Itoa(c.precision) + ")"
		case c.precision > 0:
			return "datetime(" + strconv.Itoa(c.precision) + ")"
		}

		return "datetime"
	case yearColumn:
		if mysql {
			return "year"
		}
		if sqlserver {
			return "int"
		}

		return "integer"
	case binaryColumn:
		switch {
		case pg:
			return "bytea"
		case (mysql || sqlserver) && c.length > 0 && c.fixed:
			return "binary(" + strconv.Itoa(c.length) + ")"
		case (mysql || sqlserver) && c.length > 0:
			return "varbinary(" + strconv.Itoa(c.length) + ")"
		case sqlserver:
			return "varbinary(max)"
		}

		return "blob"
	case uuidColumn:
		switch {
		case pg:
			return "uuid"
		case mysql, sqlserver:
			return "char(36)"
		}

		return "varchar"
	case ipAddressColumn:
		switch {
		case pg:
			return "inet"
		case mysql:
			return "varchar(45)"
		case sqlserver:
			return "nvarchar(45)"
		}

		return "varchar"
	case setColumn:
		return "set(" + b.enumValues(c) + ")"
	case geometryColumn:
		return "geometry"
	case geographyColumn:
		switch {
		case pg:
			return "geography(geometry, 4326)"
		case b.dialect == MariaDB:
			return "geometry ref_system_id=4326"
		case mysql:
			return "geometry srid 4326"
		}

		return "geometry"
	case vectorColumn:
		return "vector(" + strconv.Itoa(c.length) + ")"
	case macAddressColumn:
		switch {
		case pg:
			return "macaddr"
		case mysql:
			return "varchar(17)"
		case sqlserver:
			return "nvarchar(17)"
		}

		return "varchar"
	}

	return ""
}

func (b *Blueprint) enumValues(c *Column) string {
	values := make([]string, len(c.values))
	for i, value := range c.values {
		values[i] = b.literal(value)
	}

	return strings.Join(values, ", ")
}

func (b *Blueprint) enumCheck(c *Column) string {
	return "check (" + b.quote(c.name) + " in (" + b.enumValues(c) + "))"
}

// literal returns text as a quoted SQL string. MySQL reads a backslash in a
// string as an escape, so it gets one too.
func (b *Blueprint) literal(text string) string {
	if b.dialect == SQLServer {
		return sqlServerLiteral(text)
	}
	if b.mysql() {
		text = strings.ReplaceAll(text, `\`, `\\`)
	}

	return "'" + strings.ReplaceAll(text, "'", "''") + "'"
}

func sqlServerLiteral(text string) string {
	return "N'" + strings.ReplaceAll(text, "'", "''") + "'"
}

func sqlServerSplitTable(table string) (schemaName, tableName string) {
	if s, t, ok := strings.Cut(table, "."); ok {
		return s, t
	}

	return "", table
}

func sqlServerCommentSQL(table, column string, comment *string) string {
	schemaName, tableName := sqlServerSplitTable(table)
	quotedTable := SQLServer.Quote(table)
	schemaExpr := "schema_name()"
	if schemaName != "" {
		schemaExpr = sqlServerLiteral(schemaName)
	}

	var sb strings.Builder
	sb.WriteString("declare @obj int = object_id(")
	sb.WriteString(sqlServerLiteral(quotedTable))
	sb.WriteString("); declare @scm sysname = ")
	sb.WriteString(schemaExpr)
	sb.WriteString("; ")

	minorExpr := "0"
	level2Check := ""
	level2Proc := ""
	if column != "" {
		colLit := sqlServerLiteral(column)
		minorExpr = "columnproperty(@obj, " + colLit + ", 'ColumnId')"
		level2Check = ""
		level2Proc = ", @level2type = N'COLUMN', @level2name = " + colLit
	}
	_ = level2Check

	existsCond := "exists (select 1 from sys.extended_properties where major_id = @obj and minor_id = " + minorExpr + " and name = N'MS_Description')"
	baseArgs := "@name = N'MS_Description', @level0type = N'SCHEMA', @level0name = @scm, @level1type = N'TABLE', @level1name = " + sqlServerLiteral(tableName) + level2Proc

	if comment == nil {
		sb.WriteString("if ")
		sb.WriteString(existsCond)
		sb.WriteString(" exec sys.sp_dropextendedproperty ")
		sb.WriteString(baseArgs)
		sb.WriteByte(';')
		return sb.String()
	}

	valLit := sqlServerLiteral(*comment)
	sb.WriteString("if ")
	sb.WriteString(existsCond)
	sb.WriteString(" exec sys.sp_updateextendedproperty @value = ")
	sb.WriteString(valLit)
	sb.WriteString(", ")
	sb.WriteString(baseArgs)
	sb.WriteString(" else exec sys.sp_addextendedproperty @value = ")
	sb.WriteString(valLit)
	sb.WriteString(", ")
	sb.WriteString(baseArgs)
	sb.WriteByte(';')

	return sb.String()
}

func (b *Blueprint) sqlServerChangeSQL(c *Column) ([]string, error) {
	if c.generated() {
		return nil, fmt.Errorf("db: SQL Server can't change `%s` to a generated column: drop the column and add it again", c.name)
	}
	table := b.quote(b.sqlTable())
	tableLit := sqlServerLiteral(table)
	colLit := sqlServerLiteral(c.name)
	checkName := b.table + "_" + c.name + "_check"

	var stmts []string
	stmts = append(stmts,
		"declare @df nvarchar(max) = N''; declare @obj int = object_id("+tableLit+"); "+
			"select @df += N'alter table ' + quotename(object_schema_name(@obj)) + N'.' + quotename(object_name(@obj)) + N' drop constraint ' + quotename(name) + N';' "+
			"from sys.default_constraints where parent_object_id = @obj and parent_column_id = columnproperty(@obj, "+colLit+", 'ColumnId'); "+
			"select @df += N'alter table ' + quotename(object_schema_name(@obj)) + N'.' + quotename(object_name(@obj)) + N' drop constraint ' + quotename(name) + N';' "+
			"from sys.check_constraints where parent_object_id = @obj and name = "+sqlServerLiteral(checkName)+"; "+
			"exec sp_executesql @df;",
	)
	stmts = append(stmts,
		"alter table "+table+" alter column "+b.quote(c.name)+" "+b.columnType(c)+b.collate(c)+nullability(c, true),
	)
	if c.kind == enumColumn {
		stmts = append(stmts, "alter table "+table+" add constraint "+b.quote(checkName)+" "+b.enumCheck(c))
	}
	if value, ok := b.defaultSQL(c); ok {
		stmts = append(stmts, "alter table "+table+" add default "+value+" for "+b.quote(c.name))
	}
	stmts = append(stmts, sqlServerCommentSQL(b.sqlTable(), c.name, c.comment))

	return stmts, nil
}

func (b *Blueprint) sqlServerDropColumn(columns []string) []string {
	table := b.quote(b.sqlTable())
	tableLit := sqlServerLiteral(table)
	colLits := make([]string, len(columns))
	for i, col := range columns {
		colLits[i] = sqlServerLiteral(col)
	}
	inList := strings.Join(colLits, ", ")

	cleanup := "declare @sql nvarchar(max) = N''; declare @obj int = object_id(" + tableLit + "); " +
		"select @sql += N'alter table ' + quotename(object_schema_name(@obj)) + N'.' + quotename(object_name(@obj)) + N' drop constraint ' + quotename(d.name) + N';' " +
		"from sys.default_constraints d join sys.columns c on c.object_id = d.parent_object_id and c.column_id = d.parent_column_id " +
		"where d.parent_object_id = @obj and c.name in (" + inList + "); " +
		"select @sql += N'alter table ' + quotename(object_schema_name(@obj)) + N'.' + quotename(object_name(@obj)) + N' drop constraint ' + quotename(cc.name) + N';' " +
		"from sys.check_constraints cc where cc.parent_object_id = @obj and (" +
		"exists (select 1 from sys.columns c where c.object_id = @obj and c.column_id = cc.parent_column_id and c.name in (" + inList + ")) or " +
		"exists (select 1 from sys.sql_expression_dependencies dep join sys.columns c on c.object_id = dep.referenced_id and c.column_id = dep.referenced_minor_id where dep.referencing_id = cc.object_id and dep.referenced_id = @obj and c.name in (" + inList + "))" +
		"); " +
		"select @sql += case when i.is_unique_constraint = 1 " +
		"then N'alter table ' + quotename(object_schema_name(@obj)) + N'.' + quotename(object_name(@obj)) + N' drop constraint ' + quotename(i.name) + N';' " +
		"else N'drop index ' + quotename(i.name) + N' on ' + quotename(object_schema_name(@obj)) + N'.' + quotename(object_name(@obj)) + N';' end " +
		"from sys.indexes i join sys.index_columns ic on ic.object_id = i.object_id and ic.index_id = i.index_id " +
		"join sys.columns c on c.object_id = ic.object_id and c.column_id = ic.column_id " +
		"where i.object_id = @obj and i.is_primary_key = 0 and c.name in (" + inList + ") group by i.name, i.is_unique_constraint; " +
		"exec sp_executesql @sql;"

	return []string{
		cleanup,
		"alter table " + table + " drop column " + quoteAll(SQLServer, columns),
	}
}

func (b *Blueprint) sqlServerUniqueFilter(columns []string) string {
	var preds []string
	for _, col := range columns {
		if b.isNullableColumn(col) {
			preds = append(preds, b.quote(col)+" is not null")
		}
	}

	return strings.Join(preds, " and ")
}

func (b *Blueprint) isNullableColumn(name string) bool {
	for _, cmd := range b.commands {
		if (cmd.kind == addColumn || cmd.kind == changeColumn) && cmd.column != nil && cmd.column.name == name {
			return cmd.column.nullable
		}
	}

	return false
}
