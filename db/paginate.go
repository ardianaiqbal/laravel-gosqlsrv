package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.laravel.com/pagination"
)

// Paginate fetches the requested page of rows scanned into T along with the
// total count of matching rows so the paginator can generate numbered page
// links:
//
//	subscribers, err := db.Table("subscribers").OrderBy("email").Paginate[Subscriber](ctx, r.Page(15))
//
// Add a deterministic [Query.OrderBy] so rows stay on consistent pages.
// Paginate applies the page's limit and offset to the row query while ignoring
// them for the total count.
func (q *Query) Paginate[T any](ctx context.Context, page pagination.Page) (*pagination.Paginator[T], error) {
	return q.PaginateFunc(ctx, page, getRows[T])
}

// PaginateFunc paginates like [Query.Paginate], calling get to load the page's
// rows from the bounded query. Higher-level packages such as model pass a
// custom loader to hydrate models and eager-loaded relationships.
func (q *Query) PaginateFunc[T any](ctx context.Context, page pagination.Page, get func(context.Context, *Query) ([]T, error)) (*pagination.Paginator[T], error) {
	counted := q.clone()
	counted.limit, counted.hasLimit, counted.offset = 0, false, 0
	total, err := counted.Count(ctx)
	if err != nil {
		return nil, err
	}

	items := []T{}
	if offset := page.Offset(); offset < total {
		if items, err = get(ctx, q.Offset(offset).Limit(max(page.Size, 1))); err != nil {
			return nil, err
		}
	}

	return pagination.New(items, total, page), nil
}

// SimplePaginate fetches the requested page of rows scanned into T plus one
// extra row to determine whether a next page exists, avoiding a full count
// query. Use SimplePaginate for large tables or "load more" interfaces.
func (q *Query) SimplePaginate[T any](ctx context.Context, page pagination.Page) (*pagination.SimplePaginator[T], error) {
	return q.SimplePaginateFunc(ctx, page, getRows[T])
}

// SimplePaginateFunc paginates like [Query.SimplePaginate], calling get to load
// the page's rows from the bounded query.
func (q *Query) SimplePaginateFunc[T any](ctx context.Context, page pagination.Page, get func(context.Context, *Query) ([]T, error)) (*pagination.SimplePaginator[T], error) {
	items, err := get(ctx, q.Offset(page.Offset()).Limit(max(page.Size, 1)+1))
	if err != nil {
		return nil, err
	}

	return pagination.NewSimple(items, page), nil
}

// CursorPaginate fetches the page of rows after page.Cursor (or before it for a
// backward cursor) scanned into T. Each page encodes cursors for its first and
// last rows from the values of the query's ordered columns:
//
//	posts, err := db.Table("posts").Latest("created_at").Latest("id").CursorPaginate[Post](ctx, r.Page(15))
//
// Because cursor pagination filters by column values rather than skipping rows
// with an offset, deep pages remain fast and concurrent inserts do not cause
// rows to shift between pages. Order by non-null columns that uniquely identify
// each row, such as a timestamp followed by id; a query with no order defaults
// to id. Each page reads the ordered columns alongside the query's columns,
// so T needs no field for them, and raw SQL orders or select aliases are
// rejected with an error. If page.Cursor
// does not match the query's order or holds an invalid value for a column,
// CursorPaginate falls back to the first page.
func (q *Query) CursorPaginate[T any](ctx context.Context, page pagination.Page) (*pagination.CursorPaginator[T], error) {
	return q.CursorPaginateFunc(ctx, page, getRows[T])
}

