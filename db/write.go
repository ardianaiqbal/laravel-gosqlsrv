package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"go.laravel.com/numeric"
)

// Insert inserts one or more rows into the table. Every row must specify the
// exact same set of columns, or Insert returns an error before executing any
// SQL. Each column value uses one bound parameter (at most 65,535 per statement
// on PostgreSQL and MySQL, and 32,766 on SQLite), so split large batches across
// multiple calls.
func (q *Query) Insert(ctx context.Context, rows ...Values) error {
	_, err := q.insert(ctx, "insert into", "", rows)

	return err
}

// InsertOrIgnore inserts rows while skipping any that violate a unique
// constraint, returning the number of rows inserted.
func (q *Query) InsertOrIgnore(ctx context.Context, rows ...Values) (int64, error) {
	conn := q.conn(ctx)
	switch conn.dialect {
	case MySQL, MariaDB:
		return q.insert(ctx, "insert ignore into", "", rows)
	case SQLite:
		return q.insert(ctx, "insert or ignore into", "", rows)
	case SQLServer:
		return q.insertOrIgnoreSQLServer(ctx, conn, rows)
	}

	return q.insert(ctx, "insert into", " on conflict do nothing", rows)
}

// InsertGetID inserts a single row and returns its generated integer id. On
// MySQL and MariaDB, id must be the table's auto-increment column.
func (q *Query) InsertGetID(ctx context.Context, values Values) (int64, error) {
	conn := q.conn(ctx)
	if conn.dialect == SQLServer {
		sql, args, err := q.insertSQLWithOutput(conn, "insert into", "output inserted."+conn.quote("id"), nil, []Values{values})
		if err != nil {
			return 0, err
		}
		rows, err := conn.rows(ctx, statementHold, conn.rebind(sql), args...)
		if err != nil {
			return 0, err
		}
		var id int64
		err = scanOne(rows, &id, source{table: q.table})
		return id, err
	}

	sql, args, err := q.insertSQL(conn, "insert into", []Values{values})
	if err != nil {
		return 0, err
	}

	if conn.dialect == Postgres {
		rows, err := conn.rows(ctx, statementHold, conn.rebind(sql+" returning "+conn.quote("id")), args...)
		if err != nil {
			return 0, err
		}
		var id int64
		err = scanOne(rows, &id, source{table: q.table})
		return id, err
	}

	result, err := conn.ExecContext(ctx, conn.rebind(sql), args...)
	if err != nil {
		return 0, err
	}

	return result.LastInsertId()
}

// Upsert inserts rows and updates existing rows that conflict on unique, which
// must match a unique index or primary key. update lists the columns to
// overwrite from each incoming row: a nil slice updates every column not in
// unique, while an empty non-nil slice leaves conflicting rows unchanged.
// Upsert returns the database's affected-row count (on MySQL and MariaDB, each
// updated row counts as two). To compute updated values with SQL expressions,
// use [Query.UpsertSet].
func (q *Query) Upsert(ctx context.Context, rows []Values, unique, update []string) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	rows = resolveRows(rows)
	if update == nil {
		for _, column := range slices.Sorted(maps.Keys(rows[0])) {
			if !slices.Contains(unique, column) {
				update = append(update, column)
			}
		}
	}
	sets := make([]upsertSet, len(update))
	for i, column := range update {
		sets[i] = upsertSet{column, Excluded(column)}
	}

	return q.upsert(ctx, rows, unique, sets)
}

// UpsertSet inserts rows and updates conflicting rows (matched by unique)
// using the expressions or values in set. Values in set may be [Expr] values
// that reference existing columns and incoming values via [Excluded]:
//
//	_, err := db.Table("page_views").UpsertSet(ctx,
//		[]db.Values{{"path": "/", "views": 1}},
//		[]string{"path"},
//		db.Values{"views": db.Raw("page_views.views + ?", db.Excluded("views"))},
//	)
//
// Qualify existing columns with the table name (as shown above) so PostgreSQL
// can distinguish them from incoming columns. An empty set leaves conflicting
// rows unchanged.
func (q *Query) UpsertSet(ctx context.Context, rows []Values, unique []string, set Values) (int64, error) {
	set, _ = resolveValues(set)
	sets := make([]upsertSet, 0, len(set))
	for _, column := range slices.Sorted(maps.Keys(set)) {
		sets = append(sets, upsertSet{column, set[column]})
	}

	return q.upsert(ctx, rows, unique, sets)
}

// An upsertSet is a column an upsert sets on a row that exists, and its
// value.
type upsertSet struct {
	column string
	value  any
}

