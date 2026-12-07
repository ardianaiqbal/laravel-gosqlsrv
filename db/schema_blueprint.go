package db

import (
	"fmt"
	"strings"

	"go.laravel.com/str"
)

// Blueprint describes a table created by [SchemaBuilder.Create] or the schema
// changes applied by [SchemaBuilder.Alter]. Methods on Blueprint add columns,
// indexes, check constraints, and foreign keys, or drop and rename existing
// ones:
//
//	err := conn.Schema().Create(ctx, "posts", func(table *db.Blueprint) {
//		table.ID()
//		table.ForeignID("user_id").Constrained().CascadeOnDelete()
//		table.String("title")
//		table.Text("body").Nullable()
//		table.Timestamps()
//	})
//
// Columns are NOT NULL by default unless marked with [Column.Nullable].
type Blueprint struct {
	table    string
	dialect  Dialect
	creating bool
	commands []*schemaCommand
	// timePrecision is the fractional digits of seconds that the
	// connection's time columns keep unless a column says otherwise.
	timePrecision int

	temporary                  bool
	engine, charset, collation string
	comment                    *string

	err error
}

// A schemaCommand is one change a blueprint makes, in the order it was
// described. Each kind uses the fields it needs.
type schemaCommand struct {
	kind    commandKind
	column  *Column
	index   *Index
	foreign *ForeignKey
	// columns are the columns dropColumn drops.
	columns []string
	// name is the index, foreign key, or check a drop names, a new check's
	// name, or what a rename renames, and to is its new name.
	name, to string
	// condition is a new check's SQL.
	condition string
	// instant and lock are how MySQL and MariaDB may drop columns, as
	// [DroppedColumns] sets them.
	instant bool
	lock    TableLock
}

type commandKind int

const (
	addColumn commandKind = iota
	changeColumn
	renameColumn
	dropColumn
	addIndex
	addForeign
	dropPrimary
	dropIndex
	dropForeign
	renameIndex
	tableComment
	addCheck
	dropCheck
)

func (b *Blueprint) add(command *schemaCommand) {
	b.commands = append(b.commands, command)
}

func (b *Blueprint) fail(err error) {
	if b.err == nil {
		b.err = err
	}
}

// Temporary creates a temporary table visible only to the current database
// session and dropped automatically when the session closes.
func (b *Blueprint) Temporary() {
	b.temporary = true
}

// Engine sets the table's storage engine on MySQL and MariaDB, such as
// "InnoDB". Other dialects ignore it.
func (b *Blueprint) Engine(engine string) {
	b.engine = engine
}

// Charset sets the table's default character set on MySQL and MariaDB. Other
// dialects ignore it.
func (b *Blueprint) Charset(charset string) {
	b.charset = charset
}

// Collation sets the table's default collation on MySQL and MariaDB. Other
// dialects ignore it.
func (b *Blueprint) Collation(collation string) {
	b.collation = collation
}

// Comment sets a comment on the table on PostgreSQL, MySQL, and MariaDB.
// SQLite ignores it.
func (b *Blueprint) Comment(comment string) {
	b.comment = &comment
	if !b.creating {
		b.add(&schemaCommand{kind: tableComment})
	}
}

func (b *Blueprint) column(kind columnKind, name string) *Column {
	c := &Column{blueprint: b, kind: kind, name: name}
	switch kind {
	case timeColumn, timeTZColumn, dateTimeColumn, timestampColumn:
		c.precision = b.timePrecision
	}
	b.add(&schemaCommand{kind: addColumn, column: c})

	return c
}

// ID adds an auto-incrementing big integer primary key named id.
func (b *Blueprint) ID() *Column {
	return b.BigIncrements("id")
}

// Increments adds an auto-incrementing integer primary key.
func (b *Blueprint) Increments(name string) *Column {
	return b.Integer(name).Unsigned().AutoIncrement()
}

// BigIncrements adds an auto-incrementing big integer primary key.
func (b *Blueprint) BigIncrements(name string) *Column {
	return b.BigInteger(name).Unsigned().AutoIncrement()
}

// MediumIncrements adds an auto-incrementing medium integer primary key.
func (b *Blueprint) MediumIncrements(name string) *Column {
	return b.MediumInteger(name).Unsigned().AutoIncrement()
}

// SmallIncrements adds an auto-incrementing small integer primary key.
func (b *Blueprint) SmallIncrements(name string) *Column {
	return b.SmallInteger(name).Unsigned().AutoIncrement()
}

// TinyIncrements adds an auto-incrementing tiny integer primary key.
func (b *Blueprint) TinyIncrements(name string) *Column {
	return b.TinyInteger(name).Unsigned().AutoIncrement()
}

// Integer adds a 4-byte integer column.
func (b *Blueprint) Integer(name string) *Column { return b.column(integerColumn, name) }

