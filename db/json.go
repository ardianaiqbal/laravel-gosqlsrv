package db

import (
	"encoding/json/v2"
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

// A jsonPath is a column, and a path into the JSON document it holds, as
// in options->languages[0]. A column without -> has no steps.
type jsonPath struct {
	column string
	steps  []jsonStep
}

// A jsonStep is an object's key, or "" for the array element at index.
type jsonStep struct {
	key   string
	index int
}

// parseColumn splits a name such as options->languages[0] into its column
// and its path.
func parseColumn(name string) (jsonPath, error) {
	parts := strings.Split(name, "->")
	path := jsonPath{column: strings.TrimSpace(parts[0])}
	for _, part := range parts[1:] {
		key, rest, _ := strings.Cut(strings.TrimSpace(part), "[")
		if !validKey(key) {
			return path, fmt.Errorf("db: the JSON path %s has the key %q: a key may hold only letters, digits, _, and -", name, key)
		}
		path.steps = append(path.steps, jsonStep{key: key})
		for rest != "" {
			digits, after, closed := strings.Cut(rest, "]")
			index, err := strconv.Atoi(digits)
			if !closed || err != nil || index < 0 || after != "" && after[0] != '[' {
				return path, fmt.Errorf("db: the JSON path %s has an array index that isn't a number in brackets, such as [0]", name)
			}
			path.steps = append(path.steps, jsonStep{index: index})
			rest = strings.TrimPrefix(after, "[")
		}
	}

	return path, nil
}

// validKey reports whether a key needs no escaping in any dialect's path,
// which a string literal holds.
func validKey(key string) bool {
	return key != "" && strings.IndexFunc(key, func(r rune) bool {
		return !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '_' || r == '-')
	}) < 0
}

// column returns the SQL that reads a column, which may have a JSON path
// and an alias, as in "options->language as language". A JSON path reads
// text on PostgreSQL and MySQL, and SQLite's own value on SQLite.
func (d Dialect) column(name string) (string, error) {
	if !strings.Contains(name, "->") {
		return d.Quote(name), nil
	}
	if name, alias, ok := cutAlias(name); ok {
		sql, err := d.column(name)
		return sql + " as " + d.quotePart(alias), err
	}

	path, err := parseColumn(name)

	return d.jsonText(path), err
}

// ordered returns the SQL that a query sorts a column by. A JSON path sorts
// by its JSON value where the database has one, so numbers sort as numbers:
// as jsonb on PostgreSQL, and as JSON on MySQL. MariaDB keeps JSON as text,
// so it sorts the text.
func (d Dialect) ordered(column string) (string, error) {
	if !strings.Contains(column, "->") || d != Postgres && d != MySQL {
		return d.column(column)
	}
	path, err := parseColumn(column)
	if d == MySQL {
		return "json_extract(" + d.document(path) + ")", err
	}

	return d.jsonb(path), err
}

func (d Dialect) jsonText(p jsonPath) string {
	switch {
	case len(p.steps) == 0:
		return d.Quote(p.column)
	case d == Postgres:
		return d.Quote(p.column) + arrows(p.steps, true)
	case d == SQLite:
		return "json_extract(" + d.Quote(p.column) + ", " + pathLiteral(p.steps) + ")"
	case d == SQLServer:
		return "json_value(" + d.Quote(p.column) + ", " + pathLiteral(p.steps) + ")"
	}

	// json_unquote reads a JSON null as the text null, where PostgreSQL's ->>
	// and SQLite's json_extract read NULL.
	value := "json_extract(" + d.Quote(p.column) + ", " + pathLiteral(p.steps) + ")"

	// Compare two json_type results so the connection's collation doesn't affect the comparison.
	return "(case when json_type(" + value + ") = json_type('null') then null else json_unquote(" + value + ") end)"
}