func (q *Query) upsert(ctx context.Context, rows []Values, unique []string, update []upsertSet) (int64, error) {
	conn := q.conn(ctx)
	if len(rows) == 0 {
		return 0, nil
	}
	if conn.dialect == SQLServer {
		return q.upsertSQLServer(ctx, conn, rows, unique, update)
	}
	sql, args, err := q.insertSQL(conn, "insert into", rows)
	if err != nil {
		return 0, err
	}

	sets := make([]string, len(update))
	for i, set := range update {
		value, err := conn.operand(set.value)
		if err != nil {
			return 0, err
		}
		value, err = conn.resolveExcluded(value)
		if err != nil {
			return 0, err
		}
		sets[i] = conn.quote(set.column) + " = " + value.SQL
		args = append(args, value.Args...)
	}

	switch {
	case len(update) == 0 && (conn.dialect == MySQL || conn.dialect == MariaDB):
		// MySQL can't do nothing on a duplicate, but setting a column to
		// itself changes nothing.
		noop := conn.quote(slices.Sorted(maps.Keys(rows[0]))[0])
		sql += " on duplicate key update " + noop + " = " + noop
	case len(update) == 0:
		sql += " on conflict (" + conn.quoteAll(unique) + ") do nothing"
	case conn.dialect == MySQL:
		sql += " as " + conn.quote(mysqlUpsertAlias) + " on duplicate key update " + strings.Join(sets, ", ")
	case conn.dialect == MariaDB:
		sql += " on duplicate key update " + strings.Join(sets, ", ")
	default:
		sql += " on conflict (" + conn.quoteAll(unique) + ") do update set " + strings.Join(sets, ", ")
	}

	return affected(ctx, conn, sql, args)
}

// mysqlUpsertAlias names the incoming row of a MySQL upsert, which MySQL
// reads in place of the deprecated values() function.
const mysqlUpsertAlias = "laravel_upsert"

// Excluded returns an [Expr] referencing column on the incoming row inside
// [Query.UpsertSet]'s set map. It compiles to excluded.column on PostgreSQL and
// SQLite, the aliased incoming column on MySQL, and values(column) on MariaDB.
// Binding Excluded in any other query returns an error.
func Excluded(column string) Expr {
	return Expr{SQL: "?", Args: []any{excluded(column)}}
}

// excluded stands for an upsert's incoming column until the upsert writes
// its SQL.
type excluded string

func (e excluded) Value() (driver.Value, error) {
	return nil, fmt.Errorf("db: db.Excluded(%q) names an upsert's incoming column, so it's only for Query.UpsertSet", string(e))
}

// resolveExcluded writes the SQL of each [Excluded] column in expr.
func (d *DB) resolveExcluded(expr Expr) (Expr, error) {
	if !slices.ContainsFunc(expr.Args, func(arg any) bool { _, ok := arg.(excluded); return ok }) {
		return expr, nil
	}
	args := slices.Clone(expr.Args)
	for i, arg := range args {
		column, ok := arg.(excluded)
		if !ok {
			continue
		}
		switch d.dialect {
		case MySQL:
			args[i] = Expr{SQL: d.quote(mysqlUpsertAlias + "." + string(column))}
		case MariaDB:
			args[i] = Expr{SQL: "values(" + d.quote(string(column)) + ")"}
		case SQLServer:
			args[i] = Expr{SQL: d.quote(mysqlUpsertAlias + "." + string(column))}
		default:
			args[i] = Expr{SQL: d.quote("excluded." + string(column))}
		}
	}
	sql, args, err := expand(expr.SQL, args)

	return Expr{SQL: sql, Args: args}, err
}

func (q *Query) insert(ctx context.Context, verb, suffix string, rows []Values) (int64, error) {
	conn := q.conn(ctx)
	if len(rows) == 0 {
		return 0, nil
	}
	sql, args, err := q.insertSQL(conn, verb, rows)
	if err != nil {
		return 0, err
	}

	return affected(ctx, conn, sql+suffix, args)
}

func (q *Query) insertSQL(conn *DB, verb string, rows []Values) (string, []any, error) {
	return q.insertSQLWithOutput(conn, verb, "", nil, rows)
}