// BigInteger adds an 8-byte integer column.
func (b *Blueprint) BigInteger(name string) *Column { return b.column(bigIntegerColumn, name) }

// MediumInteger adds a 3-byte integer column on MySQL and MariaDB, and a
// 4-byte one elsewhere.
func (b *Blueprint) MediumInteger(name string) *Column { return b.column(mediumIntegerColumn, name) }

// SmallInteger adds a 2-byte integer column.
func (b *Blueprint) SmallInteger(name string) *Column { return b.column(smallIntegerColumn, name) }

// TinyInteger adds a 1-byte integer column on MySQL and MariaDB, and a
// 2-byte one elsewhere.
func (b *Blueprint) TinyInteger(name string) *Column { return b.column(tinyIntegerColumn, name) }

// Float adds a floating-point column with 53 bits of precision by default. Call
// [Column.Precision] to override the bit precision.
func (b *Blueprint) Float(name string) *Column {
	c := b.column(floatColumn, name)
	c.precision = 53

	return c
}

// Double adds a double-precision floating-point column.
func (b *Blueprint) Double(name string) *Column { return b.column(doubleColumn, name) }

// Decimal adds an exact fixed-point decimal column with total digits and places
// digits after the decimal point.
func (b *Blueprint) Decimal(name string, total, places int) *Column {
	c := b.column(decimalColumn, name)
	c.total, c.places = total, places

	return c
}

// Boolean adds a boolean column.
func (b *Blueprint) Boolean(name string) *Column { return b.column(booleanColumn, name) }

// Char adds a fixed-length character column of 255 characters by default. Call
// [Column.Length] to override the length.
func (b *Blueprint) Char(name string) *Column {
	c := b.column(charColumn, name)
	c.length = 255

	return c
}

// String adds a variable-length string column of up to 255 characters by
// default. Call [Column.Length] to override the length.
func (b *Blueprint) String(name string) *Column {
	c := b.column(stringColumn, name)
	c.length = 255

	return c
}

// TinyText adds a text column of up to 255 bytes on MySQL and MariaDB.
func (b *Blueprint) TinyText(name string) *Column { return b.column(tinyTextColumn, name) }

// Text adds a text column. MySQL and MariaDB cap it at 64 KB; PostgreSQL and
// SQLite impose no length limit.
func (b *Blueprint) Text(name string) *Column { return b.column(textColumn, name) }

// MediumText adds a text column of up to 16 MB on MySQL and MariaDB.
func (b *Blueprint) MediumText(name string) *Column { return b.column(mediumTextColumn, name) }

// LongText adds a text column of up to 4 GB on MySQL and MariaDB.
func (b *Blueprint) LongText(name string) *Column { return b.column(longTextColumn, name) }

// Enum adds a text column constrained to the listed values. Passing no values
// causes the schema operation to return an error.
func (b *Blueprint) Enum(name string, values ...string) *Column {
	if len(values) == 0 {
		b.fail(fmt.Errorf("db: the enum column `%s` needs at least one value", name))
	}
	c := b.column(enumColumn, name)
	c.values = values

	return c
}

// JSON adds a JSON column, stored as text on SQLite.
func (b *Blueprint) JSON(name string) *Column { return b.column(jsonColumn, name) }

// JSONB adds a binary JSON (jsonb) column on PostgreSQL and a JSON column on
// other dialects.
func (b *Blueprint) JSONB(name string) *Column { return b.column(jsonbColumn, name) }

// Date adds a calendar date column.
func (b *Blueprint) Date(name string) *Column { return b.column(dateColumn, name) }

// Time adds a time-of-day column.
func (b *Blueprint) Time(name string) *Column { return b.column(timeColumn, name) }

// TimeTZ adds a time-of-day column with time zone support on PostgreSQL.
func (b *Blueprint) TimeTZ(name string) *Column { return b.column(timeTZColumn, name) }

// DateTime adds a wall-clock date and time column without a time zone, such as
// a local appointment at 9:00. For an instant in time, use
// [Blueprint.Timestamp].
func (b *Blueprint) DateTime(name string) *Column { return b.column(dateTimeColumn, name) }

// Timestamp adds a timestamp column for storing instants in time such as
// [time.Time]. It inherits the connection's [Config.TimePrecision]
// (microseconds by default) unless overridden with [Column.Precision].
//
// Timestamp maps to `timestamp without time zone` on PostgreSQL and `datetime`
// on MySQL, MariaDB, and SQLite, avoiding MySQL's 2038 limit and session time
// zone conversions. Laravel stores and reads all timestamps in UTC.
func (b *Blueprint) Timestamp(name string) *Column { return b.column(timestampColumn, name) }

// Year adds a four-digit year column.
func (b *Blueprint) Year(name string) *Column { return b.column(yearColumn, name) }

// Binary adds a column for raw binary data.
func (b *Blueprint) Binary(name string) *Column { return b.column(binaryColumn, name) }