// jsonb reads a PostgreSQL column's path as jsonb, to compare it with a
// JSON value.
func (d Dialect) jsonb(p jsonPath) string {
	return "(" + d.Quote(p.column) + "::jsonb" + arrows(p.steps, false) + ")"
}

// document returns the SQL for the JSON document at p's path, for a
// function that takes one, such as json_length.
func (d Dialect) document(p jsonPath) string {
	switch {
	case d == Postgres:
		return d.jsonb(p)
	case len(p.steps) == 0:
		return d.Quote(p.column)
	}

	return d.Quote(p.column) + ", " + pathLiteral(p.steps)
}

// arrows writes a PostgreSQL path, such as ->'languages'->0. With text,
// the last step reads text with ->>.
func arrows(steps []jsonStep, text bool) string {
	var sb strings.Builder
	for i, step := range steps {
		sb.WriteString("->")
		if text && i == len(steps)-1 {
			sb.WriteString(">")
		}
		if step.key == "" {
			sb.WriteString(strconv.Itoa(step.index))
		} else {
			sb.WriteString("'" + step.key + "'")
		}
	}

	return sb.String()
}

// pathLiteral writes a MySQL and SQLite path, such as '$."languages"[0]'.
func pathLiteral(steps []jsonStep) string {
	var sb strings.Builder
	sb.WriteString("'$")
	for _, step := range steps {
		if step.key == "" {
			sb.WriteString("[" + strconv.Itoa(step.index) + "]")
		} else {
			sb.WriteString(`."` + step.key + `"`)
		}
	}
	sb.WriteString("'")

	return sb.String()
}

// compared returns the SQL that reads a column for a comparison with
// values, and the function that binds each value. A JSON path compares
// numbers and booleans as JSON on PostgreSQL, whose ->> reads text, and
// booleans as true and false on MySQL, whose JSON functions return text.
func (d Dialect) compared(column string, values ...any) (string, func(any) any, error) {
	same := func(value any) any { return value }
	if !strings.Contains(column, "->") {
		return d.Quote(column), same, nil
	}
	path, err := parseColumn(column)
	if err != nil {
		return "", nil, err
	}

	switch d {
	case Postgres:
		for _, value := range values {
			if !jsonScalar(value) {
				return d.jsonText(path), same, nil
			}
		}
		return d.jsonb(path), func(value any) any {
			encoded, _ := json.Marshal(value)
			return string(encoded)
		}, nil
	case MySQL, MariaDB:
		return d.jsonText(path), func(value any) any {
			if b, ok := value.(bool); ok {
				return strconv.FormatBool(b)
			}
			return value
		}, nil
	case SQLServer:
		hasNumber := false
		hasOther := false
		for _, value := range values {
			if value == nil {
				continue
			}
			switch reflect.ValueOf(value).Kind() {
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
				reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
				reflect.Float32, reflect.Float64:
				hasNumber = true
			default:
				hasOther = true
			}
		}
		if hasNumber && !hasOther {
			return "try_cast(" + d.jsonText(path) + " as float)", same, nil
		}
		return d.jsonText(path), func(value any) any {
			if b, ok := value.(bool); ok {
				return strconv.FormatBool(b)
			}
			return value
		}, nil
	}

	return d.jsonText(path), same, nil
}

// jsonScalar reports whether value is a number or a boolean.
func jsonScalar(value any) bool {
	switch reflect.ValueOf(value).Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		return true
	}

	return false
}

// WhereJSONContains filters rows whose JSON column or JSON path contains value.
// Passing a slice requires the document to contain every element:
//
//	db.Table("users").WhereJSONContains("options->languages", "en")
//	db.Table("users").WhereJSONContains("options->languages", []string{"en", "de"})
//
// On SQLite, object containment is unsupported and returns an error when the
// query runs; compare object keys with [Query.Where] instead.
func (q *Query) WhereJSONContains(column string, value any) *Query {
	return q.jsonContains(column, value, false)
}