func (q *Query) insertSQLWithOutput(conn *DB, verb, output string, outputArgs []any, rows []Values) (string, []any, error) {
	columns, resolved, err := q.prepareInsert(rows)
	if err != nil {
		return "", nil, err
	}

	d := conn.dialect
	var sb strings.Builder
	sb.Grow(len(verb) + len(q.table) + len(output) + len(columns)*16 + len(resolved)*len(columns)*4 + 32)
	sb.WriteString(verb)
	sb.WriteByte(' ')
	d.writeQuoted(&sb, q.into(d))
	sb.WriteString(" (")
	for i, col := range columns {
		if i > 0 {
			sb.WriteString(", ")
		}
		d.writeQuoted(&sb, col)
	}
	sb.WriteByte(')')
	if output != "" {
		sb.WriteByte(' ')
		sb.WriteString(output)
	}
	sb.WriteString(" values ")

	args := make([]any, 0, len(outputArgs)+len(resolved)*len(columns))
	args = append(args, outputArgs...)
	for i, row := range resolved {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteByte('(')
		for j, column := range columns {
			if j > 0 {
				sb.WriteString(", ")
			}
			var err error
			if args, err = writeOperand(&sb, args, conn, row[column]); err != nil {
				return "", nil, err
			}
		}
		sb.WriteByte(')')
	}

	return sb.String(), args, nil
}

func (q *Query) prepareInsert(rows []Values) ([]string, []Values, error) {
	if err := q.writable(); err != nil {
		return nil, nil, err
	}
	rows = resolveRows(rows)
	columns := make([]string, 0, len(rows[0]))
	for column := range rows[0] {
		columns = append(columns, column)
	}
	slices.Sort(columns)
	if len(columns) == 0 {
		return nil, nil, errors.New("db: an insert needs at least one column")
	}
	for i, row := range rows {
		if len(row) != len(columns) {
			return nil, nil, fmt.Errorf("db: every inserted row needs the same columns, but row %d has %d and row 0 has %d", i, len(row), len(columns))
		}
		for _, column := range columns {
			if _, ok := row[column]; !ok {
				return nil, nil, fmt.Errorf("db: every inserted row needs the same columns, but row %d has no %s", i, column)
			}
		}
	}

	return columns, rows, nil
}

func (q *Query) insertOrIgnoreSQLServer(ctx context.Context, conn *DB, rows []Values) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	columns, resolved, err := q.prepareInsert(rows)
	if err != nil {
		return 0, err
	}

	table := conn.quote(q.into(SQLServer))
	colList := conn.quoteAll(columns)
	batchSize := max(1, 2000/len(columns))
	var total int64

	for chunk := range slices.Chunk(resolved, batchSize) {
		var sb strings.Builder
		sb.WriteString("set nocount on; declare @laravel_inserted bigint = 0; ")
		args := make([]any, 0, len(chunk)*len(columns))
		for _, row := range chunk {
			sb.WriteString("begin try insert into ")
			sb.WriteString(table)
			sb.WriteString(" (")
			sb.WriteString(colList)
			sb.WriteString(") values (")
			for j, column := range columns {
				if j > 0 {
					sb.WriteString(", ")
				}
				if args, err = writeOperand(&sb, args, conn, row[column]); err != nil {
					return 0, err
				}
			}
			sb.WriteString("); set @laravel_inserted += @@rowcount; end try begin catch if error_number() not in (2601, 2627) throw; end catch; ")
		}
		sb.WriteString("select @laravel_inserted;")

		resRows, err := conn.rows(ctx, statementHold, conn.rebind(sb.String()), args...)
		if err != nil {
			return 0, err
		}
		var inserted int64
		if err := scanOne(resRows, &inserted, source{table: q.table}); err != nil {
			return 0, err
		}
		total += inserted
	}

	return total, nil
}

