package db

import (
	"context"
	"slices"
	"strconv"
	"strings"
)

// The methods in this file find a column among the items of a select list,
// for the queries that read a query's rows as a derived table, such as an
// aggregate of distinct rows or a pluck of a union. A derived table's rows
// name their columns without a table, so posts.id and users.id both read
// as id there, and MySQL refuses the derived table outright.

// output returns the name the database returns the item under: its alias,
// or its column without the table. It's "" for raw SQL, a whole table, or
// a JSON path without an alias, whose names the query doesn't know.
func (s selected) output() string {
	if s.name == "" {
		return ""
	}
	if _, alias, ok := cutAlias(s.name); ok {
		return alias
	}
	if strings.Contains(s.name, "->") || strings.HasSuffix(s.name, "*") {
		return ""
	}

	return withoutTable(s.name)
}

// source returns the column the item reads, without its alias.
func (s selected) source() string {
	if name, _, ok := cutAlias(s.name); ok {
		return name
	}

	return s.name
}

// wildcard reports whether the item reads every column of a table, or of
// every table, as in posts.* or *.
func (s selected) wildcard() bool {
	return s.name == "*" || strings.HasSuffix(s.name, ".*")
}

// as returns the item under alias.
func (s selected) as(alias string) selected {
	return named(s.source() + " as " + alias)
}

// alias returns the name the query's columns name its table by.
func (q *Query) alias() string {
	if _, alias, ok := cutAlias(q.table); ok {
		return alias
	}

	return q.table
}

// tableName returns the table the query reads, without its alias.
func (q *Query) tableName() string {
	if name, _, ok := cutAlias(q.table); ok {
		return name
	}

	return q.table
}

// qualifier returns the table that column names, or "" when it names none.
func qualifier(column string) string {
	name, _, _ := strings.Cut(column, "->")
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[:i]
	}

	return ""
}

// selectedIndex returns the index of the item of columns that reads column,
// or -1. A column without a table matches the item the database returns
// under its name, such as the alias in "users.name as author". A column
// with a table matches only the item that reads that table's column, or
// the column without a table.
func selectedIndex(columns []selected, column string) int {
	for i, item := range columns {
		if item.name == "" || item.wildcard() {
			continue
		}
		source := item.source()
		switch {
		case source == column:
		case qualifier(column) == "" && item.output() == column:
		case qualifier(column) != "" && qualifier(source) == "" && source == withoutTable(column):
		default:
			continue
		}

		return i
	}

	return -1
}

// unionIndex returns the index of the item of q's select list that reads
// column in q's rows, or -1. A union's rows hold each query's columns in
// the first query's places, so a column that a later query selects, such
// as p.votes, is the first query's column in the same place.
func (q *Query) unionIndex(column string) int {
	if i := selectedIndex(q.columns, column); i >= 0 {
		return i
	}
	for _, u := range q.unions {
		if i := u.query.unionIndex(column); i >= 0 && len(u.query.columns) == len(q.columns) {
			return i
		}
	}

	return -1
}

// covers reports whether the query reads column through a whole table,
// as posts.* reads posts.votes, so selecting the column again leaves its
// rows the same.
func (q *Query) covers(column string) bool {
	if len(q.columns) == 0 {
		return true
	}
	table := qualifier(column)
	for _, item := range q.columns {
		if item.name == "*" || item.wildcard() && (table == "" || strings.TrimSuffix(item.name, ".*") == table) {
			return true
		}
	}

	return false
}

// unnamedItems reports whether the query selects raw SQL or a subquery,
// whose names, such as an alias in "count(*) as total", it doesn't know.
func (q *Query) unnamedItems() bool {
	for _, item := range q.columns {
		if item.name == "" {
			return true
		}
	}

	return false
}

// unique renames each item that the database would return under the name
// of an item before it, so a derived table of the rows names each column
// once. A rename keeps the item's column. The renames go to a copy, since
// columns may share its array with the query that was cloned.
func unique(columns []selected) []selected {
	seen := map[string]bool{}
	copied := false
	for i, item := range columns {
		name := strings.ToLower(item.output())
		if name == "" {
			continue
		}
		if seen[name] {
			if !copied {
				columns, copied = slices.Clone(columns), true
			}
			columns[i] = item.as("laravel_column_" + strconv.Itoa(i))
			continue
		}
		seen[name] = true
	}

	return columns
}

// expandWildcards replaces each whole table that the query reads, as in *
// or users.*, with that table's columns, so unique can rename the columns
// that the tables share. MySQL refuses a derived table that names a column
// twice, which a join's tables often do, as with id. A wildcard of a
// subquery stays as it is, since its columns aren't known.
func (q *Query) expandWildcards(ctx context.Context, conn *DB) error {
	if conn.dialect != MySQL && conn.dialect != MariaDB && conn.dialect != SQLServer || len(q.joined) == 0 {
		return nil
	}

	columns := q.columns
	if len(columns) == 0 {
		columns = []selected{named("*")}
	}
	tables := []string{""}
	if q.from == nil {
		tables[0] = q.table
	}
	tables = append(tables, q.joined...)

	var expanded []selected
	for _, item := range columns {
		if !item.wildcard() {
			expanded = append(expanded, item)
			continue
		}
		wanted := strings.TrimSuffix(item.name, ".*")
		var reads []selected
		known := true
		for _, table := range tables {
			name, alias := table, table
			if n, a, ok := cutAlias(table); ok {
				name, alias = n, a
			}
			if item.name != "*" && wanted != alias {
				continue
			}
			if table == "" {
				known = false
				break
			}
			info, err := conn.Schema().Columns(ctx, name)
			if err != nil {
				return err
			}
			if len(info) == 0 {
				known = false
				break
			}
			for _, column := range info {
				reads = append(reads, named(alias+"."+column.Name))
			}
		}
		if !known || len(reads) == 0 {
			expanded = append(expanded, item)
			continue
		}
		expanded = append(expanded, reads...)
	}
	q.columns = expanded

	return nil
}