// After places every column added inside add sequentially after column on MySQL
// and MariaDB. Other dialects append the columns at the end of the table:
//
//	table.After("password", func(table *db.Blueprint) {
//		table.String("address_line1")
//		table.String("address_line2").Nullable()
//		table.String("city")
//	})
func (b *Blueprint) After(column string, add func(table *Blueprint)) {
	start := len(b.commands)
	add(b)
	for _, command := range b.commands[start:] {
		if command.kind != addColumn {
			continue
		}
		if command.column.after == "" && !command.column.first {
			command.column.after = column
		}
		column = command.column.name
	}
}

// UUID adds a column for a UUID.
func (b *Blueprint) UUID(name string) *Column { return b.column(uuidColumn, name) }

// ULID adds a column for a ULID.
func (b *Blueprint) ULID(name string) *Column {
	c := b.column(charColumn, name)
	c.length = 26

	return c
}

// IPAddress adds a column for an IPv4 or IPv6 address.
func (b *Blueprint) IPAddress(name string) *Column { return b.column(ipAddressColumn, name) }

// MACAddress adds a column for a MAC address.
func (b *Blueprint) MACAddress(name string) *Column { return b.column(macAddressColumn, name) }

// Set adds a MySQL or MariaDB SET column that can hold any combination of
// values. Calling Set on PostgreSQL or SQLite, or passing no values, causes the
// schema operation to return an error.
func (b *Blueprint) Set(name string, values ...string) *Column {
	if !b.mysql() {
		b.fail(fmt.Errorf("db: the set column `%s` runs on MySQL and MariaDB, not %s: use a JSON column", name, b.dialect))
	}
	if len(values) == 0 {
		b.fail(fmt.Errorf("db: the set column `%s` needs at least one value", name))
	}
	c := b.column(setColumn, name)
	c.values = values

	return c
}

// Vector adds an embedding column with the given number of dimensions for use
// with [Vector] and [Query.WhereVectorSimilarTo]. Vector columns require
// PostgreSQL with pgvector (see [SchemaBuilder.EnsureVectorExtension]) or
// MariaDB 11.7 or later, and fail on other dialects or when dimensions is less
// than 1. Calling [Column.Index] on a vector column creates a
// [Blueprint.VectorIndex].
func (b *Blueprint) Vector(name string, dimensions int) *Column {
	if b.dialect != Postgres && b.dialect != MariaDB {
		b.fail(fmt.Errorf("db: the vector column `%s` can't be created: %w", name, vectorError(b.dialect)))
	}
	if dimensions < 1 {
		b.fail(fmt.Errorf("db: the vector column `%s` needs at least one dimension", name))
	}
	c := b.column(vectorColumn, name)
	c.length = dimensions

	return c
}

// Geometry adds a spatial geometry column. On PostgreSQL, this requires the
// PostGIS extension.
func (b *Blueprint) Geometry(name string) *Column { return b.column(geometryColumn, name) }

// Geography adds a spatial geography column using WGS 84 GPS coordinates
// (SRID 4326). On PostgreSQL, this requires the PostGIS extension.
func (b *Blueprint) Geography(name string) *Column { return b.column(geographyColumn, name) }

// Morphs adds {name}_type (string) and {name}_id (unsigned big integer) columns
// along with a composite index on both for polymorphic relationships:
//
//	table.Morphs("commentable")
func (b *Blueprint) Morphs(name string) { b.morphs(name, b.ForeignID, false) }

// NullableMorphs adds nullable {name}_type and {name}_id columns and their
// composite index, matching [Blueprint.Morphs].
func (b *Blueprint) NullableMorphs(name string) { b.morphs(name, b.ForeignID, true) }

// UUIDMorphs adds {name}_type and {name}_id (UUID) columns and their composite
// index, matching [Blueprint.Morphs].
func (b *Blueprint) UUIDMorphs(name string) { b.morphs(name, b.UUID, false) }

// NullableUUIDMorphs adds nullable {name}_type and {name}_id (UUID) columns and
// their composite index, matching [Blueprint.UUIDMorphs].
func (b *Blueprint) NullableUUIDMorphs(name string) { b.morphs(name, b.UUID, true) }

// ULIDMorphs adds {name}_type and {name}_id (ULID) columns and their composite
// index, matching [Blueprint.Morphs].
func (b *Blueprint) ULIDMorphs(name string) { b.morphs(name, b.ULID, false) }

// NullableULIDMorphs adds nullable {name}_type and {name}_id (ULID) columns and
// their composite index, matching [Blueprint.ULIDMorphs].
func (b *Blueprint) NullableULIDMorphs(name string) { b.morphs(name, b.ULID, true) }

func (b *Blueprint) morphs(name string, key func(name string) *Column, nullable bool) {
	kind, id := b.String(name+"_type"), key(name+"_id")
	if nullable {
		kind.Nullable()
		id.Nullable()
	}
	b.Index(name+"_type", name+"_id")
}