// WhereJSONDoesntContain filters rows whose JSON column or JSON path does not
// contain value. Rows where the path is missing also match.
func (q *Query) WhereJSONDoesntContain(column string, value any) *Query {
	return q.jsonContains(column, value, true)
}

func (q *Query) jsonContains(column string, value any, negated bool) *Query {
	path, err := parseColumn(column)
	if err != nil {
		return q.fail(err)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return q.fail(fmt.Errorf("db: the value a JSON document should contain can't be JSON: %w", err))
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return q.fail(err)
	}

	not := ""
	if negated {
		not = "not "
	}

	return q.add("and", func(conn *DB) (Expr, error) {
		d := conn.dialect
		switch d {
		case Postgres:
			// A missing path makes the containment null, which not keeps null.
			return Expr{SQL: not + "coalesce(" + d.jsonb(path) + " @> ?, false)", Args: []any{string(encoded)}}, nil
		case MySQL, MariaDB:
			document := d.Quote(path.column)
			if len(path.steps) > 0 {
				document = "json_extract(" + d.document(path) + ")"
			}
			return Expr{SQL: not + "coalesce(json_contains(" + document + ", ?), 0)", Args: []any{string(encoded)}}, nil
		case SQLServer:
			elements, ok := decoded.([]any)
			if !ok {
				elements = []any{decoded}
			}
			doc := d.document(path)
			parentExpr := d.Quote(path.column)
			if len(path.steps) > 0 {
				parentExpr = "json_query(" + doc + ")"
			}
			var conditions []string
			var args []any
			for _, element := range elements {
				switch e := element.(type) {
				case map[string]any:
					return Expr{}, fmt.Errorf("db: SQL Server can't check that a JSON document at %s contains an object: compare its keys with Where instead", column)
				case nil:
					conditions = append(conditions, "exists (select 1 from openjson("+doc+") where [type] = 0)")
				case bool:
					conditions = append(conditions, "exists (select 1 from openjson("+doc+") where [type] = 3 and [value] = ?)")
					args = append(args, strconv.FormatBool(e))
				case float64:
					conditions = append(conditions, "exists (select 1 from openjson("+doc+") where [type] = 2 and try_cast([value] as float) = ?)")
					args = append(args, e)
				case []any:
					encodedElem, _ := json.Marshal(e)
					conditions = append(conditions, "exists (select 1 from openjson("+doc+") where [type] = 4 and [value] = ?)")
					args = append(args, string(encodedElem))
				default:
					conditions = append(conditions, "exists (select 1 from openjson("+doc+") where [type] = 1 and [value] = ?)")
					args = append(args, e)
				}
			}
			if len(conditions) == 0 {
				conditions = []string{"coalesce(left(ltrim(" + parentExpr + "), 1), '') = '['"}
			}
			return Expr{SQL: not + "(" + strings.Join(conditions, " and ") + ")", Args: args}, nil
		}

		// SQLite has no containment, so an array needs each of its elements.
		elements, ok := decoded.([]any)
		if !ok {
			elements = []any{decoded}
		}
		var conditions []string
		var args []any
		for _, element := range elements {
			if _, ok := element.(map[string]any); ok {
				return Expr{}, fmt.Errorf("db: SQLite can't check that a JSON document at %s contains an object: compare its keys with Where instead", column)
			}
			conditions = append(conditions, "exists (select 1 from json_each("+d.document(path)+") where \"json_each\".\"value\" is ?)")
			args = append(args, eachValue(element))
		}
		if len(conditions) == 0 {
			// Every array contains no values, as on the other databases.
			conditions = []string{"json_type(" + d.document(path) + ") is 'array'"}
		}

		return Expr{SQL: not + "(" + strings.Join(conditions, " and ") + ")", Args: args}, nil
	})
}

// eachValue returns an element as SQLite's json_each reports it: a scalar
// as an SQL value, and an array or an object as JSON text.
func eachValue(element any) any {
	switch element.(type) {
	case []any, map[string]any:
		encoded, _ := json.Marshal(element)
		return string(encoded)
	}

	return element
}