// CursorPaginateFunc paginates like [Query.CursorPaginate], calling get to load
// the page's rows from the cursor-filtered query. get reads them with
// [Query.Get], which records each row's ordered columns for the cursors, and
// returns them in the order Get read them.
func (q *Query) CursorPaginateFunc[T any](ctx context.Context, page pagination.Page, get func(context.Context, *Query) ([]T, error)) (*pagination.CursorPaginator[T], error) {
	orders := q.orders
	if len(orders) == 0 {
		orders = q.OrderBy(q.qualify("id")).orders
	}
	for _, o := range orders {
		if o.column == "" {
			raw, _ := o.sql(q.conn(ctx))
			return nil, fmt.Errorf("db: CursorPaginate orders by columns only, but the query orders by %s", raw.SQL)
		}
	}

	cursor := page.Cursor
	if !cursorFits(q, cursor, orders, reflect.TypeFor[T]()) {
		cursor = pagination.Cursor{}
	}
	size := max(page.Size, 1)
	rows, keys, err := cursorRows(ctx, q, orders, cursor, size, get)
	if FailureOf(err) == InvalidValue && !cursor.IsZero() {
		cursor = pagination.Cursor{}
		rows, keys, err = cursorRows(ctx, q, orders, cursor, size, get)
	}
	if err != nil {
		return nil, err
	}
	backwards := !cursor.IsZero() && cursor.Before
	page.Cursor = cursor

	hasMore := len(rows) > size
	if hasMore {
		rows, keys = rows[:size], keys[:size]
	}
	if backwards {
		slices.Reverse(rows)
		slices.Reverse(keys)
	}

	values := make([]map[string]any, len(rows))
	for i, row := range keys {
		if values[i], err = cursorValues(row, orders); err != nil {
			return nil, err
		}
	}

	// A page read back from a cursor always has a page after it, and a page
	// read forward from one always has a page before it.
	var previous, next pagination.Cursor
	if len(rows) > 0 {
		if !cursor.IsZero() && (!backwards || hasMore) {
			previous = pagination.Cursor{Values: values[0], Before: true}
		}
		if backwards || hasMore {
			next = pagination.Cursor{Values: values[len(values)-1]}
		}
	}

	return pagination.NewCursor(rows, page, previous, next), nil
}

// cursorFits reports whether the cursor holds a value for each ordered
// column that the row's field for it can hold. A cursor arrives in a URL
// that anyone may edit, and a value that doesn't fit, such as "abc" for an
// integer ID, fails the query on some databases, so it reads the first
// page instead.
func cursorFits(q *Query, cursor pagination.Cursor, orders []order, row reflect.Type) bool {
	var fields []Field
	if !scansWhole(row) {
		fields = Fields(row)
	}

	for _, o := range orders {
		value, ok := cursor.Values[o.column]
		if !ok {
			return false
		}
		if fields == nil {
			if !fits(value, row) {
				return false
			}
			continue
		}
		// Another table's column has no field of the row's type to check.
		if !q.ownColumn(o.column) {
			continue
		}
		column := withoutTable(o.column)
		// A row without the column's field fails later, with an error that names it.
		if i := slices.IndexFunc(fields, func(f Field) bool { return f.Column == column }); i >= 0 && !fits(value, row.FieldByIndex(fields[i].Index).Type) {
			return false
		}
	}

	return true
}

// fits reports whether a field of type t can hold a cursor's value, which
// ParseCursor read as a bool, an int64, a uint64, a float64, a string, a
// []byte, or a time.Time. An integer must fit in an int64, which every
// driver binds.
func fits(value any, t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(scannerType) {
		return reflect.New(t).Interface().(sql.Scanner).Scan(value) == nil
	}
	if textual(t) {
		text, ok := value.(string)
		return ok && reflect.New(t).Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(text)) == nil
	}

	value, err := driver.DefaultParameterConverter.ConvertValue(value)
	if err != nil {
		return false
	}
	switch value := value.(type) {
	case int64:
		switch t.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return !reflect.Zero(t).OverflowInt(value)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return value >= 0 && !reflect.Zero(t).OverflowUint(uint64(value))
		case reflect.Float32, reflect.Float64:
			return true
		}
	case float64:
		return t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64
	case string:
		return t.Kind() == reflect.String
	case bool:
		return t.Kind() == reflect.Bool
	case []byte:
		return t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8
	case time.Time:
		return t == timeType
	}

	return false
}

