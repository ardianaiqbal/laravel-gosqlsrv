package db

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// ToSQL compiles the query into a SELECT statement for ctx's dialect and
// returns the SQL string along with its bound argument values without executing
// the query.
func (q *Query) ToSQL(ctx context.Context) (string, []any, error) {
	conn := q.conn(ctx)
	sql, args, err := q.compileSelect(conn)
	for i, arg := range args {
		if c, ok := arg.(clock); ok {
			args[i] = c.value(ctx)
		}
	}

	return conn.rebind(sql), args, err
}

// compileSelect writes the select statement with ? placeholders.
func (q *Query) compileSelect(conn *DB) (string, []any, error) {
	d := conn.dialect
	if q.err != nil {
		return "", nil, q.err
	}
	if len(q.unions) > 0 {
		return q.compileUnion(conn)
	}
	if q.limitPer != "" && (q.hasLimit || q.offset > 0) {
		return q.compileLimitPer(conn, true)
	}

	var sb strings.Builder
	sb.Grow(128)
	args, err := q.writeBody(&sb, nil, conn)
	if err != nil {
		return "", nil, err
	}
	if d == SQLServer && q.offset > 0 && len(q.orders) == 0 {
		sb.WriteString(" order by (select 0)")
	} else {
		args, err = writeOrders(&sb, args, conn, q.orders, q.groups)
		if err != nil {
			return "", nil, err
		}
	}
	q.writeLimit(&sb, d)
	q.writeLock(&sb, d)

	return sb.String(), args, nil
}

// compileSubquery compiles q for use inside a subquery or derived table,
// omitting SQL Server ORDER BY clauses that are invalid without TOP or OFFSET.
func (q *Query) compileSubquery(conn *DB) (string, []any, error) {
	if q.err != nil {
		return "", nil, q.err
	}
	if conn.dialect == SQLServer && len(q.unions) == 0 {
		if q.limitPer != "" && (q.hasLimit || q.offset > 0) {
			return q.compileLimitPer(conn, false)
		}
		if !q.hasLimit && q.offset == 0 && len(q.orders) > 0 {
			c := q.clone()
			c.orders = nil
			return c.compileSelect(conn)
		}
	}

	return q.compileSelect(conn)
}

// compileUnion writes the query and the queries it adds with Union, each
// in parentheses, then the query's order and limit, which apply to every
// row. SQLite refuses a union of parenthesized queries, so it selects from
// each as a subquery, and SQL Server wraps each member in a derived table.
func (q *Query) compileUnion(conn *DB) (string, []any, error) {
	d := conn.dialect
	if q.lock != "" || q.limitPer != "" {
		return "", nil, errors.New("db: a query with a union can't lock its rows or use LimitPer")
	}

	wrapMember := func(body string, index int, member *Query) string {
		switch d {
		case SQLite:
			return "select * from (" + body + ")"
		case SQLServer:
			if member != nil && (member.hasLimit || member.offset > 0 || len(member.orders) > 0 || len(member.unions) > 0) {
				return "select * from (" + body + ") as " + d.quotePart("laravel_union_"+strconv.Itoa(index))
			}
			return body
		default:
			return "(" + body + ")"
		}
	}

	first, args, err := q.compileBody(conn)
	if err != nil {
		return "", nil, err
	}
	sql := wrapMember(first, 0, nil)
	for i, u := range q.unions {
		// Each query of the union reads the page's keys, so every row holds them.
		query := u.query
		if q.keys != nil {
			query = query.clone()
			query.keys = q.keys
		}
		member, memberArgs, err := query.compileSelect(conn)
		if err != nil {
			return "", nil, err
		}
		if u.all {
			sql += " union all "
		} else {
			sql += " union "
		}
		sql += wrapMember(member, i+1, query)
		args = append(args, memberArgs...)
	}
	order, args, err := orderSQL(conn, unionOrders(q.orders), nil, args)
	if err != nil {
		return "", nil, err
	}
	if d == SQLServer && (q.hasLimit || q.offset > 0) {
		if order == "" {
			order = " order by (select 0)"
		}
		var limitBuf strings.Builder
		limitBuf.WriteString(" offset ")
		limitBuf.WriteString(strconv.Itoa(q.offset))
		limitBuf.WriteString(" rows")
		if q.hasLimit {
			limitBuf.WriteString(" fetch next ")
			limitBuf.WriteString(strconv.Itoa(q.limit))
			limitBuf.WriteString(" rows only")
		}
		return "select * from (" + sql + ") as [laravel_union]" + order + limitBuf.String(), args, nil
	}

	return sql + order + q.limitSQL(d), args, nil
}

// unionOrders returns orders with each column named without its table,
// since a union's rows have no table to sort by.
func unionOrders(orders []order) []order {
	orders = slices.Clone(orders)
	for i, o := range orders {
		if column := withoutTable(o.column); column != o.column {
			orders[i].sql = sortedBy(column, o.desc)
		}
	}

	return orders
}

// orderSQL returns the order by clause, and args with its values added.
func orderSQL(conn *DB, orders []order, groups []string, args []any) (string, []any, error) {
	exprs, err := compiledOrders(conn, orders, groups)
	if err != nil || len(exprs) == 0 {
		return "", args, err
	}
	sql, orderArgs := joined(exprs)

	return " order by " + sql, append(args, orderArgs...), nil
}