// ForeignID adds an unsigned big integer column for another table's ID,
// ready for [Column.Constrained]:
//
//	table.ForeignID("user_id").Constrained().CascadeOnDelete()
func (b *Blueprint) ForeignID(name string) *Column {
	return b.BigInteger(name).Unsigned()
}

// ForeignUUID adds a UUID column for another table's key.
func (b *Blueprint) ForeignUUID(name string) *Column { return b.UUID(name) }

// ForeignULID adds a ULID column for another table's key.
func (b *Blueprint) ForeignULID(name string) *Column { return b.ULID(name) }

// Timestamps adds nullable created_at and updated_at timestamps.
func (b *Blueprint) Timestamps() {
	b.Timestamp("created_at").Nullable()
	b.Timestamp("updated_at").Nullable()
}

// SoftDeletes adds a nullable deleted_at timestamp.
func (b *Blueprint) SoftDeletes() {
	b.Timestamp("deleted_at").Nullable()
}

// RememberToken adds a nullable remember_token of 100 characters.
func (b *Blueprint) RememberToken() {
	b.String("remember_token").Length(100).Nullable()
}

// Primary defines the table's primary key across columns.
func (b *Blueprint) Primary(columns ...string) *Index {
	return b.index(primaryIndex, columns)
}

// Unique adds a unique index across columns so duplicate values are rejected.
func (b *Blueprint) Unique(columns ...string) *Index {
	return b.index(uniqueIndex, columns)
}

// Index adds a non-unique index across columns.
func (b *Blueprint) Index(columns ...string) *Index {
	return b.index(plainIndex, columns)
}

// FullText adds a full-text index across columns for [FullText] searches on
// PostgreSQL, MySQL, and MariaDB. Calling FullText on SQLite causes the schema
// operation to return an error.
func (b *Blueprint) FullText(columns ...string) *Index {
	if b.dialect == SQLite || b.dialect == SQLServer {
		b.fail(fmt.Errorf("db: the full-text index on `%s` can't be created: full-text indexes run on PostgreSQL, MySQL, and MariaDB, not %s", b.table, databaseName(b.dialect)))
	}

	return b.index(fullTextIndex, columns)
}

// SpatialIndex adds a spatial index on a [Blueprint.Geometry] or
// [Blueprint.Geography] column on PostgreSQL, MySQL, and MariaDB. MySQL and
// MariaDB require the indexed column to be NOT NULL, and SQLite returns an
// error.
func (b *Blueprint) SpatialIndex(columns ...string) *Index {
	if b.dialect == SQLite {
		b.fail(fmt.Errorf("db: the spatial index on `%s` can't be created: spatial indexes don't run on SQLite", b.table))
	}

	return b.index(spatialIndex, columns)
}

// VectorIndex adds a cosine-distance index on a [Blueprint.Vector] column to
// accelerate [Query.WhereVectorSimilarTo] and [Query.OrderByVectorDistance].
// MariaDB allows at most one vector index per table and requires the column to
// be NOT NULL. Calling VectorIndex on MySQL or SQLite returns an error.
func (b *Blueprint) VectorIndex(column string) *Index {
	if b.dialect != Postgres && b.dialect != MariaDB {
		b.fail(fmt.Errorf("db: the vector index on `%s` can't be created: %w", b.table, vectorError(b.dialect)))
	}

	return b.index(vectorIndex, []string{column})
}

// Check adds a named SQL check constraint that every inserted or updated row
// must satisfy:
//
//	table.Check("products_price_check", "price >= 0")
//
// Write literal values directly into condition rather than using ?
// placeholders.
func (b *Blueprint) Check(name, condition string) {
	b.add(&schemaCommand{kind: addCheck, name: name, condition: condition})
}

func (b *Blueprint) index(kind indexKind, columns []string) *Index {
	if len(columns) == 0 {
		b.fail(fmt.Errorf("db: an index on `%s` needs at least one column", b.table))
	}
	index := &Index{kind: kind, columns: columns, name: indexName(b.table, kind.String(), columns)}
	b.add(&schemaCommand{kind: addIndex, index: index})

	return index
}

// indexName returns an index's conventional name, {table}_{columns}_{kind},
// such as users_email_unique.
func indexName(table, kind string, columns []string) string {
	name := strings.ToLower(table + "_" + strings.Join(columns, "_") + "_" + kind)

	return strings.NewReplacer("-", "_", ".", "_").Replace(name)
}

// Foreign adds a foreign key on the columns, which [ForeignKey.References]
// points at another table's columns:
//
//	table.Foreign("order_number").References("orders", "number")
func (b *Blueprint) Foreign(columns ...string) *ForeignKey {
	fk := &ForeignKey{columns: columns, name: indexName(b.table, "foreign", columns)}
	b.add(&schemaCommand{kind: addForeign, foreign: fk})

	return fk
}