func (q *Query) upsertSQLServer(ctx context.Context, conn *DB, rows []Values, unique []string, update []upsertSet) (int64, error) {
	if len(unique) == 0 {
		return 0, errors.New("db: Upsert on SQL Server needs at least one unique column")
	}
	columns, resolved, err := q.prepareInsert(rows)
	if err != nil {
		return 0, err
	}

	sets := make([]string, len(update))
	var updateArgs []any
	for i, set := range update {
		value, err := conn.operand(set.value)
		if err != nil {
			return 0, err
		}
		value, err = conn.resolveExcluded(value)
		if err != nil {
			return 0, err
		}
		sets[i] = conn.quote(set.column) + " = " + value.SQL
		updateArgs = append(updateArgs, value.Args...)
	}

	table := conn.quote(q.into(SQLServer))
	sourceAlias := conn.quote(mysqlUpsertAlias)
	colList := conn.quoteAll(columns)

	var onParts []string
	allUnique := true
	for _, u := range unique {
		if !slices.Contains(columns, u) {
			allUnique = false
			break
		}
		onParts = append(onParts, table+"."+conn.quote(u)+" = "+sourceAlias+"."+conn.quote(u))
	}
	if !allUnique {
		onParts = []string{"1 = 0"}
	}
	var insertVals []string
	for _, col := range columns {
		insertVals = append(insertVals, sourceAlias+"."+conn.quote(col))
	}

	batchSize := min(1000, max(1, (2000-len(updateArgs))/len(columns)))
	var total int64

	for chunk := range slices.Chunk(resolved, batchSize) {
		var sb strings.Builder
		sb.WriteString("merge into ")
		sb.WriteString(table)
		sb.WriteString(" with (holdlock) using (values ")
		args := make([]any, 0, len(chunk)*len(columns)+len(updateArgs))
		for i, row := range chunk {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteByte('(')
			for j, col := range columns {
				if j > 0 {
					sb.WriteString(", ")
				}
				if args, err = writeOperand(&sb, args, conn, row[col]); err != nil {
					return 0, err
				}
			}
			sb.WriteByte(')')
		}
		sb.WriteString(") as ")
		sb.WriteString(sourceAlias)
		sb.WriteString(" (")
		sb.WriteString(colList)
		sb.WriteString(") on (")
		sb.WriteString(strings.Join(onParts, " and "))
		sb.WriteByte(')')
		if len(sets) > 0 {
			sb.WriteString(" when matched then update set ")
			sb.WriteString(strings.Join(sets, ", "))
			args = append(args, updateArgs...)
		}
		sb.WriteString(" when not matched then insert (")
		sb.WriteString(colList)
		sb.WriteString(") values (")
		sb.WriteString(strings.Join(insertVals, ", "))
		sb.WriteString(");")

		n, err := affected(ctx, conn, sb.String(), args)
		if err != nil {
			return 0, err
		}
		total += n
	}

	return total, nil
}

// into returns the table an insert writes to. MySQL, MariaDB, and SQL Server
// refuse an alias there, so they leave out the alias of a table such as
// "users as u".
func (q *Query) into(d Dialect) string {
	if d == MySQL || d == MariaDB || d == SQLServer {
		return q.tableName()
	}

	return q.table
}

// InsertUsing inserts the rows selected by query into columns (in select order)
// or into all columns of the table when columns is empty, returning the number
// of inserted rows:
//
//	inactive := db.Table("users").Select("id", "email").Where("active", "=", false)
//	n, err := db.Table("archived_users").InsertUsing(ctx, []string{"user_id", "email"}, inactive)
func (q *Query) InsertUsing(ctx context.Context, columns []string, query *Query) (int64, error) {
	conn := q.conn(ctx)
	if err := q.writable(); err != nil {
		return 0, err
	}
	sql, args, err := query.compileSelect(conn)
	if err != nil {
		return 0, err
	}

	into := conn.quote(q.into(conn.dialect))
	if len(columns) > 0 {
		into += " (" + conn.quoteAll(columns) + ")"
	}

	return affected(ctx, conn, "insert into "+into+" "+sql, args)
}

// Update updates all matching rows with values and returns the number of
// matched rows, including rows whose values were already equal. Values may be
// raw [Expr] expressions such as db.Raw("votes + 1").
//
// Keys containing a JSON path such as "options->language" update only that path
// within the JSON document while preserving other keys, encoding numbers,
// booleans, and strings with their JSON types. Update returns an error if the
// query has joins, groups, orders, limits, or offsets.
func (q *Query) Update(ctx context.Context, values Values) (int64, error) {
	conn := q.conn(ctx)
	values, _ = resolveValues(values)
	if len(values) == 0 {
		return 0, nil
	}
	statement, args, err := q.updateSQL(conn, values, "", nil)
	if err != nil {
		return 0, err
	}

	return affected(ctx, conn, statement, args)
}