// WhereJSONContainsKey filters rows whose JSON column contains the final key
// in the -> path, even when that key's value is JSON null. An array index such
// as "options->languages[1]" checks that the array has an element at that
// position:
//
//	db.Table("users").WhereJSONContainsKey("options->theme")
//
// Passing a column without a -> path causes the query to return an error.
func (q *Query) WhereJSONContainsKey(column string) *Query {
	return q.jsonContainsKey(column, false)
}

// WhereJSONDoesntContainKey filters rows whose JSON column does not contain
// the final key in the -> path, including rows where the column is NULL.
func (q *Query) WhereJSONDoesntContainKey(column string) *Query {
	return q.jsonContainsKey(column, true)
}

func (q *Query) jsonContainsKey(column string, negated bool) *Query {
	path, err := parseColumn(column)
	if err != nil {
		return q.fail(err)
	}
	if len(path.steps) == 0 {
		return q.fail(fmt.Errorf("db: WhereJSONContainsKey needs a column with a JSON path, such as options->theme, but it was given %s", column))
	}
	not := ""
	if negated {
		not = "not "
	}

	return q.add("and", func(conn *DB) (Expr, error) {
		d := conn.dialect
		switch d {
		case Postgres:
			last := path.steps[len(path.steps)-1]
			parent := d.jsonb(jsonPath{column: path.column, steps: path.steps[:len(path.steps)-1]})
			if last.key == "" {
				return Expr{SQL: not + "(case when jsonb_typeof(" + parent + ") = 'array' then jsonb_array_length(" + parent + ") > " + strconv.Itoa(last.index) + " else false end)"}, nil
			}
			return Expr{SQL: not + "(case when jsonb_typeof(" + parent + ") = 'object' then jsonb_exists(" + parent + ", '" + last.key + "') else false end)"}, nil
		case MySQL, MariaDB:
			return Expr{SQL: not + "coalesce(json_contains_path(" + d.Quote(path.column) + ", 'one', " + pathLiteral(path.steps) + "), 0)"}, nil
		case SQLServer:
			last := path.steps[len(path.steps)-1]
			parent := jsonPath{column: path.column, steps: path.steps[:len(path.steps)-1]}
			parentDoc := d.document(parent)
			parentExpr := d.Quote(parent.column)
			if len(parent.steps) > 0 {
				parentExpr = "json_query(" + parentDoc + ")"
			}
			if last.key == "" {
				return Expr{
					SQL:  not + "exists (select 1 from openjson(" + parentDoc + ") where [key] = ? and left(ltrim(" + parentExpr + "), 1) = '[')",
					Args: []any{strconv.Itoa(last.index)},
				}, nil
			}
			return Expr{
				SQL:  not + "exists (select 1 from openjson(" + parentDoc + ") where [key] = ? and left(ltrim(" + parentExpr + "), 1) = '{')",
				Args: []any{last.key},
			}, nil
		}

		return Expr{SQL: not + "(json_type(" + d.document(path) + ") is not null)"}, nil
	})
}

// WhereJSONLength filters rows by comparing the length of the JSON array in
// column or at its -> path against length using operator:
//
//	db.Table("users").WhereJSONLength("options->languages", ">", 1)
func (q *Query) WhereJSONLength(column, operator string, length int) *Query {
	op, err := checkOperator(operator)
	if err != nil {
		return q.fail(err)
	}
	path, err := parseColumn(column)
	if err != nil {
		return q.fail(err)
	}

	return q.add("and", func(conn *DB) (Expr, error) {
		d := conn.dialect
		if d == SQLServer {
			doc := d.document(path)
			target := d.Quote(path.column)
			if len(path.steps) > 0 {
				target = "json_query(" + doc + ")"
			}
			return Expr{
				SQL:  "(case when " + target + " is not null then (select count(*) from openjson(" + doc + ")) end) " + op + " ?",
				Args: []any{length},
			}, nil
		}
		function := "json_length"
		switch d {
		case Postgres:
			function = "jsonb_array_length"
		case SQLite:
			function = "json_array_length"
		}
		return Expr{SQL: function + "(" + d.document(path) + ") " + op + " ?", Args: []any{length}}, nil
	})
}