// RenameColumn renames a column.
func (b *Blueprint) RenameColumn(from, to string) {
	b.add(&schemaCommand{kind: renameColumn, name: from, to: to})
}

// DropColumn drops the columns, and the indexes on them.
func (b *Blueprint) DropColumn(columns ...string) *DroppedColumns {
	command := &schemaCommand{kind: dropColumn, columns: columns}
	b.add(command)

	return &DroppedColumns{command}
}

// DroppedColumns represents columns scheduled for removal by
// [Blueprint.DropColumn]. Its methods configure online DDL options on MySQL and
// MariaDB so large tables stay available during migrations.
type DroppedColumns struct {
	command *schemaCommand
}

// Instant requests an instant metadata-only column drop on MySQL and MariaDB
// without rebuilding the table. If the server cannot execute the drop
// instantly, the statement fails instead of copying the table. Other dialects
// ignore Instant.
func (d *DroppedColumns) Instant() *DroppedColumns {
	d.command.instant = true

	return d
}

// Lock sets the strongest [TableLock] that MySQL and MariaDB may acquire while
// dropping the columns, matching [Column.Lock].
func (d *DroppedColumns) Lock(lock TableLock) *DroppedColumns {
	d.command.lock = lock

	return d
}

// DropTimestamps drops the columns that [Blueprint.Timestamps] adds.
func (b *Blueprint) DropTimestamps() {
	b.DropColumn("created_at", "updated_at")
}

// DropSoftDeletes drops the column that [Blueprint.SoftDeletes] adds.
func (b *Blueprint) DropSoftDeletes() {
	b.DropColumn("deleted_at")
}

// DropRememberToken drops the column that [Blueprint.RememberToken] adds.
func (b *Blueprint) DropRememberToken() {
	b.DropColumn("remember_token")
}

// DropPrimary drops the table's primary key.
func (b *Blueprint) DropPrimary() {
	b.add(&schemaCommand{kind: dropPrimary})
}

// DropUnique drops a unique index by its name, such as users_email_unique.
func (b *Blueprint) DropUnique(name string) {
	b.dropIndex(uniqueIndex, name)
}

// DropIndex drops an index by its name, such as posts_user_id_index.
func (b *Blueprint) DropIndex(name string) {
	b.dropIndex(plainIndex, name)
}

// DropFullText drops a full-text index by its name, such as
// posts_title_body_fulltext.
func (b *Blueprint) DropFullText(name string) {
	b.dropIndex(fullTextIndex, name)
}

// DropSpatialIndex drops a spatial index by its name, such as
// places_location_spatialindex.
func (b *Blueprint) DropSpatialIndex(name string) {
	b.dropIndex(spatialIndex, name)
}

// DropVectorIndex drops a vector index by its name, such as
// documents_embedding_vectorindex.
func (b *Blueprint) DropVectorIndex(name string) {
	b.dropIndex(vectorIndex, name)
}

func (b *Blueprint) dropIndex(kind indexKind, name string) {
	b.add(&schemaCommand{kind: dropIndex, name: name, index: &Index{kind: kind}})
}

// DropCheck drops a check constraint by its name.
func (b *Blueprint) DropCheck(name string) {
	b.add(&schemaCommand{kind: dropCheck, name: name})
}

// DropMorphs drops the columns that [Blueprint.Morphs] adds, and their
// index.
func (b *Blueprint) DropMorphs(name string) {
	b.DropIndex(indexName(b.table, "index", []string{name + "_type", name + "_id"}))
	b.DropColumn(name+"_type", name+"_id")
}

// RenameIndex renames an index.
func (b *Blueprint) RenameIndex(from, to string) {
	b.add(&schemaCommand{kind: renameIndex, name: from, to: to})
}

// DropForeign drops a foreign key by its name, such as
// posts_user_id_foreign.
func (b *Blueprint) DropForeign(name string) {
	b.add(&schemaCommand{kind: dropForeign, name: name})
}

// DropConstrainedForeignID drops the foreign key on a column with its
// conventional name, then the column.
func (b *Blueprint) DropConstrainedForeignID(column string) {
	b.DropForeign(indexName(b.table, "foreign", []string{column}))
	b.DropColumn(column)
}

// finish adds the indexes that column modifiers asked for, after the
// blueprint's own commands, and reports a foreign key without a table.
func (b *Blueprint) finish() error {
	var columns []*Column
	for _, command := range b.commands {
		if command.kind == addColumn || command.kind == changeColumn {
			columns = append(columns, command.column)
		}
	}
	for _, c := range columns {
		switch {
		case c.primary:
			b.Primary(c.name)
		case c.unique:
			b.Unique(c.name)
		case c.indexed && c.kind == vectorColumn:
			b.VectorIndex(c.name)
		case c.indexed:
			b.Index(c.name)
		}
		if c.fullText {
			b.FullText(c.name)
		}
		if c.spatialIndex {
			b.SpatialIndex(c.name)
		}
	}

	for _, command := range b.commands {
		if command.kind == addForeign && command.foreign.on == "" {
			b.fail(fmt.Errorf("db: the foreign key `%s` references no table: call References or Constrained", command.foreign.name))
		}
	}

	return b.err
}