// updateSQL returns the update statement that sets values on the matching
// rows, with an optional SQL Server OUTPUT clause placed before FROM/WHERE.
func (q *Query) updateSQL(conn *DB, values Values, output string, outputArgs []any) (string, []any, error) {
	// Writes to the keys of one JSON column set the column once.
	var writes map[string][]jsonWrite
	var paths map[string]jsonPath
	columns := make([]string, 0, len(values))
	for column, value := range values {
		columns = append(columns, column)
		if !strings.Contains(column, "->") {
			continue
		}
		path, err := parseColumn(column)
		if err != nil {
			return "", nil, err
		}
		path.column = unqualified(path.column)
		if writes == nil {
			writes = map[string][]jsonWrite{}
			paths = map[string]jsonPath{}
		}
		paths[column] = path
		writes[path.column] = append(writes[path.column], jsonWrite{path.steps, value})
	}
	for _, w := range writes {
		slices.SortFunc(w, func(a, b jsonWrite) int { return strings.Compare(pathLiteral(a.steps), pathLiteral(b.steps)) })
	}
	slices.Sort(columns)

	d := conn.dialect
	var sb strings.Builder
	sb.Grow(len(q.table) + len(output) + len(columns)*20 + 32)
	sb.WriteString("update ")
	tableName, alias, hasAlias := cutAlias(q.table)
	if d == SQLServer && hasAlias {
		d.writeQuoted(&sb, alias)
	} else {
		d.writeQuoted(&sb, q.table)
	}
	sb.WriteString(" set ")

	args := make([]any, 0, len(columns)+len(outputArgs)+len(q.wheres))
	first := true
	for _, column := range columns {
		if paths != nil {
			if path, ok := paths[column]; ok {
				if writes[path.column] == nil {
					continue
				}
				sql, more, err := d.jsonAssignment(path.column, writes[path.column])
				if err != nil {
					return "", nil, err
				}
				writes[path.column] = nil
				if !first {
					sb.WriteString(", ")
				}
				first = false
				sb.WriteString(sql)
				args = append(args, more...)
				continue
			}
		}
		if !first {
			sb.WriteString(", ")
		}
		first = false
		d.writeQuoted(&sb, unqualified(column))
		sb.WriteString(" = ")
		var err error
		if args, err = writeOperand(&sb, args, conn, values[column]); err != nil {
			return "", nil, err
		}
	}
	if output != "" {
		sb.WriteByte(' ')
		sb.WriteString(output)
		args = append(args, outputArgs...)
	}
	if d == SQLServer && hasAlias {
		sb.WriteString(" from ")
		d.writeQuoted(&sb, tableName)
		sb.WriteString(" as ")
		d.writeQuotedPart(&sb, alias)
	}

	return q.writeSQL(conn, sb.String(), args)
}

// unqualified returns a column without its table, as in votes for
// users.votes. PostgreSQL and SQLite refuse a table in an update's set
// clause, which names columns of the one table the update changes.
func unqualified(column string) string {
	return column[strings.LastIndex(column, ".")+1:]
}

// Increment atomically adds by to column on every matching row in the database
// and returns the number of matched rows. by may be any integer, float, or
// [numeric.Decimal] for exact arithmetic such as account balances:
//
//	_, err := db.Table("accounts").Where("id", "=", id).Increment(ctx, "balance", numeric.MustParse("25.00"))
func (q *Query) Increment[N Number](ctx context.Context, column string, by N) (int64, error) {
	conn := q.conn(ctx)
	return q.On(conn).Update(ctx, Values{column: Raw(conn.quote(column)+" + ?", by)})
}

// Decrement atomically subtracts by from column on every matching row in the
// database and returns the number of matched rows, mirroring [Query.Increment].
func (q *Query) Decrement[N Number](ctx context.Context, column string, by N) (int64, error) {
	conn := q.conn(ctx)
	return q.On(conn).Update(ctx, Values{column: Raw(conn.quote(column)+" - ?", by)})
}

// Number constrains the delta types accepted by [Query.Increment] and
// [Query.Decrement]: any integer, floating-point type, or [numeric.Decimal].
type Number interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~float32 | ~float64 | numeric.Decimal
}

// Delete removes every matching row and returns the number of deleted rows.
// Delete returns an error if the query has joins, groups, orders, limits, or
// offsets.
func (q *Query) Delete(ctx context.Context) (int64, error) {
	conn := q.conn(ctx)
	prefix, fromSuffix := q.deleteParts(conn)
	statement, args, err := q.writeSQL(conn, prefix+fromSuffix, nil)
	if err != nil {
		return 0, err
	}

	return affected(ctx, conn, statement, args)
}

func (q *Query) deleteParts(conn *DB) (prefix, fromSuffix string) {
	d := conn.dialect
	if d == SQLServer {
		if name, alias, ok := cutAlias(q.table); ok {
			return "delete " + d.quotePart(alias), " from " + d.Quote(name) + " as " + d.quotePart(alias)
		}
	}

	return "delete from " + d.Quote(q.table), ""
}

