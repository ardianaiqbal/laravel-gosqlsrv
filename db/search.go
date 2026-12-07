package db

import (
	"errors"
	"fmt"
	"strings"
)

// FullText describes a full-text search that matches words rather than exact
// substrings. Pass it to [Query.WhereFullText] to filter matching rows and to
// [Query.OrderByRelevance] to sort the closest matches first:
//
//	search := db.FullText{Columns: []string{"title", "body"}, Terms: "query builder"}
//
//	articles, err := db.Table("articles").WhereFullText(search).OrderByRelevance(search).Limit(10).Get[Article](ctx)
//
// Full-text search runs on PostgreSQL, MySQL, and MariaDB over columns covered
// by a full-text index on the exact same columns (see [Blueprint.FullText]).
type FullText struct {
	// Columns lists the columns to search. At least one column is required.
	Columns []string
	// Terms contains the search query text.
	Terms string
	// Mode controls how the database parses Terms. The zero value
	// ([NaturalLanguage]) works on every supported database.
	Mode SearchMode
	// Language sets PostgreSQL's text search configuration, defaulting to
	// "english" when empty. Match the language used on the full-text index so
	// PostgreSQL can use that index. Other dialects ignore Language.
	Language string
}

// SearchMode controls how a [FullText] search interprets its terms.
type SearchMode int

const (
	// NaturalLanguage parses Terms as ordinary search words on every supported
	// database.
	NaturalLanguage SearchMode = iota
	// Phrase matches words appearing adjacent and in order on PostgreSQL.
	Phrase
	// WebSearch parses Terms with web search syntax on PostgreSQL, supporting
	// quoted phrases, "or" alternatives, and "-" to exclude words.
	WebSearch
	// Boolean parses MySQL and MariaDB boolean search operators: "+" for
	// required words, "-" for excluded words, and "*" for prefixes. Because
	// characters like "@" in email addresses cause syntax errors in this mode,
	// use Boolean only for application-controlled terms.
	Boolean
	// Expanded searches for Terms and related words from the top matches on
	// MySQL and MariaDB.
	Expanded
)

// WhereFullText filters rows whose columns match search. It returns an error
// when the query runs on SQLite, when search.Columns is empty, or when
// search.Mode is not supported by the connection's dialect.
func (q *Query) WhereFullText(search FullText) *Query {
	return q.add("and", func(conn *DB) (Expr, error) {
		d := conn.dialect
		sql, err := d.search(search, false)
		return Expr{SQL: sql, Args: []any{search.Terms}}, err
	})
}

// OrderByRelevance orders rows by descending full-text relevance score for
// search, placing the best matches first.
func (q *Query) OrderByRelevance(search FullText) *Query {
	return q.order(order{sql: func(conn *DB) (Expr, error) {
		d := conn.dialect
		sql, err := d.search(search, true)
		return Expr{SQL: sql + " desc", Args: []any{search.Terms}}, err
	}})
}

// search returns the search as a condition, or as its relevance score. On
// MySQL, match is both: a score, which is true when it isn't zero.
func (d Dialect) search(search FullText, relevance bool) (string, error) {
	if len(search.Columns) == 0 {
		return "", errors.New("db: a full-text search needs at least one column")
	}

	switch d {
	case Postgres:
		var function string
		switch search.Mode {
		case NaturalLanguage:
			function = "plainto_tsquery"
		case Phrase:
			function = "phraseto_tsquery"
		case WebSearch:
			function = "websearch_to_tsquery"
		default:
			return "", modeError(search.Mode, d)
		}
		language, err := searchLanguage(search.Language)
		if err != nil {
			return "", err
		}
		vector := tsvector(d, language, search.Columns)
		query := function + "('" + language + "', ?)"
		if relevance {
			return "ts_rank(" + vector + ", " + query + ")", nil
		}

		return "(" + vector + ") @@ " + query, nil
	case MySQL, MariaDB:
		var mode string
		switch search.Mode {
		case NaturalLanguage:
			mode = " in natural language mode"
		case Boolean:
			mode = " in boolean mode"
		case Expanded:
			mode = " in natural language mode with query expansion"
		default:
			return "", modeError(search.Mode, d)
		}

		return "match (" + quoteAll(d, search.Columns) + ") against (?" + mode + ")", nil
	}

	return "", fmt.Errorf("db: full-text search runs on PostgreSQL, MySQL, and MariaDB, not %s", databaseName(d))
}

// tsvector returns PostgreSQL's text search vector of the columns, which a
// full-text index indexes and a search matches.
func tsvector(d Dialect, language string, columns []string) string {
	vectors := make([]string, len(columns))
	for i, column := range columns {
		// A null column would make the whole vector null.
		vectors[i] = "to_tsvector('" + language + "', coalesce(" + d.Quote(column) + ", ''))"
	}

	return strings.Join(vectors, " || ")
}

func searchLanguage(language string) (string, error) {
	if language == "" {
		return "english", nil
	}
	if !validKey(language) || strings.Contains(language, "-") {
		return "", fmt.Errorf("db: %q isn't a text search configuration's name: use letters, digits, and _", language)
	}

	return language, nil
}

func modeError(mode SearchMode, d Dialect) error {
	name := [...]string{"NaturalLanguage", "Phrase", "WebSearch", "Boolean", "Expanded"}[mode]
	runs := "PostgreSQL"
	if mode == Boolean || mode == Expanded {
		runs = "MySQL and MariaDB"
	}

	return fmt.Errorf("db: the %s search mode runs on %s, not %s", name, runs, d)
}