// Column represents a column definition added or modified on a [Blueprint].
// Modifier methods mutate the column and return it for chaining:
//
//	table.String("nickname").Length(50).Nullable().Comment("Shown next to posts")
type Column struct {
	blueprint *Blueprint
	kind      columnKind
	name      string

	length, precision, total, places int
	values                           []string

	unsigned, autoIncrement, nullable bool
	defaultValue                      any
	useCurrent, useCurrentOnUpdate    bool
	startingValue                     int64
	comment                           *string
	charset, collation                string
	after                             string
	first, invisible                  bool
	storedAs, virtualAs               string
	using                             string
	primary, unique, indexed          bool
	fullText, spatialIndex            bool
	fixed, instant                    bool
	lock                              TableLock
	change                            bool
}

type columnKind int

const (
	integerColumn columnKind = iota
	bigIntegerColumn
	mediumIntegerColumn
	smallIntegerColumn
	tinyIntegerColumn
	floatColumn
	doubleColumn
	decimalColumn
	booleanColumn
	charColumn
	stringColumn
	tinyTextColumn
	textColumn
	mediumTextColumn
	longTextColumn
	enumColumn
	jsonColumn
	jsonbColumn
	dateColumn
	timeColumn
	timeTZColumn
	dateTimeColumn
	timestampColumn
	yearColumn
	binaryColumn
	uuidColumn
	ipAddressColumn
	macAddressColumn
	setColumn
	geometryColumn
	geographyColumn
	vectorColumn
)

func (k columnKind) isInteger() bool {
	return k <= tinyIntegerColumn
}

// Nullable allows NULL in the column.
func (c *Column) Nullable() *Column {
	c.nullable = true

	return c
}

// Default sets the column's default value used when an insert omits the column.
// Strings, numbers, booleans, and nil become SQL literals, while an [Expr] from
// [Raw] is embedded as SQL (for example, db.Raw("current_date")). Passing an
// [Expr] with bound arguments or an unsupported Go type causes the schema
// operation to return an error.
func (c *Column) Default(value any) *Column {
	switch v := value.(type) {
	case Expr:
		if len(v.Args) > 0 {
			c.blueprint.fail(fmt.Errorf("db: the default of `%s` can't have ? placeholders: write its values into the SQL", c.name))
		}
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
	default:
		c.blueprint.fail(fmt.Errorf("db: the default of `%s` is a %T: use a string, a number, a bool, or db.Raw", c.name, value))
	}
	c.defaultValue = value

	return c
}

// UseCurrent defaults a date or time column to the current time.
func (c *Column) UseCurrent() *Column {
	c.useCurrent = true

	return c
}

// UseCurrentOnUpdate sets a timestamp to the current time whenever its row
// changes, on MySQL and MariaDB.
func (c *Column) UseCurrentOnUpdate() *Column {
	c.useCurrentOnUpdate = true

	return c
}

// Unsigned makes an integer column unsigned on MySQL and MariaDB.
func (c *Column) Unsigned() *Column {
	c.unsigned = true

	return c
}

// AutoIncrement makes an integer column auto-incrementing, which also makes
// it the primary key.
func (c *Column) AutoIncrement() *Column {
	c.autoIncrement = true

	return c
}

// StartingValue sets the first value of an auto-incrementing column, on
// PostgreSQL, MySQL, and MariaDB.
func (c *Column) StartingValue(value int64) *Column {
	c.startingValue = value

	return c
}

// Length sets the length of a String, Char, or Binary column.
func (c *Column) Length(length int) *Column {
	c.length = length

	return c
}

// Precision sets the number of fractional second digits stored by a time column
// (overriding [Config.TimePrecision]), or the bit precision of a
// [Blueprint.Float] column. Keep a time column's precision at least as high as
// the connection's precision so the database does not round bound timestamps.
func (c *Column) Precision(precision int) *Column {
	c.precision = precision

	return c
}

// Comment adds a comment on the column, on PostgreSQL, MySQL, and MariaDB.
func (c *Column) Comment(comment string) *Column {
	c.comment = &comment

	return c
}

// Charset sets a text column's character set on MySQL and MariaDB.
func (c *Column) Charset(charset string) *Column {
	c.charset = charset

	return c
}

// Collation sets a text column's collation.
func (c *Column) Collation(collation string) *Column {
	c.collation = collation

	return c
}

// After places a new column after another, on MySQL and MariaDB.
func (c *Column) After(column string) *Column {
	c.after = column

	return c
}

// First places a new column first, on MySQL and MariaDB.
func (c *Column) First() *Column {
	c.first = true

	return c
}