// Truncate deletes every row in the table and resets its auto-increment
// sequence.
func (q *Query) Truncate(ctx context.Context) error {
	conn := q.conn(ctx)
	err := q.writable()
	if err != nil {
		return err
	}
	table := q.tableName()
	switch conn.dialect {
	case Postgres:
		_, err = conn.ExecContext(ctx, "truncate table "+conn.quote(table)+" restart identity")
	case SQLite:
		_, err = conn.ExecContext(ctx, "delete from "+conn.quote(table))
		if err == nil {
			// sqlite_sequence exists only once a table has an autoincrement
			// column, so its absence isn't an error.
			_, _ = conn.ExecContext(ctx, "delete from sqlite_sequence where name = ?", table)
		}
	default:
		_, err = conn.ExecContext(ctx, "truncate table "+conn.quote(table))
	}

	return err
}

// writeSQL returns an update or delete statement with the query's
// conditions.
func (q *Query) writeSQL(conn *DB, statement string, args []any) (string, []any, error) {
	switch err := q.writable(); {
	case err != nil:
		return "", nil, err
	case len(q.joins) > 0 || len(q.groups) > 0 || len(q.havings) > 0 || len(q.orders) > 0 || q.hasLimit || q.offset > 0:
		return "", nil, errors.New("db: an update or delete can't have joins, groups, an order, or a limit: filter by a subquery instead, such as WhereIn(\"id\", subquery)")
	}

	if len(q.wheres) > 0 {
		sql, whereArgs, err := conditionSQL(conn, q.wheres)
		if err != nil {
			return "", nil, err
		}
		statement += " where " + sql
		args = append(args, whereArgs...)
	}

	return statement, args, nil
}