// cursorRows reads the rows of the page past cursor, and one more, with
// the values of each row's ordered columns. A cursor's value may fit the
// row's field, as "abc" fits a string, but not the column, such as a
// PostgreSQL uuid, which fails the query with an InvalidValue. On
// PostgreSQL, a failed query aborts the transaction it's in, so the query
// runs in a savepoint there, and the transaction carries on when it fails.
func cursorRows[T any](ctx context.Context, q *Query, orders []order, cursor pagination.Cursor, size int, get func(context.Context, *Query) ([]T, error)) ([]T, [][]any, error) {
	page := q.cursorPage(orders, cursor, !cursor.IsZero() && cursor.Before, size)
	columns := make([]string, len(orders))
	for i, o := range orders {
		columns[i] = o.column
	}
	keys := &pageKeys{columns: columns, types: keyTypes(q, reflect.TypeFor[T](), columns)}
	page.keys = keys

	var rows []T
	var err error
	conn := q.conn(ctx)
	if cursor.IsZero() || conn.tx == nil || conn.dialect != Postgres || conn.guarded() {
		if !cursor.IsZero() && conn.tx != nil && conn.dialect == SQLServer {
			ok, checkErr := sqlServerCursorFits(ctx, conn, q, orders, cursor)
			if checkErr != nil {
				return nil, nil, checkErr
			}
			if !ok {
				return nil, nil, &QueryError{Failure: InvalidValue, Err: errors.New("db: cursor value does not match SQL Server column type")}
			}
		}
		rows, err = get(ctx, page)
	} else {
		err = conn.transaction(ctx, func(savepoint *DB) error {
			var err error
			rows, err = get(savepoint.Context(ctx), page.On(savepoint))
			return err
		})
	}
	if err != nil {
		return nil, nil, err
	}
	values, err := rowKeys("CursorPaginate", keys, rows)

	return rows, values, err
}

func sqlServerCursorFits(ctx context.Context, conn *DB, q *Query, orders []order, cursor pagination.Cursor) (bool, error) {
	meta := q.clone()
	meta.wheres, meta.groups, meta.havings, meta.orders, meta.keys, meta.unions = nil, nil, nil, nil, nil, nil
	meta.lock, meta.wait, meta.offset, meta.limitPer = "", "", 0, ""
	meta.hasLimit, meta.limit = true, 0
	meta.columns = make([]selected, len(orders))
	for i, o := range orders {
		meta.columns[i] = named(o.column)
	}

	r, _, err := meta.query(ctx, statementHold)
	if err != nil {
		return true, nil
	}
	types, typesErr := r.ColumnTypes()
	_ = r.Close()
	if typesErr != nil || len(types) != len(orders) {
		return true, nil
	}

	var checks []string
	var args []any
	for i, o := range orders {
		val, ok := cursor.Values[o.column]
		if !ok || isNilValue(val) {
			continue
		}
		castType := sqlServerCastType(types[i].DatabaseTypeName())
		if castType == "" {
			continue
		}
		checks = append(checks, "try_cast(? as "+castType+") is not null")
		args = append(args, val)
	}
	if len(checks) == 0 {
		return true, nil
	}

	checkRows, err := conn.rows(ctx, statementHold, conn.rebind("select case when "+strings.Join(checks, " and ")+" then 1 else 0 end"), args...)
	if err != nil {
		return false, err
	}
	var valid int
	if err := scanOne(checkRows, &valid, source{table: q.table}); err != nil {
		return false, err
	}

	return valid == 1, nil
}

func sqlServerCastType(dbType string) string {
	switch strings.ToUpper(dbType) {
	case "DATE":
		return "date"
	case "DATETIME":
		return "datetime"
	case "DATETIME2":
		return "datetime2"
	case "DATETIMEOFFSET":
		return "datetimeoffset"
	case "SMALLDATETIME":
		return "smalldatetime"
	case "TIME":
		return "time"
	case "UNIQUEIDENTIFIER":
		return "uniqueidentifier"
	case "INT":
		return "int"
	case "BIGINT":
		return "bigint"
	case "SMALLINT":
		return "smallint"
	case "TINYINT":
		return "tinyint"
	case "BIT":
		return "bit"
	case "DECIMAL", "NUMERIC":
		return "decimal(38, 10)"
	case "FLOAT":
		return "float"
	case "REAL":
		return "real"
	case "MONEY":
		return "money"
	case "SMALLMONEY":
		return "smallmoney"
	default:
		return ""
	}
}