// Invisible leaves the column out of select *, on MySQL and MariaDB.
func (c *Column) Invisible() *Column {
	c.invisible = true

	return c
}

// StoredAs makes the column one the database computes from an expression
// when it writes the row, such as "price * quantity".
func (c *Column) StoredAs(expression string) *Column {
	c.storedAs = expression

	return c
}

// VirtualAs makes the column one the database computes from an expression
// each time it reads the column. PostgreSQL needs version 18 or later.
func (c *Column) VirtualAs(expression string) *Column {
	c.virtualAs = expression

	return c
}

func (c *Column) generated() bool {
	return c.storedAs != "" || c.virtualAs != ""
}

// Primary makes the column the table's primary key.
func (c *Column) Primary() *Column {
	c.primary = true

	return c
}

// Unique adds a unique index on the column.
func (c *Column) Unique() *Column {
	c.unique = true

	return c
}

// Index adds an index on the column.
func (c *Column) Index() *Column {
	c.indexed = true

	return c
}

// FullText adds a full-text index on the column, for [Query.WhereFullText],
// on PostgreSQL, MySQL, and MariaDB.
func (c *Column) FullText() *Column {
	c.fullText = true

	return c
}

// SpatialIndex adds a spatial index on a Geometry or Geography column,
// except on SQLite.
func (c *Column) SpatialIndex() *Column {
	c.spatialIndex = true

	return c
}

// Fixed makes a Binary column one of exactly its [Column.Length] bytes on
// MySQL and MariaDB, such as 16 for a UUID's bytes. Other databases ignore
// it.
func (c *Column) Fixed() *Column {
	if c.kind != binaryColumn {
		c.blueprint.fail(fmt.Errorf("db: Fixed is for Binary columns, but `%s` isn't one", c.name))
	}
	c.fixed = true

	return c
}

// Instant adds or changes the column on MySQL and MariaDB by changing only
// the table's metadata, without copying its rows, so a large table stays
// available. When the database can't, the statement fails rather than
// copying the table. Other databases ignore it.
func (c *Column) Instant() *Column {
	c.instant = true

	return c
}

// Lock sets the strongest lock that MySQL and MariaDB may take on the table
// while they add or change the column. When the change needs a stronger
// one, the statement fails rather than block reads or writes. Other
// databases ignore it:
//
//	table.String("coupon").Nullable().Lock(db.LockNone)
func (c *Column) Lock(lock TableLock) *Column {
	c.lock = lock

	return c
}

// TableLock specifies the strongest table lock that MySQL and MariaDB may
// acquire during a schema change in [Column.Lock], [Index.Lock],
// [ForeignKey.Lock], and [DroppedColumns.Lock].
type TableLock int

const (
	// LockNone allows concurrent reads and writes during the change (lock=none).
	LockNone TableLock = iota + 1
	// LockShared allows concurrent reads while blocking writes (lock=shared).
	LockShared
	// LockExclusive blocks both reads and writes until the change completes
	// (lock=exclusive).
	LockExclusive
)

// algorithmSQL returns MySQL's options for how it may change a table, with
// a comma before each, or "".
func algorithmSQL(dialect Dialect, instant bool, lock TableLock) string {
	if dialect != MySQL && dialect != MariaDB {
		return ""
	}
	var sql string
	if instant {
		sql += ", algorithm=instant"
	}
	if lock != 0 {
		sql += ", lock=" + [...]string{LockNone: "none", LockShared: "shared", LockExclusive: "exclusive"}[lock]
	}

	return sql
}

// Change modifies an existing column inside [SchemaBuilder.Alter] instead of
// adding a new column. Restate every modifier the column should retain: a
// nullable column omitted from [Column.Nullable] becomes NOT NULL. Calling
// Change inside [SchemaBuilder.Create] causes the operation to return an error.
func (c *Column) Change() *Column {
	if c.blueprint.creating {
		c.blueprint.fail(fmt.Errorf("db: the column `%s` can't change in Create, which makes a new table: use Alter", c.name))
	}
	c.change = true
	for _, command := range c.blueprint.commands {
		if command.column == c {
			command.kind = changeColumn
		}
	}

	return c
}

// Using converts the existing values of a changed column on PostgreSQL,
// such as "birthday::date".
func (c *Column) Using(expression string) *Column {
	c.using = expression

	return c
}

// Constrained adds a foreign key on the column that references id on the
// table its name implies: user_id references users. Use [Column.References]
// for another table or column.
func (c *Column) Constrained() *ForeignKey {
	return c.References(TableName(strings.TrimSuffix(c.name, "_id")))
}

// References adds a foreign key on the column that references the columns
// of table, or its id.
func (c *Column) References(table string, columns ...string) *ForeignKey {
	return c.blueprint.Foreign(c.name).References(table, columns...)
}