// affected runs a statement and returns how many rows it affected.
func affected(ctx context.Context, conn *DB, statement string, args []any) (int64, error) {
	result, err := conn.ExecContext(ctx, conn.rebind(statement), args...)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// writable returns why the query can't write rows, or nil.
func (q *Query) writable() error {
	if q.err != nil {
		return q.err
	}
	if q.from != nil {
		return fmt.Errorf("db: the query reads the subquery %s, so it can't insert, update, or delete rows", q.table)
	}

	return nil
}

// UpdateOrInsert updates rows matching attributes with values, or inserts a new
// row combining attributes and values when no row matches:
//
//	err := db.Table("users").UpdateOrInsert(ctx, db.Values{"email": "taylor@laravel.com"}, db.Values{"name": "Taylor"})
//
// Because UpdateOrInsert checks existence before writing, concurrent callers
// can both insert a row. Use [Query.Upsert] backed by a unique index when
// atomic deduplication is required.
func (q *Query) UpdateOrInsert(ctx context.Context, attributes, values Values) error {
	conn := q.conn(ctx)
	values, _ = resolveValues(values)
	matching := q.grouped().On(conn.Writer())
	for _, column := range slices.Sorted(maps.Keys(attributes)) {
		matching = matching.Where(column, "=", attributes[column])
	}

	exists, err := matching.Exists(ctx)
	if err != nil || exists && len(values) == 0 {
		return err
	}
	if exists {
		_, err = matching.Update(ctx, values)
		return err
	}

	row := make(Values, len(attributes)+len(values))
	maps.Copy(row, attributes)
	maps.Copy(row, values)

	return q.On(conn).Insert(ctx, row)
}

// InsertReturning inserts rows and returns the stored rows (including defaults
// and generated keys) scanned as T: a struct or scalar for the first row, or a
// slice type such as []Post for all inserted rows. It returns the columns
// chosen with [Query.Select], or all columns by default:
//
//	post, err := db.Table("posts").InsertReturning[Post](ctx, db.Values{"title": "Hello"})
//	posts, err := db.Table("posts").InsertReturning[[]Post](ctx, row1, row2)
//
// InsertReturning works on PostgreSQL, SQLite, and MariaDB. It returns an error
// on MySQL or when rows is empty.
func (q *Query) InsertReturning[T any](ctx context.Context, rows ...Values) (T, error) {
	value := zeroReturning[T]()
	err := q.InsertReturningInto(ctx, &value, rows...)

	return value, err
}

// InsertReturningInto inserts rows and scans the stored rows into dst,
// following the same scanning rules as [Query.InsertReturning].
func (q *Query) InsertReturningInto(ctx context.Context, dst any, rows ...Values) error {
	conn := q.conn(ctx)
	if len(rows) == 0 {
		return errors.New("db: InsertReturning needs at least one row")
	}
	if conn.dialect == SQLServer {
		output, outputArgs, err := q.sqlServerOutput(conn, "inserted")
		if err != nil {
			return err
		}
		sql, args, err := q.insertSQLWithOutput(conn, "insert into", output, outputArgs, rows)
		if err != nil {
			return err
		}
		return q.scanReturning(ctx, conn, sql, args, dst)
	}
	sql, args, err := q.insertSQL(conn, "insert into", rows)
	if err != nil {
		return err
	}

	return q.returning(ctx, conn, "insert", sql, args, dst)
}

// UpdateReturning updates matching rows like [Query.Update] and returns the
// updated rows scanned as T, following the same scanning rules as
// [Query.InsertReturning]. When T is a struct or scalar and no row matches,
// UpdateReturning returns a [*NotFoundError]. It works on PostgreSQL and
// SQLite, and returns an error on MySQL, MariaDB, or when values is empty:
//
//	post, err := db.Table("posts").WhereEq("id", id).UpdateReturning[Post](ctx, db.Values{"votes": 10})
func (q *Query) UpdateReturning[T any](ctx context.Context, values Values) (T, error) {
	value := zeroReturning[T]()
	err := q.UpdateReturningInto(ctx, &value, values)

	return value, err
}

// UpdateReturningInto updates matching rows like [Query.Update] and scans the
// updated rows into dst, following the same scanning rules as
// [Query.UpdateReturning].
func (q *Query) UpdateReturningInto(ctx context.Context, dst any, values Values) error {
	conn := q.conn(ctx)
	values, _ = resolveValues(values)
	if len(values) == 0 {
		return errors.New("db: UpdateReturning needs at least one column to update")
	}
	if conn.dialect == SQLServer {
		output, outputArgs, err := q.sqlServerOutput(conn, "inserted")
		if err != nil {
			return err
		}
		sql, args, err := q.updateSQL(conn, values, output, outputArgs)
		if err != nil {
			return err
		}
		return q.scanReturning(ctx, conn, sql, args, dst)
	}
	sql, args, err := q.updateSQL(conn, values, "", nil)
	if err != nil {
		return err
	}

	return q.returning(ctx, conn, "update", sql, args, dst)
}

func zeroReturning[T any]() T {
	var value T
	rv := reflect.ValueOf(&value).Elem()
	if rv.Kind() == reflect.Slice && rv.Type() != bytesType {
		rv.Set(reflect.MakeSlice(rv.Type(), 0, 0))
	}

	return value
}

type optionalValue interface {
	OptionalValue() (any, bool)
}

// resolveValues returns values with any optional values (such as
// validation.Sometimes) unwrapped when present and omitted when absent,
// along with whether a new map was allocated.
func resolveValues(values Values) (Values, bool) {
	resolved, cloned := values, false
	for column, value := range values {
		opt, ok := value.(optionalValue)
		if !ok {
			continue
		}
		if !cloned {
			resolved, cloned = maps.Clone(values), true
		}
		if rv := reflect.ValueOf(value); rv.Kind() == reflect.Pointer && rv.IsNil() {
			delete(resolved, column)
			continue
		}
		if inner, present := opt.OptionalValue(); present {
			resolved[column] = inner
		} else {
			delete(resolved, column)
		}
	}

	return resolved, cloned
}

func resolveRows(rows []Values) []Values {
	var resolved []Values
	for i, row := range rows {
		r, cloned := resolveValues(row)
		if resolved == nil && cloned {
			resolved = make([]Values, len(rows))
			copy(resolved[:i], rows[:i])
		}
		if resolved != nil {
			resolved[i] = r
		}
	}
	if resolved == nil {
		return rows
	}

	return resolved
}

// DeleteReturning deletes matching rows and returns the deleted rows scanned
// as T, following the same scanning rules as [Query.InsertReturning]. When T
// is a struct or scalar and no row matches, DeleteReturning returns a
// [*NotFoundError]. It works on PostgreSQL, SQLite, and MariaDB, and returns
// an error on MySQL:
//
//	deleted, err := db.Table("posts").WhereLt("votes", 0).DeleteReturning[[]Post](ctx)
func (q *Query) DeleteReturning[T any](ctx context.Context) (T, error) {
	value := zeroReturning[T]()
	err := q.DeleteReturningInto(ctx, &value)

	return value, err
}

// DeleteReturningInto deletes matching rows and scans the deleted rows into
// dst, following the same scanning rules as [Query.DeleteReturning].
func (q *Query) DeleteReturningInto(ctx context.Context, dst any) error {
	conn := q.conn(ctx)
	if conn.dialect == SQLServer {
		output, outputArgs, err := q.sqlServerOutput(conn, "deleted")
		if err != nil {
			return err
		}
		prefix, fromSuffix := q.deleteParts(conn)
		sql, args, err := q.writeSQL(conn, prefix+" "+output+fromSuffix, outputArgs)
		if err != nil {
			return err
		}
		return q.scanReturning(ctx, conn, sql, args, dst)
	}
	sql, args, err := q.writeSQL(conn, "delete from "+conn.quote(q.table), nil)
	if err != nil {
		return err
	}

	return q.returning(ctx, conn, "delete", sql, args, dst)
}

func (q *Query) sqlServerOutput(conn *DB, target string) (string, []any, error) {
	if len(q.columns) == 0 {
		return "output " + target + ".*", nil, nil
	}
	var sb strings.Builder
	var args []any
	sb.WriteString("output ")
	for i, col := range q.columns {
		if i > 0 {
			sb.WriteString(", ")
		}
		if col.sql == nil {
			if strings.Contains(col.name, "->") {
				colRef := col.name
				var alias string
				if name, a, ok := cutAlias(colRef); ok {
					colRef, alias = name, a
				}
				path, err := parseColumn(withoutTable(colRef))
				if err != nil {
					return "", nil, err
				}
				sb.WriteString("json_value(")
				sb.WriteString(target)
				sb.WriteByte('.')
				sb.WriteString(SQLServer.Quote(path.column))
				sb.WriteString(", ")
				sb.WriteString(pathLiteral(path.steps))
				sb.WriteByte(')')
				if alias != "" {
					sb.WriteString(" as ")
					sb.WriteString(SQLServer.quotePart(alias))
				}
			} else {
				name, alias, hasAlias := cutAlias(col.name)
				if !hasAlias {
					name = col.name
				}
				sb.WriteString(target)
				sb.WriteByte('.')
				sb.WriteString(SQLServer.Quote(withoutTable(name)))
				if hasAlias {
					sb.WriteString(" as ")
					sb.WriteString(SQLServer.quotePart(alias))
				}
			}
			continue
		}
		expr, err := col.sql(conn)
		if err != nil {
			return "", nil, err
		}
		sb.WriteString(expr.SQL)
		args = append(args, expr.Args...)
	}

	return sb.String(), args, nil
}

func (q *Query) scanReturning(ctx context.Context, conn *DB, statement string, args []any, dst any) error {
	rows, err := conn.rows(ctx, statementHold, conn.rebind(statement), args...)
	if err != nil {
		return err
	}
	if target := reflect.TypeOf(dst); target.Kind() == reflect.Pointer && target.Elem().Kind() == reflect.Slice && target.Elem() != bytesType {
		return scanAll(rows, dst, q.source(conn))
	}

	return scanOne(rows, dst, q.source(conn))
}

// returning runs a write with a returning clause of the query's columns,
// and scans the rows it returns into dst.
func (q *Query) returning(ctx context.Context, conn *DB, verb, statement string, args []any, dst any) error {
	if d := conn.dialect; d == MySQL || d == MariaDB && verb == "update" {
		return fmt.Errorf("db: %s has no returning clause for %s statements: run the %[2]s, then read the rows", databaseName(d), verb)
	}

	var sb strings.Builder
	sb.Grow(len(statement) + len(q.columns)*14 + 16)
	sb.WriteString(statement)
	if len(q.columns) == 0 {
		sb.WriteString(" returning *")
	} else {
		sb.WriteString(" returning ")
		d := conn.dialect
		for i, col := range q.columns {
			if i > 0 {
				sb.WriteString(", ")
			}
			if col.sql == nil {
				if !strings.Contains(col.name, "->") {
					d.writeQuoted(&sb, col.name)
				} else {
					sql, err := d.column(col.name)
					if err != nil {
						return err
					}
					sb.WriteString(sql)
				}
			} else {
				expr, err := col.sql(conn)
				if err != nil {
					return err
				}
				sb.WriteString(expr.SQL)
				args = append(args, expr.Args...)
			}
		}
	}

	return q.scanReturning(ctx, conn, sb.String(), args, dst)
}

var bytesType = reflect.TypeFor[[]byte]()

// databaseName returns the dialect's database as people write it.
func databaseName(d Dialect) string {
	switch d {
	case Postgres:
		return "PostgreSQL"
	case MySQL:
		return "MySQL"
	case MariaDB:
		return "MariaDB"
	case SQLite:
		return "SQLite"
	case SQLServer:
		return "SQL Server"
	}

	return ""
}