// jsonAssignment returns the SQL that sets the keys of one JSON column, as
// in column = json_set(column, path, value), and the values it binds.
func (d Dialect) jsonAssignment(column string, writes []jsonWrite) (string, []any, error) {
	var args []any
	var sb strings.Builder
	switch d {
	case Postgres:
		sb.WriteString(strings.Repeat("jsonb_set(", len(writes)) + d.Quote(column) + "::jsonb")
		for _, w := range writes {
			sb.WriteString(", '{")
			for i, step := range w.steps {
				if i > 0 {
					sb.WriteString(",")
				}
				if step.key == "" {
					sb.WriteString(strconv.Itoa(step.index))
				} else {
					sb.WriteString(`"` + step.key + `"`)
				}
			}
			sb.WriteString("}', ")
			value, more, err := jsonValue(w.value, "?", "to_jsonb(", ")")
			if err != nil {
				return "", nil, err
			}
			sb.WriteString(value + ")")
			args = append(args, more...)
		}
	case SQLServer:
		sb.WriteString(strings.Repeat("json_modify(", len(writes)) + d.Quote(column))
		for _, w := range writes {
			sb.WriteString(", " + pathLiteral(w.steps) + ", ")
			val, more, err := sqlServerJSONValue(w.value)
			if err != nil {
				return "", nil, err
			}
			sb.WriteString(val + ")")
			args = append(args, more...)
		}
	default:
		sb.WriteString("json_set(" + d.Quote(column))
		for _, w := range writes {
			sb.WriteString(", " + pathLiteral(w.steps) + ", ")
			placeholder := "json(?)"
			if d != SQLite {
				placeholder = "json_extract(?, '$')"
			}
			value, more, err := jsonValue(w.value, placeholder, "", "")
			if err != nil {
				return "", nil, err
			}
			sb.WriteString(value)
			args = append(args, more...)
		}
		sb.WriteString(")")
	}

	return d.Quote(column) + " = " + sb.String(), args, nil
}

// A jsonWrite is a value an update writes at a path in a JSON column.
type jsonWrite struct {
	steps []jsonStep
	value any
}

// jsonValue returns the SQL for a value written into a JSON document: an
// [Expr] as written, between before and after, or the value as JSON,
// bound to placeholder.
func jsonValue(value any, placeholder, before, after string) (string, []any, error) {
	if expr, ok := value.(Expr); ok {
		return before + expr.SQL + after, expr.Args, expr.err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", nil, fmt.Errorf("db: a value written into a JSON column can't be JSON: %w", err)
	}

	return placeholder, []any{string(encoded)}, nil
}

func sqlServerJSONValue(value any) (string, []any, error) {
	if expr, ok := value.(Expr); ok {
		return expr.SQL, expr.Args, expr.err
	}
	if value == nil {
		return "cast(null as nvarchar(max))", nil, nil
	}
	rv := reflect.ValueOf(value)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return "cast(null as nvarchar(max))", nil, nil
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Bool:
		if rv.Bool() {
			return "cast(1 as bit)", nil, nil
		}
		return "cast(0 as bit)", nil, nil
	case reflect.Slice, reflect.Array, reflect.Map, reflect.Struct:
		encoded, err := json.Marshal(rv.Interface())
		if err != nil {
			return "", nil, fmt.Errorf("db: a value written into a JSON column can't be JSON: %w", err)
		}
		return "json_query(?)", []any{string(encoded)}, nil
	default:
		return "?", []any{rv.Interface()}, nil
	}
}