// Index represents an index added on a [Blueprint].
type Index struct {
	kind      indexKind
	columns   []string
	name      string
	algorithm string
	online    bool
	language  string
	lock      TableLock
}

type indexKind int

const (
	primaryIndex indexKind = iota
	uniqueIndex
	plainIndex
	fullTextIndex
	spatialIndex
	vectorIndex
)

func (k indexKind) String() string {
	return [...]string{"primary", "unique", "index", "fulltext", "spatialindex", "vectorindex"}[k]
}

// Name overrides the index's conventional name, such as "users_email_unique".
func (i *Index) Name(name string) *Index {
	i.name = name

	return i
}

// Algorithm sets the index type, such as "gin" for a PostgreSQL jsonb column or
// "hash" on MySQL.
func (i *Index) Algorithm(algorithm string) *Index {
	i.algorithm = algorithm

	return i
}

// Language sets PostgreSQL's text search configuration for a full-text index,
// defaulting to "english". Match [FullText.Language] when querying so
// PostgreSQL uses the index.
func (i *Index) Language(language string) *Index {
	i.language = language

	return i
}

// Online builds the index concurrently on PostgreSQL without blocking writes.
// Because PostgreSQL cannot build concurrent indexes inside a transaction, set
// [Migration.NoTransaction] to true on the enclosing migration. Other dialects
// ignore Online.
func (i *Index) Online() *Index {
	i.online = true

	return i
}

// Lock sets the strongest [TableLock] that MySQL and MariaDB may acquire while
// building the index, matching [Column.Lock]:
//
//	table.Index("coupon").Lock(db.LockNone)
func (i *Index) Lock(lock TableLock) *Index {
	i.lock = lock

	return i
}

// ForeignKey represents a foreign key constraint added on a [Blueprint]. Its
// methods configure the target table and referential actions on delete or
// update.
type ForeignKey struct {
	columns    []string
	on         string
	references []string
	onDelete   string
	onUpdate   string
	name       string
	deferrable bool
	lock       TableLock
}

// References points the foreign key at the columns of table, or at its id.
func (f *ForeignKey) References(table string, columns ...string) *ForeignKey {
	if len(columns) == 0 {
		columns = []string{"id"}
	}
	f.on, f.references = table, columns

	return f
}

// Name names the foreign key, in place of its conventional name, such as
// posts_user_id_foreign.
func (f *ForeignKey) Name(name string) *ForeignKey {
	f.name = name

	return f
}

// CascadeOnDelete deletes the row when the row it references is deleted.
func (f *ForeignKey) CascadeOnDelete() *ForeignKey { return f.setOnDelete("cascade") }

// RestrictOnDelete refuses to delete a row that others reference.
func (f *ForeignKey) RestrictOnDelete() *ForeignKey { return f.setOnDelete("restrict") }

// NullOnDelete sets the key to NULL when the row it references is deleted.
func (f *ForeignKey) NullOnDelete() *ForeignKey { return f.setOnDelete("set null") }

// NoActionOnDelete refuses to delete a row that others reference, checked
// at the end of the statement.
func (f *ForeignKey) NoActionOnDelete() *ForeignKey { return f.setOnDelete("no action") }

// CascadeOnUpdate changes the key when the key it references changes.
func (f *ForeignKey) CascadeOnUpdate() *ForeignKey { return f.setOnUpdate("cascade") }

// RestrictOnUpdate refuses to change a key that others reference.
func (f *ForeignKey) RestrictOnUpdate() *ForeignKey { return f.setOnUpdate("restrict") }

// NullOnUpdate sets the key to NULL when the key it references changes.
func (f *ForeignKey) NullOnUpdate() *ForeignKey { return f.setOnUpdate("set null") }

// NoActionOnUpdate refuses to change a key that others reference, checked
// at the end of the statement.
func (f *ForeignKey) NoActionOnUpdate() *ForeignKey { return f.setOnUpdate("no action") }

// Deferrable lets a transaction delay the foreign key's check until it
// commits, as [SchemaBuilder.WithoutForeignKeyConstraints] does on PostgreSQL.
// MySQL and MariaDB ignore it.
func (f *ForeignKey) Deferrable() *ForeignKey {
	f.deferrable = true

	return f
}

// Lock sets the strongest lock that MySQL and MariaDB may take on the table
// while they add the foreign key, as [Column.Lock] does.
func (f *ForeignKey) Lock(lock TableLock) *ForeignKey {
	f.lock = lock

	return f
}

func (f *ForeignKey) setOnDelete(action string) *ForeignKey {
	f.onDelete = action

	return f
}

func (f *ForeignKey) setOnUpdate(action string) *ForeignKey {
	f.onUpdate = action

	return f
}

// TableName converts a singular model or identifier name into its snake-case
// plural table name, turning "BlogPost" and "blog_post" into "blog_posts".
// Models and [Column.Constrained] use TableName to derive default table names.
func TableName(name string) string {
	return str.Plural(str.Snake(name))
}