// compiledOrders writes each order.
func compiledOrders(conn *DB, orders []order, groups []string) ([]Expr, error) {
	exprs := make([]Expr, 0, len(orders))
	var seen map[string]bool
	if conn.dialect == SQLServer {
		seen = make(map[string]bool, len(orders))
	}
	for _, o := range orders {
		expr, err := orderExpr(conn, o, groups)
		if err != nil {
			return nil, err
		}
		if seen != nil && len(expr.Args) == 0 {
			key := sqlServerOrderKey(expr.SQL)
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		exprs = append(exprs, expr)
	}

	return exprs, nil
}

// orderExpr writes an order. A JSON path that the query groups by sorts by
// the grouped expression, the path's text, since PostgreSQL and MySQL refuse
// to sort a group by its JSON value.
func orderExpr(conn *DB, o order, groups []string) (Expr, error) {
	if strings.Contains(o.column, "->") && slices.Contains(groups, o.column) {
		sql, err := conn.dialect.column(o.column)
		return Expr{SQL: sql + directionSQL(o.desc)}, err
	}
	if o.sql != nil {
		return o.sql(conn)
	}
	sql, err := conn.dialect.ordered(o.column)

	return Expr{SQL: sql + directionSQL(o.desc)}, err
}

func sqlServerOrderKey(sql string) string {
	sql = strings.TrimSuffix(sql, " asc")
	sql = strings.TrimSuffix(sql, " desc")

	return strings.ToLower(sql)
}

func writeOrders(sb *strings.Builder, args []any, conn *DB, orders []order, groups []string) ([]any, error) {
	if len(orders) == 0 {
		return args, nil
	}
	var seen map[string]bool
	if conn.dialect == SQLServer {
		seen = make(map[string]bool, len(orders))
	}
	sb.WriteString(" order by ")
	wrote := 0
	for _, o := range orders {
		if o.sql == nil && !strings.Contains(o.column, "->") {
			var exprBuf strings.Builder
			conn.dialect.writeQuoted(&exprBuf, o.column)
			if seen != nil {
				key := strings.ToLower(exprBuf.String())
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			if wrote > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(exprBuf.String())
			sb.WriteString(directionSQL(o.desc))
			wrote++
			continue
		}
		expr, err := orderExpr(conn, o, groups)
		if err != nil {
			return nil, err
		}
		if seen != nil && len(expr.Args) == 0 {
			key := sqlServerOrderKey(expr.SQL)
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		if wrote > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(expr.SQL)
		args = append(args, expr.Args...)
		wrote++
	}

	return args, nil
}

// compile writes each fragment for the dialect.
func compile(conn *DB, fragments []fragment) ([]Expr, error) {
	exprs := make([]Expr, len(fragments))
	for i, f := range fragments {
		var err error
		if exprs[i], err = f(conn); err != nil {
			return nil, err
		}
	}

	return exprs, nil
}

// joined returns the SQL of exprs separated by commas, and their args.
func joined(exprs []Expr) (string, []any) {
	sqls := make([]string, len(exprs))
	var args []any
	for i, expr := range exprs {
		sqls[i] = expr.SQL
		args = append(args, expr.Args...)
	}

	return strings.Join(sqls, ", "), args
}

// compileBody writes the select statement up to its having clause.
func (q *Query) compileBody(conn *DB) (string, []any, error) {
	var sb strings.Builder
	sb.Grow(128)
	args, err := q.writeBody(&sb, nil, conn)
	if err != nil {
		return "", nil, err
	}

	return sb.String(), args, nil
}

func (q *Query) writeBody(sb *strings.Builder, args []any, conn *DB) ([]any, error) {
	d := conn.dialect
	sb.WriteString("select ")
	if q.distinct {
		sb.WriteString("distinct ")
	}
	if d == SQLServer && q.hasLimit && q.offset == 0 && len(q.unions) == 0 {
		var numBuf [20]byte
		sb.WriteString("top (")
		sb.Write(strconv.AppendInt(numBuf[:0], int64(q.limit), 10))
		sb.WriteString(") ")
	}
	if len(q.columns) == 0 {
		sb.WriteByte('*')
	} else {
		for i, col := range q.columns {
			if i > 0 {
				sb.WriteString(", ")
			}
			if col.sql == nil {
				if !strings.Contains(col.name, "->") && !strings.Contains(col.name, "(") {
					d.writeQuoted(sb, col.name)
				} else {
					sql, err := d.selected(col.name)
					if err != nil {
						return nil, err
					}
					sb.WriteString(sql)
				}
			} else {
				expr, err := col.sql(conn)
				if err != nil {
					return nil, err
				}
				sb.WriteString(expr.SQL)
				args = append(args, expr.Args...)
			}
		}
	}
	if q.keys != nil {
		keys, err := q.keys.keySQL(d)
		if err != nil {
			return nil, err
		}
		sb.WriteString(keys)
	}
	sb.WriteString(" from ")
	if q.from == nil {
		d.writeQuoted(sb, q.table)
		if d == SQLServer && q.lock != "" {
			sb.WriteString(sqlServerLockHint(q.lock, q.wait))
		}
	} else {
		from, err := q.from(conn)
		if err != nil {
			return nil, err
		}
		sb.WriteString(from.SQL)
		args = append(args, from.Args...)
	}

	for _, joinFn := range q.joins {
		join, err := joinFn(conn)
		if err != nil {
			return nil, err
		}
		sb.WriteByte(' ')
		sb.WriteString(join.SQL)
		args = append(args, join.Args...)
	}
	if len(q.wheres) > 0 {
		sb.WriteString(" where ")
		var err error
		if args, err = writeConditions(sb, args, conn, q.wheres); err != nil {
			return nil, err
		}
	}
	for i, column := range q.groups {
		if i == 0 {
			sb.WriteString(" group by ")
		} else {
			sb.WriteString(", ")
		}
		if !strings.Contains(column, "->") {
			d.writeQuoted(sb, column)
		} else {
			group, err := d.column(column)
			if err != nil {
				return nil, err
			}
			sb.WriteString(group)
		}
	}
	if len(q.havings) > 0 {
		sb.WriteString(" having ")
		var err error
		if args, err = writeConditions(sb, args, conn, q.havings); err != nil {
			return nil, err
		}
	}

	return args, nil
}

// compileLimitPer numbers each group's rows in the query's order, and keeps
// the rows whose numbers fall in the limit and offset.
func (q *Query) compileLimitPer(conn *DB, ordered bool) (string, []any, error) {
	d := conn.dialect
	partition, err := d.column(q.limitPer)
	if err != nil {
		return "", nil, err
	}
	orders, err := compiledOrders(conn, q.orders, q.groups)
	if err != nil {
		return "", nil, err
	}
	columns, err := compile(conn, fragments(q.columns))
	if err != nil {
		return "", nil, err
	}
	over := "partition by " + partition
	order, orderArgs := joined(orders)
	if order != "" {
		over += " order by " + order
	} else if d == SQLServer {
		over += " order by (select 0)"
	}

	outer := outerNames(columns)
	if len(outer) == 0 {
		outer = []string{"*"}
	} else if q.keys != nil {
		for i := range q.keys.columns {
			outer = append(outer, d.Quote(keyName(i)))
		}
	}

	inner := q.clone()
	inner.limitPer, inner.limit, inner.hasLimit, inner.offset, inner.orders, inner.lock, inner.wait = "", 0, false, 0, nil, "", ""
	if len(inner.columns) == 0 {
		inner.columns = []selected{named(q.alias() + ".*")}
	}
	inner.columns = append(inner.columns, unnamed(fixed("row_number() over ("+over+") as laravel_row", orderArgs...)))
	sql, args, err := inner.compileSelect(conn)

	var rows []string
	if q.offset > 0 {
		rows = append(rows, fmt.Sprintf("laravel_row > %d", q.offset))
	}
	if q.hasLimit {
		rows = append(rows, fmt.Sprintf("laravel_row <= %d", q.offset+q.limit))
	}

	sql = "select " + strings.Join(outer, ", ") + " from (" + sql + ") as laravel_table where " + strings.Join(rows, " and ")
	if ordered {
		sql += " order by laravel_row"
	}

	return sql, args, err
}

// outerNames returns the names of columns in the rows of a subquery that
// selects them, so a read of one column, such as Pluck's, doesn't read
// LimitPer's laravel_row too. It returns nil when a column is a whole table
// or raw SQL, which have no name.
func outerNames(columns []Expr) []string {
	var names []string
	for _, column := range columns {
		name := column.SQL
		if _, alias, ok := cutAlias(name); ok {
			name = alias
		} else if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		if name == "*" || strings.ContainsAny(name, "( ") {
			return nil
		}
		names = append(names, name)
	}

	return names
}

func conditionSQL(conn *DB, conditions []condition) (string, []any, error) {
	var sb strings.Builder
	sb.Grow(len(conditions) * 24)
	args, err := writeConditions(&sb, nil, conn, conditions)
	if err != nil {
		return "", nil, err
	}

	return sb.String(), args, nil
}

func isNilValue(value any) bool {
	if value == nil {
		return true
	}
	switch value.(type) {
	case string, int, int64, int32, int16, int8,
		uint, uint64, uint32, uint16, uint8,
		bool, float64, float32, []byte, Expr, Vector:
		return false
	}
	rv := reflect.ValueOf(value)

	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

func writeOperand(sb *strings.Builder, args []any, conn *DB, value any) ([]any, error) {
	switch value.(type) {
	case Expr, *Query, Vector:
		expr, err := conn.operand(value)
		if err != nil {
			return nil, err
		}
		sb.WriteString(expr.SQL)
		return append(args, expr.Args...), nil
	}
	sb.WriteByte('?')

	return append(args, value), nil
}

func writeConditions(sb *strings.Builder, args []any, conn *DB, conditions []condition) ([]any, error) {
	d := conn.dialect
	for i, c := range conditions {
		if i > 0 {
			sb.WriteByte(' ')
			sb.WriteString(c.boolean)
			sb.WriteByte(' ')
		}
		if c.kind == condFragment {
			expr, err := c.sql(conn)
			if err != nil {
				return nil, err
			}
			sb.WriteString(expr.SQL)
			args = append(args, expr.Args...)
			continue
		}

		bind := func(value any) any { return value }
		if strings.Contains(c.column, "->") {
			values := c.values
			if c.kind == condCompare {
				values = []any{c.value}
			}
			left, binder, err := d.compared(c.column, values...)
			if err != nil {
				return nil, err
			}
			sb.WriteString(left)
			bind = binder
		} else {
			d.writeQuoted(sb, c.column)
		}

		var err error
		if c.kind == condCompare {
			value := bind(c.value)
			if isNilValue(value) {
				switch c.op {
				case "=":
					sb.WriteString(" is null")
					continue
				case "<>", "!=":
					sb.WriteString(" is not null")
					continue
				}
			}
			sb.WriteByte(' ')
			sb.WriteString(c.op)
			sb.WriteByte(' ')
			if args, err = writeOperand(sb, args, conn, value); err != nil {
				return nil, err
			}
			continue
		}

		sb.WriteByte(' ')
		sb.WriteString(c.op)
		sb.WriteString(" (")
		for j, arg := range c.values {
			if j > 0 {
				sb.WriteString(", ")
			}
			if args, err = writeOperand(sb, args, conn, bind(arg)); err != nil {
				return nil, err
			}
		}
		sb.WriteByte(')')
	}

	return args, nil
}

func (q *Query) writeLimit(sb *strings.Builder, d Dialect) {
	var numBuf [20]byte
	if d == SQLServer {
		if q.offset > 0 {
			sb.WriteString(" offset ")
			sb.Write(strconv.AppendInt(numBuf[:0], int64(q.offset), 10))
			sb.WriteString(" rows")
			if q.hasLimit {
				sb.WriteString(" fetch next ")
				sb.Write(strconv.AppendInt(numBuf[:0], int64(q.limit), 10))
				sb.WriteString(" rows only")
			}
		}
		return
	}
	switch {
	case q.hasLimit && q.offset > 0:
		sb.WriteString(" limit ")
		sb.Write(strconv.AppendInt(numBuf[:0], int64(q.limit), 10))
		sb.WriteString(" offset ")
		sb.Write(strconv.AppendInt(numBuf[:0], int64(q.offset), 10))
	case q.hasLimit:
		sb.WriteString(" limit ")
		sb.Write(strconv.AppendInt(numBuf[:0], int64(q.limit), 10))
	case q.offset > 0 && d == SQLite:
		sb.WriteString(" limit -1 offset ")
		sb.Write(strconv.AppendInt(numBuf[:0], int64(q.offset), 10))
	case q.offset > 0 && (d == MySQL || d == MariaDB):
		sb.WriteString(" limit 18446744073709551615 offset ")
		sb.Write(strconv.AppendInt(numBuf[:0], int64(q.offset), 10))
	case q.offset > 0:
		sb.WriteString(" offset ")
		sb.Write(strconv.AppendInt(numBuf[:0], int64(q.offset), 10))
	}
}

func (q *Query) limitSQL(d Dialect) string {
	if !q.hasLimit && q.offset <= 0 {
		return ""
	}
	var sb strings.Builder
	q.writeLimit(&sb, d)

	return sb.String()
}

func (q *Query) writeLock(sb *strings.Builder, d Dialect) {
	if q.lock == "" || d == SQLite || d == SQLServer {
		return
	}
	switch {
	case q.lock == "update":
		sb.WriteString(" for update")
	case d == MariaDB:
		sb.WriteString(" lock in share mode")
	default:
		sb.WriteString(" for share")
	}
	if q.wait != "" {
		sb.WriteByte(' ')
		sb.WriteString(q.wait)
	}
}

func sqlServerLockHint(lock, wait string) string {
	switch {
	case lock == "update" && wait == "skip locked":
		return " with (rowlock, updlock, readpast)"
	case lock == "update" && wait == "nowait":
		return " with (rowlock, xlock, nowait)"
	case lock == "update":
		return " with (rowlock, xlock)"
	case wait == "skip locked":
		return " with (rowlock, holdlock, readpast)"
	case wait == "nowait":
		return " with (rowlock, holdlock, nowait)"
	default:
		return " with (rowlock, holdlock)"
	}
}

// source returns where the query's rows come from. A query reads every
// column when it names none, or only whole tables, as in posts.*.
func (q *Query) source(conn *DB) source {
	every := true
	for _, col := range q.columns {
		if col.sql == nil {
			if !col.wildcard() {
				every = false
				break
			}
			continue
		}
		expr, _ := col.sql(conn)
		if expr.SQL != "*" && !strings.HasSuffix(expr.SQL, ".*") {
			every = false
			break
		}
	}

	return source{table: q.table, everyColumn: every, keys: q.keys}
}

// query runs the query on conn, holding a transaction's level as kind, and
// returns its rows and where they come from.
func (q *Query) query(ctx context.Context, kind holdKind) (*rows, source, error) {
	conn := q.conn(ctx)
	sql, args, err := q.compileSelect(conn)
	if err != nil {
		return nil, source{}, err
	}
	rows, err := conn.rows(ctx, kind, conn.rebind(sql), args...)

	return rows, q.source(conn), err
}

// Get executes the query and returns every matching row scanned as T:
//
//	users, err := db.Table("users").WhereGt("votes", 100).OrderBy("name").Get[User](ctx)
func (q *Query) Get[T any](ctx context.Context) ([]T, error) {
	rows := []T{}
	err := q.GetInto(ctx, &rows)

	return rows, err
}

// GetInto executes the query and scans every matching row into dst, which must
// be a pointer to a slice of structs or scalar values. GetInto panics if dst
// is not a pointer to a slice.
func (q *Query) GetInto(ctx context.Context, dst any) error {
	rows, source, err := q.query(ctx, statementHold)
	if err != nil {
		return err
	}

	return scanAll(rows, dst, source)
}

// First executes the query with a limit of 1 and returns the first matching
// row scanned as T. If no row matches, First returns a [*NotFoundError], which
// maps to HTTP 404:
//
//	user, err := db.Table("users").WhereEq("email", email).First[User](ctx)
func (q *Query) First[T any](ctx context.Context) (T, error) {
	var value T
	err := q.FirstInto(ctx, &value)

	return value, err
}

// FirstInto executes the query with a limit of 1 and scans the first matching
// row into dst, which must be a pointer to a struct or scalar value. If no row
// matches, FirstInto returns a [*NotFoundError], which maps to HTTP 404.
func (q *Query) FirstInto(ctx context.Context, dst any) error {
	rows, source, err := q.Limit(1).query(ctx, statementHold)
	if err != nil {
		return err
	}

	return scanOne(rows, dst, source)
}

// Find looks up the row whose id column equals id and returns it scanned as T.
// If no row matches, Find returns a [*NotFoundError]:
//
//	user, err := db.Table("users").Find[User](ctx, 42)
func (q *Query) Find[T any](ctx context.Context, id any) (T, error) {
	var value T
	err := q.FindInto(ctx, &value, id)

	return value, err
}

// FindInto looks up the row whose id column equals id and scans it into dst.
// If no row matches, FindInto returns a [*NotFoundError].
func (q *Query) FindInto(ctx context.Context, dst any, id any) error {
	return q.grouped().Where(q.qualify("id"), "=", id).FirstInto(ctx, dst)
}

// grouped returns q with its conditions in parentheses, so a condition
// added after them applies to every row they match, even when they use or.
func (q *Query) grouped() *Query {
	if len(q.wheres) == 0 {
		return q
	}
	c := q.clone()
	c.wheres = []condition{{boolean: "and", sql: parenthesized(q.wheres)}}
	c.scope = nil

	return c
}

// qualify prefixes a column with the table, or its alias, when the query
// joins other tables and the column doesn't name a table of its own.
func (q *Query) qualify(column string) string {
	if len(q.joins) == 0 || strings.Contains(column, ".") {
		return column
	}

	return q.alias() + "." + column
}

// Sole returns the sole matching row scanned as T. It returns a
// [*NotFoundError] when no rows match and a [*MultipleRowsError] when more
// than one row matches:
//
//	user, err := db.Table("users").WhereEq("email", email).Sole[User](ctx)
func (q *Query) Sole[T any](ctx context.Context) (T, error) {
	var value T
	err := q.SoleInto(ctx, &value)

	return value, err
}

// SoleInto scans the sole matching row into dst, which must be a pointer. It
// returns a [*NotFoundError] when no rows match, a [*MultipleRowsError] when
// more than one row matches, and panics if dst is not a pointer.
func (q *Query) SoleInto(ctx context.Context, dst any) error {
	target := reflect.ValueOf(dst)
	if target.Kind() != reflect.Pointer {
		panic(fmt.Sprintf("db: Sole needs a pointer, but it was given %T", dst))
	}

	rows := reflect.New(reflect.SliceOf(target.Elem().Type()))
	if err := q.Limit(2).GetInto(ctx, rows.Interface()); err != nil {
		return err
	}
	switch rows.Elem().Len() {
	case 0:
		return &NotFoundError{Table: q.table}
	case 1:
		target.Elem().Set(rows.Elem().Index(0))
		return nil
	}

	return &MultipleRowsError{Table: q.table}
}

// Value fetches a single column from the first matching row and returns it as
// V. If no row matches, Value returns a [*NotFoundError]. Use a pointer type
// such as *string when the column may be NULL:
//
//	email, err := db.Table("users").Where("name", "=", "Taylor").Value[string](ctx, "email")
func (q *Query) Value[V any](ctx context.Context, column string) (V, error) {
	return q.only(column).First[V](ctx)
}

// Pluck fetches a single column from every matching row and returns the values
// as a slice of V:
//
//	titles, err := db.Table("posts").OrderBy("title").Pluck[string](ctx, "title")
func (q *Query) Pluck[V any](ctx context.Context, column string) ([]V, error) {
	return q.only(column).Get[V](ctx)
}

// only returns the query that reads column of q's rows. Each query of a
// union reads the columns it selects, so a union's column is read from
// its rows, which name it without a table, and the union's order and
// limit move outside them. The union's rows name each column once, and
// the pluck reads the one that the first query selects for column.
func (q *Query) only(column string) *Query {
	if len(q.unions) == 0 {
		return q.Reselect(column)
	}

	inner := q.clone()
	inner.orders, inner.limit, inner.hasLimit, inner.offset = nil, 0, false, 0
	inner.columns = slices.Clone(unique(inner.columns))
	wildcard := slices.ContainsFunc(inner.columns, selected.wildcard)
	name := func(column string) string {
		i := inner.unionIndex(column)
		if i < 0 {
			return withoutTable(column)
		}
		if inner.columns[i].output() == "" || wildcard {
			inner.columns[i] = inner.columns[i].as("laravel_value_" + strconv.Itoa(i))
		}
		return inner.columns[i].output()
	}

	outer := TableSub(inner, "laravel_union").Select(name(column))
	outer.db = q.db
	for _, o := range q.orders {
		if o.column == "" {
			outer = outer.order(o)
		} else {
			outer = outer.orderBy(name(o.column), o.desc)
		}
	}
	outer.limit, outer.hasLimit, outer.offset = q.limit, q.hasLimit, q.offset

	return outer
}

// Exists reports whether at least one row matches the query.
func (q *Query) Exists(ctx context.Context) (bool, error) {
	conn := q.conn(ctx)
	var sql string
	var args []any
	var err error
	if len(q.unions) > 0 {
		sql, args, err = q.compileSelect(conn)
		if conn.dialect == SQLServer {
			sql = "select top (1) 1 from (" + sql + ") as [laravel_union]"
		} else {
			sql = "select 1 from (" + sql + ") as laravel_union limit 1"
		}
	} else {
		c := q.clone()
		c.columns, c.orders, c.keys = []selected{unnamed(fixed("1"))}, nil, nil
		sql, args, err = c.Limit(1).compileSelect(conn)
	}
	if err != nil {
		return false, err
	}

	rows, err := conn.rows(ctx, statementHold, conn.rebind(sql), args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	exists := rows.Next()

	return exists, rows.Err()
}

// Count returns the number of matching rows. When the query uses
// [Query.GroupBy], [Query.Distinct], [Query.Limit], or [Query.Union], Count
// returns the number of rows the query itself would produce (such as the number
// of groups).
func (q *Query) Count(ctx context.Context) (int, error) {
	return aggregated[int](ctx, q, "count(*)", "")
}

// CountDistinct returns the number of distinct non-null values in column across
// matching rows:
//
//	buyers, err := db.Table("orders").CountDistinct(ctx, "user_id")
func (q *Query) CountDistinct(ctx context.Context, column string) (int, error) {
	return aggregated[int](ctx, q, "count(distinct %s)", column)
}

// Sum returns the sum of column across matching rows as V, or 0 when no rows
// match:
//
//	votes, err := db.Table("posts").Where("user_id", "=", 42).Sum[int64](ctx, "votes")
//
// Scan decimal columns into a [numeric.Decimal] to preserve exact precision.
func (q *Query) Sum[V any](ctx context.Context, column string) (V, error) {
	return aggregated[V](ctx, q, "coalesce(sum(%s), 0)", column)
}

// Avg returns the average of column across matching rows as V. Because an empty
// result averages to SQL NULL, use a pointer type such as *float64 when no rows
// may match.
func (q *Query) Avg[V any](ctx context.Context, column string) (V, error) {
	format := "avg(%s)"
	if q.conn(ctx).dialect == SQLServer {
		format = "avg(cast(%s as float))"
	}

	return aggregated[V](ctx, q, format, column)
}

// Min returns the minimum value of column across matching rows as V. Use a
// pointer type when no rows may match so SQL NULL scans as nil.
func (q *Query) Min[V any](ctx context.Context, column string) (V, error) {
	return aggregated[V](ctx, q, "min(%s)", column)
}

// Max returns the maximum value of column across matching rows as V. Use a
// pointer type when no rows may match so SQL NULL scans as nil:
//
//	highest, err := db.Table("posts").Max[*int64](ctx, "votes")
func (q *Query) Max[V any](ctx context.Context, column string) (V, error) {
	return aggregated[V](ctx, q, "max(%s)", column)
}

func aggregated[V any](ctx context.Context, q *Query, format, column string) (V, error) {
	var value V
	err := q.aggregate(ctx, format, column, &value)

	return value, err
}

// aggregate runs the function that format writes, with column in place of
// its %s, over the matching rows. A query that groups, reads distinct rows,
// filters groups with having, limits them, has a union, or locks rows on a
// database with row locks is aggregated as a subquery.
func (q *Query) aggregate(ctx context.Context, format, column string, dst any) error {
	conn := q.conn(ctx)
	c := q.clone()
	c.orders, c.keys = nil, nil

	// outer is the aggregate over c's rows as a subquery, or "" when c
	// selects the aggregate itself.
	var outer string
	switch {
	case len(q.groups) > 0 || len(q.havings) > 0 || q.distinct || q.hasLimit || q.offset > 0 || len(q.unions) > 0:
		if conn.dialect != SQLServer || q.hasLimit || q.offset > 0 {
			c.orders = q.orders
		}
		var err error
		if outer, err = c.derivedAggregate(ctx, conn, format, column); err != nil {
			return err
		}
	case q.lock != "" && conn.dialect != SQLite:
		outer = format
		if column == "" {
			c.columns = []selected{unnamed(fixed("1 as " + conn.dialect.Quote("laravel_one")))}
			break
		}
		columnSQL, err := conn.dialect.column(column)
		if err != nil {
			return err
		}
		value := conn.dialect.Quote("laravel_value")
		c.columns = []selected{unnamed(fixed(columnSQL + " as " + value))}
		outer = fmt.Sprintf(format, value)
	default:
		fn := format
		if column != "" {
			columnSQL, err := conn.dialect.column(column)
			if err != nil {
				return err
			}
			fn = fmt.Sprintf(format, columnSQL)
		}
		c.columns = []selected{unnamed(fixed(fn))}
	}
	var (
		sql  string
		args []any
		err  error
	)
	if outer != "" && conn.dialect == SQLServer && c.limitPer != "" && (c.hasLimit || c.offset > 0) {
		sql, args, err = c.compileLimitPer(conn, false)
	} else {
		sql, args, err = c.compileSelect(conn)
	}
	if err != nil {
		return err
	}
	if outer != "" {
		sql = "select " + outer + " from (" + sql + ") as laravel_aggregate"
	}

	rows, err := conn.rows(ctx, statementHold, conn.rebind(sql), args...)
	if err != nil {
		return err
	}

	return scanOne(rows, dst, source{table: q.table})
}

// derivedAggregate sets the columns of q, a query whose rows an aggregate
// reads as a derived table, and returns the aggregate of column over them.
// The derived table names each column once, and the aggregate reads the
// column that the query selects for column: posts.id, not users.id. A
// column the query doesn't select is added when that keeps the rows the
// aggregate reads the same.
func (q *Query) derivedAggregate(ctx context.Context, conn *DB, format, column string) (string, error) {
	d := conn.dialect
	if column == "" && len(q.columns) == 0 && len(q.havings) == 0 && !q.distinct && len(q.unions) == 0 {
		// A row or group counts once whatever it reads, and reading
		// every column fails on a grouped query.
		q.columns = []selected{unnamed(fixed("1 as " + d.Quote("laravel_one")))}
		return format, nil
	}

	covered, wildcard := q.covers(column), len(q.columns) == 0 || slices.ContainsFunc(q.columns, selected.wildcard)
	if err := q.expandWildcards(ctx, conn); err != nil {
		return "", err
	}
	q.columns = unique(q.columns)
	if column == "" {
		return format, nil
	}

	byName := func(name string) (string, error) {
		sql, err := d.column(name)
		return fmt.Sprintf(format, sql), err
	}
	i, added := q.unionIndex(column), false
	// Max, min, and a count of distinct values are the same however many
	// times a value repeats.
	repeatable := strings.HasPrefix(format, "max(") || strings.HasPrefix(format, "min(") || strings.HasPrefix(format, "count(distinct")
	unqualified := qualifier(column) == ""
	switch {
	case i >= 0:
	case q.unnamedItems():
		// The column may be an alias of raw SQL, such as "sum(votes) as
		// votes", which the rows name without a table.
		return byName(withoutTable(column))
	case len(q.unions) > 0 && (covered || unqualified):
		// Each query of the union reads the same columns, which the
		// union's rows name without a table.
		return byName(withoutTable(column))
	case len(q.unions) > 0:
		return "", fmt.Errorf("db: the aggregate reads %s from the rows of a union, but the union doesn't select it: select it in each query", column)
	case covered || !q.distinct && len(q.groups) == 0 || slices.Contains(q.groups, column) ||
		q.distinct && repeatable && len(q.groups) == 0 && !q.hasLimit && q.offset == 0:
		if len(q.columns) == 0 && q.distinct {
			// Distinct rows stay rows of every column. MySQL refuses * beside
			// another column, so it reads the table's columns by name.
			q.columns = []selected{named("*")}
			if d == MySQL || d == MariaDB || d == SQLServer {
				q.columns = []selected{named(q.alias() + ".*")}
			}
		}
		q.columns = append(q.columns, named(column))
		i, added = len(q.columns)-1, true
	case unqualified:
		return byName(column)
	default:
		return "", fmt.Errorf("db: the aggregate reads %s from the query's distinct or grouped rows, but the query doesn't select it: select it", column)
	}

	// A column added to the select list, or one beside a whole table, may
	// share its name with another column, and a JSON path has none.
	if added || wildcard || q.columns[i].output() == "" {
		q.columns = slices.Clone(q.columns)
		q.columns[i] = q.columns[i].as("laravel_value")
	}

	return byName(q.columns[i].output())
}

// withoutTable returns column without its table, as votes for posts.votes,
// keeping a JSON path, as in options->language.
func withoutTable(column string) string {
	name, path := column, ""
	if i := strings.Index(column, "->"); i >= 0 {
		name, path = column[:i], column[i:]
	}

	return name[strings.LastIndex(name, ".")+1:] + path
}

// ChunkByID iterates over matching rows in slices of at most size, ordered by
// ascending key. Because each page filters past the previous page's last key,
// the loop body can safely update or delete rows without skipping records:
//
//	inactive := db.Table("users").Where("active", "=", false)
//	for users, err := range inactive.ChunkByID[User](ctx, 100, "id") {
//		if err != nil {
//			return err
//		}
//		// ...
//	}
//
// Each page reads key alongside the query's columns, so T needs no field for
// it, and a joined table's column of the same name can't stand in for it. On
// joined queries, an unqualified key resolves against the base table; qualify
// it (such as "posts.id") to key on another table. ChunkByID replaces any existing
// ORDER BY clauses while respecting the query's overall limit and offset.
// Breaking out of the loop stops fetching further pages.
func (q *Query) ChunkByID[T any](ctx context.Context, size int, key string) iter.Seq2[[]T, error] {
	return q.ChunkByIDFunc(ctx, size, key, getRows[T])
}

// ChunkByIDFunc iterates in key-ordered pages like [Query.ChunkByID], calling
// get to load each page's rows. get reads the page with [Query.Get], which
// records each row's key, and may return fewer rows than Get read.
func (q *Query) ChunkByIDFunc[T any](ctx context.Context, size int, key string, get func(context.Context, *Query) ([]T, error)) iter.Seq2[[]T, error] {
	return q.chunkByID(ctx, size, key, false, get)
}

// ChunkByIDDesc iterates over matching rows in slices of at most size in
// descending key order, otherwise behaving like [Query.ChunkByID].
func (q *Query) ChunkByIDDesc[T any](ctx context.Context, size int, key string) iter.Seq2[[]T, error] {
	return q.chunkByID(ctx, size, key, true, getRows[T])
}

// ChunkByIDDescFunc iterates in descending key-ordered pages like
// [Query.ChunkByIDDesc], calling get to load each page's rows.
func (q *Query) ChunkByIDDescFunc[T any](ctx context.Context, size int, key string, get func(context.Context, *Query) ([]T, error)) iter.Seq2[[]T, error] {
	return q.chunkByID(ctx, size, key, true, get)
}

func (q *Query) chunkByID[T any](ctx context.Context, size int, key string, desc bool, get func(context.Context, *Query) ([]T, error)) iter.Seq2[[]T, error] {
	return func(yield func([]T, error) bool) {
		base := q.grouped()
		column := q.qualify(key)
		after := ">"
		if desc {
			after = "<"
		}
		types := keyTypes(q, reflect.TypeFor[T](), []string{column})
		var last any
		for n := range pageSizes(size, q.limit, q.hasLimit) {
			page := base.clone()
			page.orders = nil
			page = page.Limit(n).orderBy(column, desc)
			if last != nil {
				// The key condition already skips the rows before this page.
				page = page.Offset(0).Where(column, after, last)
			}
			keys := &pageKeys{columns: []string{column}, types: types}
			page.keys = keys

			rows, err := get(ctx, page)
			if err != nil {
				yield(nil, err)
				return
			}
			read := len(keys.rows)
			if read == 0 && len(rows) > 0 {
				_, err = rowKeys("ChunkByID", keys, rows)
				yield(nil, err)
				return
			}
			if read == 0 {
				return
			}
			// The next page starts after the last row the database returned,
			// whichever of them get returns.
			if last = keys.rows[read-1][0]; last == nil {
				yield(nil, fmt.Errorf("db: ChunkByID pages by %s, but a row holds NULL in it: page by a column that can't be NULL", key))
				return
			}
			if len(rows) > 0 && !yield(rows, nil) || read < n {
				return
			}
		}
	}
}

// pageSizes yields the size of each page, at most size, until the pages
// hold limit rows, when the query has a limit.
func pageSizes(size int, limit int, hasLimit bool) iter.Seq[int] {
	return func(yield func(int) bool) {
		remaining := math.MaxInt
		if hasLimit {
			remaining = limit
		}
		for n := min(size, remaining); n > 0 && yield(n); n = min(size, remaining) {
			remaining -= n
		}
	}
}

// LazyByID fetches rows in pages of size like [Query.ChunkByID] and yields
// each row individually.
func (q *Query) LazyByID[T any](ctx context.Context, size int, key string) iter.Seq2[T, error] {
	return rowByRow(q.ChunkByID[T](ctx, size, key))
}

// LazyByIDDesc fetches rows in descending pages of size like
// [Query.ChunkByIDDesc] and yields each row individually.
func (q *Query) LazyByIDDesc[T any](ctx context.Context, size int, key string) iter.Seq2[T, error] {
	return rowByRow(q.ChunkByIDDesc[T](ctx, size, key))
}

// rowByRow yields each row of each page.
func rowByRow[T any](pages iter.Seq2[[]T, error]) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		for rows, err := range pages {
			if err != nil {
				var zero T
				yield(zero, err)
				return
			}
			for _, row := range rows {
				if !yield(row, nil) {
					return
				}
			}
		}
	}
}

// Chunk iterates over matching rows in slices of at most size using LIMIT and
// OFFSET in the query's existing order:
//
//	for emails, err := range db.Table("users").Select("email").OrderBy("id").Chunk[string](ctx, 100) {
//		// ...
//	}
//
// Chunk yields an error if the query has no ORDER BY clause or if size is less
// than 1. If the loop body modifies columns that affect which rows match, use
// [Query.ChunkByID] instead so rows are not skipped. The query's own limit and
// offset still apply.
func (q *Query) Chunk[T any](ctx context.Context, size int) iter.Seq2[[]T, error] {
	return q.ChunkFunc(ctx, size, getRows[T])
}

// ChunkFunc iterates in offset-based pages like [Query.Chunk], calling get to
// load each page's rows.
func (q *Query) ChunkFunc[T any](ctx context.Context, size int, get func(context.Context, *Query) ([]T, error)) iter.Seq2[[]T, error] {
	return func(yield func([]T, error) bool) {
		switch {
		case len(q.orders) == 0:
			yield(nil, errors.New("db: Chunk needs an order, so the pages don't overlap: add OrderBy, or use ChunkByID"))
			return
		case size < 1:
			yield(nil, fmt.Errorf("db: Chunk needs a size of at least 1, but it was given %d", size))
			return
		}

		offset := q.offset
		for n := range pageSizes(size, q.limit, q.hasLimit) {
			rows, err := get(ctx, q.Offset(offset).Limit(n))
			if err != nil {
				yield(nil, err)
				return
			}
			if len(rows) > 0 && !yield(rows, nil) || len(rows) < n {
				return
			}
			offset += n
		}
	}
}

// Cursor executes the query once and streams matching rows one at a time
// scanned into T without loading the entire result set into memory:
//
//	for email, err := range db.Table("subscribers").Select("email").Cursor[string](ctx) {
//		if err != nil {
//			return err
//		}
//		// Send the newsletter.
//	}
//
// Cursor holds a database connection open until iteration ends, so keep slow
// work out of the loop. Inside a transaction, running another query while
// iterating fails with [ErrCursorOpen] because the cursor holds the
// transaction's connection.
func (q *Query) Cursor[T any](ctx context.Context) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		rows, source, err := q.query(ctx, cursorHold)
		yieldRows(rows, source, err, yield)
	}
}

// yieldRows scans each of rows into a T and yields it, until yield returns
// false. It yields err alone when the query failed.
func yieldRows[T any](rows *rows, source source, err error, yield func(T, error) bool) {
	var zero T
	if err != nil {
		yield(zero, err)
		return
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		yield(zero, err)
		return
	}
	var planBuf scanPlan
	hasPlan, err := resolvePlanInto(&planBuf, reflect.TypeFor[T](), rows.db.dialect, columns, source)
	if err != nil {
		yield(zero, err)
		return
	}
	var plan *scanPlan
	var dests []any
	var discard any
	if hasPlan {
		plan = &planBuf
		dests = make([]any, len(columns))
	}
	for rows.Next() {
		var row T
		if err := scanRowPlan(rows, plan, dests, &discard, reflect.ValueOf(&row).Elem(), nil); err != nil {
			yield(zero, err)
			return
		}
		if !yield(row, nil) {
			return
		}
	}
	if err := rows.Err(); err != nil {
		yield(zero, err)
	}
}