// cursorPage returns q limited to one row more than a page, past cursor in
// the order, or before it when backwards, which reads the order reversed.
func (q *Query) cursorPage(orders []order, cursor pagination.Cursor, backwards bool, size int) *Query {
	page := q.grouped().clone()
	if !cursor.IsZero() {
		page = everyQuery(q, func(g *Query) *Query { return past(g, orders, cursor.Values, backwards) })
	}

	page.orders = nil
	for _, o := range orders {
		page = page.orderBy(o.column, o.desc != backwards)
	}
	page.offset = 0

	return page.Limit(size + 1)
}

// everyQuery returns q with the conditions that add adds, in parentheses,
// on q and on each query of its unions, nested ones too, since the order
// a cursor follows applies to every row of a union. A query's own limit
// picks its rows before the cursor leaves some out, so such a query is read
// as a subquery.
func everyQuery(q *Query, add func(g *Query) *Query) *Query {
	c := q.grouped().WhereGroup(add)
	if len(c.unions) > 0 {
		c.unions = slices.Clone(c.unions)
		for i, u := range c.unions {
			member := u.query
			if member.hasLimit || member.offset > 0 {
				member = TableSub(member, "laravel_cursor")
			}
			c.unions[i].query = everyQuery(member, add)
		}
	}

	return c
}

// past adds the condition that a row comes past values in the order: past
// the first column's value, or equal to it and past the rest. PostgreSQL
// can't start an index scan from that or, so it would read and discard
// every row before the cursor. The condition also bounds the first column
// on its own, as in a <= ? and (a < ? or (a = ? and id < ?)), which matches
// the same rows and lets the scan start at the cursor.
func past(q *Query, orders []order, values map[string]any, backwards bool) *Query {
	o := orders[0]
	operator := ">"
	if o.desc != backwards {
		operator = "<"
	}
	if len(orders) == 1 {
		return q.Where(o.column, operator, values[o.column])
	}

	return q.Where(o.column, operator+"=", values[o.column]).WhereGroup(func(g *Query) *Query {
		return g.Where(o.column, operator, values[o.column]).OrWhereGroup(func(g *Query) *Query {
			return g.Where(o.column, "=", values[o.column]).WhereGroup(func(g *Query) *Query {
				return past(g, orders[1:], values, backwards)
			})
		})
	})
}

func getRows[T any](ctx context.Context, q *Query) ([]T, error) {
	return q.Get[T](ctx)
}

// cursorValues returns a row's values of the ordered columns, as a cursor
// holds them.
func cursorValues(row []any, orders []order) (map[string]any, error) {
	values := make(map[string]any, len(orders))
	for i, o := range orders {
		if row[i] == nil {
			return nil, fmt.Errorf("db: CursorPaginate can't order by %s: %w", o.column, errNullCursor)
		}
		value, err := cursorValueOf(reflect.ValueOf(row[i]))
		if err != nil {
			return nil, fmt.Errorf("db: CursorPaginate can't order by %s: %w", o.column, err)
		}
		values[o.column] = value
	}

	return values, nil
}

// cursorValueOf returns a column's value as a cursor holds it. NULL is an
// error, since a cursor can't place a row past it.
func cursorValueOf(v reflect.Value) (any, error) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil, errNullCursor
		}
		v = v.Elem()
	}

	value := v.Interface()
	if valuer, ok := value.(driver.Valuer); ok {
		var err error
		if value, err = valuer.Value(); err != nil {
			return nil, err
		}
		if value == nil {
			return nil, errNullCursor
		}
		v = reflect.ValueOf(value)
	} else if textual(v.Type()) {
		text, err := value.(encoding.TextMarshaler).MarshalText()
		if err != nil {
			return nil, err
		}
		return string(text), nil
	}

	switch value.(type) {
	case time.Time, []byte:
		return value, nil
	}
	switch v.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return value, nil
	}

	return nil, fmt.Errorf("a cursor can't hold a %s", v.Type())
}

var errNullCursor = errors.New("a row holds NULL in it, and a cursor can't place a row past NULL: order by columns that can't be NULL")
