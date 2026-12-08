package search

import (
	"context"
	"encoding"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"go.laravel.com/db"
	"go.laravel.com/model"
	"go.laravel.com/pagination"
)

// Builder builds a search of models of type T. Like model.Builder, every
// method returns a new Builder without changing the receiver. Start one with
// [Query].
//
// Filters and orders name a column of T. A search may filter by the model's
// key and by fields tagged search:"filterable", and sort by the key and by fields
// tagged search:"sortable". A filter or an order on another column makes the
// terminal return an error that names the tag to add, so a search that works
// on the database engine works on the engines that keep an index. Matches
// that tie on every order are sorted by key, newest first.
type Builder[T any] struct {
	terms   string
	filters []Filter
	// errs are the errors of filters that couldn't be built, which the
	// terminals return.
	errs   []error
	orders []Order
	limit  int
	// limited reports whether Limit was called, so Limit(0) is an error
	// rather than no limit.
	limited bool
	with    []string
	options map[string]any
	// mode is how the search ranks, and minSimilarity and weights tune a
	// semantic or hybrid search, when they're set.
	mode          Mode
	minSimilarity *float64
	weights       *[2]float64
}

// Query starts a search of T's models for terms, which [Builder.Get],
// [Builder.Paginate], and the other terminals run:
//
//	posts, err := search.Query[models.Post](r.Query("q")).WhereEq("published", true).Paginate(r, r.Page(15))
//
// Empty or blank terms match every model that SearchIndexed keeps and
// that passes the filters, so a search box that's empty lists the models.
// The terms match as typed, so the % and _ in snake_case or 100% don't
// match other characters.
func Query[T any](terms string) *Builder[T] {
	return &Builder[T]{terms: terms}
}

// where returns a new Builder with the filter of column by op against value.
func (b *Builder[T]) where(column string, op Op, value any) *Builder[T] {
	c := *b
	c.filters = append(slices.Clip(b.filters), Filter{Column: column, Op: op, Value: value})

	return &c
}

// whereList returns a new Builder with the filter of column by op, In or
// NotIn, against the slice values.
func (b *Builder[T]) whereList(column string, op Op, values any) *Builder[T] {
	c := *b
	f, err := list(column, op, values)
	if err != nil {
		c.errs = append(slices.Clip(b.errs), err)
		return &c
	}
	c.filters = append(slices.Clip(b.filters), f)

	return &c
}

// WhereEq keeps the models whose column equals value.
func (b *Builder[T]) WhereEq(column string, value any) *Builder[T] {
	return b.where(column, Equal, value)
}

// WhereNe keeps the models whose column doesn't equal value.
func (b *Builder[T]) WhereNe(column string, value any) *Builder[T] {
	return b.where(column, NotEqual, value)
}

// WhereLt keeps the models whose column is less than value.
func (b *Builder[T]) WhereLt(column string, value any) *Builder[T] {
	return b.where(column, Less, value)
}

// WhereLe keeps the models whose column is at most value.
func (b *Builder[T]) WhereLe(column string, value any) *Builder[T] {
	return b.where(column, LessOrEqual, value)
}

// WhereGt keeps the models whose column is greater than value.
func (b *Builder[T]) WhereGt(column string, value any) *Builder[T] {
	return b.where(column, Greater, value)
}

// WhereGe keeps the models whose column is at least value.
func (b *Builder[T]) WhereGe(column string, value any) *Builder[T] {
	return b.where(column, GreaterOrEqual, value)
}

// WhereIn keeps the models whose column equals one of values, a slice.
func (b *Builder[T]) WhereIn(column string, values any) *Builder[T] {
	return b.whereList(column, In, values)
}

// WhereNotIn keeps the models whose column equals none of values, a slice.
func (b *Builder[T]) WhereNotIn(column string, values any) *Builder[T] {
	return b.whereList(column, NotIn, values)
}

// When applies fn to the builder if condition is true, and returns b unchanged
// otherwise. Use it for conditional filters based on user input:
//
//	posts, err := search.Query[models.Post](q).
//		When(category != "", func(b *search.Builder[models.Post]) *search.Builder[models.Post] {
//			return b.WhereEq("category", category)
//		}).
//		Get(r)
func (b *Builder[T]) When(condition bool, fn func(*Builder[T]) *Builder[T]) *Builder[T] {
	if !condition {
		return b
	}

	return fn(b)
}

func (b *Builder[T]) order(column string, desc bool) *Builder[T] {
	c := *b
	c.orders = append(slices.Clip(b.orders), Order{Column: column, Desc: desc})

	return &c
}

// OrderBy sorts the models by column in ascending order, in place of
// relevance. Later orders break ties in earlier ones.
func (b *Builder[T]) OrderBy(column string) *Builder[T] {
	return b.order(column, false)
}

// OrderByDesc sorts the models by column in descending order.
func (b *Builder[T]) OrderByDesc(column string) *Builder[T] {
	return b.order(column, true)
}

// Latest sorts the models by column in descending order, newest first.
func (b *Builder[T]) Latest(column string) *Builder[T] {
	return b.order(column, true)
}

// Oldest sorts the models by column in ascending order, oldest first.
func (b *Builder[T]) Oldest(column string) *Builder[T] {
	return b.order(column, false)
}

// Limit keeps at most n models, which is positive, in [Builder.Get] and
// [Builder.Keys]. The paginators read one page instead.
func (b *Builder[T]) Limit(n int) *Builder[T] {
	c := *b
	c.limit, c.limited = n, true

	return &c
}

// With eager-loads relationships of the models a search returns, as
// model.Builder.With does, such as With("user", "comments.user").
func (b *Builder[T]) With(relations ...string) *Builder[T] {
	c := *b
	c.with = append(slices.Clip(b.with), relations...)

	return &c
}

// Options merges parameters of the engine's own into the request the search
// sends it, such as Meilisearch's facets, and returns a new Builder. They
// replace Laravel's parameters of the same name. On the database engine,
// which runs a query rather than sending a request, the search returns an
// error:
//
//	results, err := search.Query[models.Post](q).Options(map[string]any{"facets": []string{"user_id"}}).Raw(r)
func (b *Builder[T]) Options(options map[string]any) *Builder[T] {
	c := *b
	c.options = maps.Clone(b.options)
	if c.options == nil {
		c.options = map[string]any{}
	}
	maps.Copy(c.options, options)

	return &c
}

// Get runs the search and returns the matching models, best match first, or
// in the order of [Builder.OrderBy]. When nothing matches, it returns an
// empty non-nil slice. Without [Builder.Limit], the database engine returns
// every match, and an engine that keeps an index returns the first 1,000.
func (b *Builder[T]) Get(ctx context.Context) ([]T, error) {
	s, ix, vector, err := b.prepare(ctx)
	if err != nil {
		return []T{}, err
	}
	if b.queriesTable(s) {
		q := b.database(ctx, ix)
		if b.limit > 0 {
			q = q.Limit(b.limit)
		}
		return q.Get(ctx)
	}
	keys, _, err := b.found(ctx, s, ix, vector, 0, b.limit, false)
	if err != nil {
		return []T{}, err
	}

	return b.load(ctx, ix, keys)
}

// Raw runs the search and returns the engine's response, decoded from JSON,
// such as the facets Meilisearch counts with Options:
//
//	raw, err := search.Query[models.Post](q).Options(map[string]any{"facets": []string{"user_id"}}).Raw(r)
//
// A text, semantic, or hybrid search returns the engine's one answer.
// The database engine has no response of its own, so on it Raw returns an
// error.
func (b *Builder[T]) Raw(ctx context.Context) (map[string]any, error) {
	s, ix, vector, err := b.prepare(ctx)
	if err != nil {
		return nil, err
	}
	if s.engine == nil {
		return nil, fmt.Errorf("search: the `database` engine runs `search.Query[%s]` as a query of the model's table, so it has no raw response; use Get, or set SEARCH_ENGINE to an engine that keeps an index", ix.Model)
	}
	hits, err := s.engine.Search(ctx, &ix.Index, b.request(0, b.limit, false, vector))

	return hits.Raw, err
}

// First runs the search and returns the best match. When nothing matches,
// it returns a [*db.NotFoundError], which maps to HTTP 404.
func (b *Builder[T]) First(ctx context.Context) (T, error) {
	models, err := b.Limit(1).Get(ctx)
	if err != nil || len(models) == 0 {
		var zero T
		if err == nil {
			err = &db.NotFoundError{Table: tableOf(reflect.TypeFor[T]())}
		}
		return zero, err
	}

	return models[0], nil
}

// Keys runs the search and returns the keys of the matching models, without
// loading the models.
func (b *Builder[T]) Keys(ctx context.Context) ([]any, error) {
	s, ix, vector, err := b.prepare(ctx)
	if err != nil {
		return nil, err
	}
	keys, _, err := b.found(ctx, s, ix, vector, 0, b.limit, false)

	return keys, err
}

// Paginate runs the search and returns one page of the matching models
// with the number that match in all. The page links keep the request's
// query string, so the next page searches for the same terms:
//
//	posts, err := search.Query[models.Post](r.Query("q")).Paginate(r, r.Page(15))
func (b *Builder[T]) Paginate(ctx context.Context, page pagination.Page) (*pagination.Paginator[T], error) {
	s, ix, vector, err := b.prepare(ctx)
	if err != nil {
		return nil, err
	}
	if b.queriesTable(s) {
		paginator, err := b.database(ctx, ix).Paginate(ctx, page)
		if err != nil {
			return nil, err
		}
		return paginator.WithQueryString(), nil
	}
	keys, total, err := b.found(ctx, s, ix, vector, page.Offset(), max(page.Size, 1), true)
	if err != nil {
		return nil, err
	}
	models, err := b.load(ctx, ix, keys)
	if err != nil {
		return nil, err
	}

	return pagination.New(models, total, page).WithQueryString(), nil
}

// SimplePaginate runs the search and returns one page of the matching
// models, reading one more model instead of counting them to tell whether
// another page follows. The page links keep the request's query string.
func (b *Builder[T]) SimplePaginate(ctx context.Context, page pagination.Page) (*pagination.SimplePaginator[T], error) {
	s, ix, vector, err := b.prepare(ctx)
	if err != nil {
		return nil, err
	}
	if b.queriesTable(s) {
		paginator, err := b.database(ctx, ix).SimplePaginate(ctx, page)
		if err != nil {
			return nil, err
		}
		return paginator.WithQueryString(), nil
	}
	keys, _, err := b.found(ctx, s, ix, vector, page.Offset(), max(page.Size, 1)+1, false)
	if err != nil {
		return nil, err
	}
	models, err := b.load(ctx, ix, keys)
	if err != nil {
		return nil, err
	}

	return pagination.NewSimple(models, page).WithQueryString(), nil
}

// queriesTable reports whether the search runs as a model query of the
// table: a text search on the database engine.
func (b *Builder[T]) queriesTable(s *Searcher) bool {
	return s.engine == nil && b.mode == TextSearch
}

// prepare checks the search's terms, filters, and orders, and returns the
// application's searcher, T's index, and the terms' embedding, as
// [Builder.vector] returns it.
func (b *Builder[T]) prepare(ctx context.Context) (*Searcher, *index, db.Vector, error) {
	s := from(ctx, "search.Query")
	ix, err := s.index(reflect.TypeFor[T]())
	if err != nil {
		return nil, nil, nil, err
	}
	errs := slices.Clone(b.errs)
	if b.limited && b.limit < 1 {
		errs = append(errs, fmt.Errorf("search: Limit takes a positive number of models, but the search of `%s` passed %d; pass at least 1, or remove Limit", ix.Model, b.limit))
	}
	for _, f := range b.filters {
		errs = append(errs, ix.check(f.Column, "filter", "filterable", func(f Field) bool { return f.Filter }))
	}
	for _, o := range b.orders {
		errs = append(errs, ix.check(o.Column, "sort", "sortable", func(f Field) bool { return f.Sort }))
	}
	errs = append(errs, b.checkMode(s, ix, db.From(ctx).Dialect()))
	if s.engine == nil && len(b.options) > 0 {
		errs = append(errs, fmt.Errorf("search: the `database` engine runs `search.Query[%s]` as a query of the model's table, so it has no request for Options; use the Where methods and Limit, or set SEARCH_ENGINE to an engine that keeps an index", ix.Model))
	}
	if s.engine == nil && ix.doc != nil {
		for _, f := range b.filters {
			errs = append(errs, ix.checkColumn(f.Column))
		}
		for _, o := range b.orders {
			errs = append(errs, ix.checkColumn(o.Column))
		}
		if !slices.ContainsFunc(ix.Text(), func(f Field) bool { return ix.columns[f.Column] }) {
			errs = append(errs, fmt.Errorf("search: the `database` engine searches `%s`'s table, which has none of the text fields of `%s`; tag a field that's also a column of `%[1]s`, or set SEARCH_ENGINE to an engine that keeps an index", ix.Model, ix.doc))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, nil, nil, err
	}
	vector, err := b.vector(ctx, s, ix)

	return s, ix, vector, err
}

// checkColumn returns an error unless the database engine can filter or sort
// by column, which a document struct's field names: unless the model has
// the column.
func (ix *index) checkColumn(column string) error {
	if ix.columns[column] {
		return nil
	}
	sf, _ := ix.structField(column)

	return fmt.Errorf("search: the `database` engine searches `%s`'s table, which has no column `%s` for `%s`'s `%s` field; filter and sort by fields that are columns of `%[1]s`, or set SEARCH_ENGINE to an engine that keeps an index", ix.Model, column, ix.doc, sf.Name)
}

// check returns an error unless a search may filter or sort on column, where
// action is "filter" or "sort", option is the tag option that allows it, and
// has reports whether the field carries that tag.
func (ix *index) check(column, action, option string, has func(Field) bool) error {
	if column == ix.Key.Column {
		return nil
	}
	f, tagged := ix.Field(column)
	if tagged && has(f) {
		return nil
	}
	if sf, ok := ix.structField(column); ok {
		return fmt.Errorf("search: a search of `%s` can't %s on `%s`, which isn't tagged `search:%q`; add `%[4]s` to the search tag of `%[6]s`'s `%[5]s` field", ix.Model, action, column, option, sf.Name, ix.tagged())
	}

	if ix.doc != nil {
		return fmt.Errorf("search: `%s` has no field for `%s`; `%s`'s SearchDocument returns a `%[1]s`, whose fields replace the model's in the index, so add the field to `%[1]s`, tagged `search:%[4]q`", ix.doc, column, ix.Model, option)
	}

	return fmt.Errorf("search: `%s` has no column `%s`", ix.tagged(), column)
}

// structField returns the field of column in the struct whose tags declare
// the index: the model, or its document struct.
func (ix *index) structField(column string) (reflect.StructField, bool) {
	for _, f := range db.Fields(ix.tagged()) {
		if f.Column == column {
			return ix.tagged().FieldByIndex(f.Index), true
		}
	}

	return reflect.StructField{}, false
}

// database returns the database engine's search: a model query of the rows
// SearchIndexed keeps whose text fields match the terms, with the search's
// filters and orders, or relevance without any, and then the key, newest
// first.
func (b *Builder[T]) database(ctx context.Context, ix *index) *model.Builder[T] {
	dialect := db.From(ctx).Dialect()
	q, blank := b.filtered(ix), strings.TrimSpace(b.terms) == ""
	if !blank {
		q = matching(q, ix, b.terms, dialect)
	}

	if columns := ix.fullText(); !blank && len(b.orders) == 0 && len(columns) > 0 && dialect != db.SQLite && dialect != db.SQLServer {
		q = q.OrderByRelevance(db.FullText{Columns: columns, Terms: b.terms})
	}
	hasKeyOrder := false
	for _, o := range b.orders {
		if o.Column == ix.Key.Column {
			hasKeyOrder = true
		}
		if o.Desc {
			q = q.OrderByDesc(o.Column)
		} else {
			q = q.OrderBy(o.Column)
		}
	}
	// Matches that tie stay on the same page from one request to the next.
	if !hasKeyOrder {
		q = q.OrderByDesc(ix.Key.Column)
	}

	return q.With(b.with...)
}

// filtered returns a model query of the rows SearchIndexed keeps that pass
// the search's filters, which prepare checked. Each filter's value goes to
// the query as given, so a comparison with nil is IS NULL, as in a model
// query.
func (b *Builder[T]) filtered(ix *index) *model.Builder[T] {
	q := indexedQuery[T]()
	for _, f := range b.filters {
		column := ix.table + "." + f.Column
		switch f.Op {
		case In:
			q = q.WhereIn(column, f.Values)
		case NotIn:
			q = q.WhereNotIn(column, f.Values)
		default:
			q = q.Where(column, f.Op.String(), f.Value)
		}
	}

	return q
}

// indexedQuery returns a model query of the rows that T's SearchIndexed
// keeps.
func indexedQuery[T any]() *model.Builder[T] {
	q := model.Query[T]()
	if indexed, ok := any(new(T)).(interface {
		SearchIndexed(q *model.Builder[T]) *model.Builder[T]
	}); ok {
		q = q.Scope(indexed.SearchIndexed)
	}

	return q
}

// matching returns q with the condition that one of the text fields
// matches the terms as a whole: like '%terms%' for text, like 'terms%' for
// prefix, and a full-text search of the fulltext fields together, which
// SQLite matches with like instead. The terms' %, _, and \ match as typed.
func matching[T any](q *model.Builder[T], ix *index, terms string, dialect db.Dialect) *model.Builder[T] {
	escaped := likeEscaper.Replace(terms)
	if dialect == db.SQLServer {
		escaped = sqlServerLikeEscaper.Replace(terms)
	}
	var likes []Field
	var fullText []string
	for _, f := range ix.Fields {
		switch {
		case f.Match == NoMatch, !ix.columns[f.Column]:
		case f.Match == FullText && dialect != db.SQLite && dialect != db.SQLServer:
			fullText = append(fullText, f.Column)
		default:
			likes = append(likes, f)
		}
	}
	applyLikes := func(q *model.Builder[T]) *model.Builder[T] {
		for _, f := range likes {
			pattern := "%" + escaped + "%"
			if f.Match == Prefix {
				pattern = escaped + "%"
			}
			q = q.OrWhereRaw(like(dialect, ix.table+"."+f.Column), pattern, likeEscape)
		}

		return q
	}
	if dialect == db.Postgres && len(fullText) > 0 && len(likes) > 0 {
		// On PostgreSQL, ORing a full-text predicate with an unindexed like
		// keeps the full-text index unused and runs to_tsvector on every row.
		// Unioning the filtered keys lets each branch use its own indexes,
		// pushes outer filters into both scans, and spills cleanly on common
		// terms.
		keys := q.Reorder()
		likeKeys := keys.WhereGroup(applyLikes).Select(ix.Key.Column)
		fullTextKeys := keys.WhereFullText(db.FullText{Columns: fullText, Terms: terms}).Select(ix.Key.Column)

		return indexedQuery[T]().WhereIn(ix.Key.Column, likeKeys.Union(fullTextKeys))
	}

	return q.WhereGroup(func(q *model.Builder[T]) *model.Builder[T] {
		q = applyLikes(q)
		if len(fullText) > 0 {
			q = q.OrWhereGroup(func(q *model.Builder[T]) *model.Builder[T] {
				return q.WhereFullText(db.FullText{Columns: fullText, Terms: terms})
			})
		}

		return q
	})
}

// likeEscape is the escape character of the like patterns that matching
// builds, on every database.
const likeEscape = `\`

// likeEscaper escapes the characters a like pattern gives a meaning to.
var likeEscaper = strings.NewReplacer(likeEscape, likeEscape+likeEscape, "%", likeEscape+"%", "_", likeEscape+"_")

var sqlServerLikeEscaper = strings.NewReplacer(likeEscape, likeEscape+likeEscape, "%", likeEscape+"%", "_", likeEscape+"_", "[", likeEscape+"[")

// like returns a condition that column matches a pattern, ignoring case,
// with the pattern and the escape character as its arguments.
func like(dialect db.Dialect, column string) string {
	column = dialect.Quote(column)
	switch dialect {
	case db.Postgres:
		return column + " ilike ? escape ?"
	case db.MySQL, db.MariaDB, db.SQLServer:
		return "lower(" + column + ") like lower(?) escape ?"
	}

	return column + " like ? escape ?"
}

// fullText returns the columns of the fields tagged fulltext.
func (ix *index) fullText() []string {
	var columns []string
	for _, f := range ix.Fields {
		if f.Match == FullText && ix.columns[f.Column] {
			columns = append(columns, f.Column)
		}
	}

	return columns
}

// maxHits is how many matches Get and Keys return without a limit, on an
// engine that keeps an index.
const maxHits = 1000

// request returns what the search asks an engine for the matches from
// offset, at most limit of them, or maxHits without a limit. count asks for
// the number that match in all, and vector is the terms' embedding for a
// semantic or hybrid search.
func (b *Builder[T]) request(offset, limit int, count bool, vector db.Vector) Request {
	if limit <= 0 {
		limit = maxHits
	}
	filters := make([]Filter, len(b.filters))
	for i, f := range b.filters {
		filters[i] = indexed(f)
	}

	terms := b.terms
	if strings.TrimSpace(terms) == "" {
		terms = ""
	}
	request := Request{Terms: terms, Mode: b.mode, Vector: vector, Filters: filters, Orders: b.orders, Offset: offset, Limit: limit, Count: count, Options: b.options}
	if b.mode != TextSearch {
		request.MinSimilarity = b.minSimilarity
	}
	if b.mode == HybridSearch {
		request.TextWeight, request.SemanticWeight = b.weighed()
	}

	return request
}

// found returns the keys of the matches from offset, at most limit of them,
// best match first, and with count, the number that match in all. Without a
// limit, the database engine returns every match, and an engine that keeps
// an index the first maxHits. On the database engine, a hybrid search has the
// matches it fused.
func (b *Builder[T]) found(ctx context.Context, s *Searcher, ix *index, vector db.Vector, offset, limit int, count bool) ([]any, int, error) {
	if s.engine != nil {
		hits, err := s.engine.Search(ctx, &ix.Index, b.request(offset, limit, count, vector))
		if err != nil {
			return nil, 0, err
		}
		keys, err := ix.parseKeys(hits.Keys)
		return keys, hits.Total, err
	}
	if b.mode == HybridSearch {
		keys, err := b.hybrid(ctx, ix, vector)
		from := min(offset, len(keys))
		to := len(keys)
		if limit > 0 {
			to = min(from+limit, to)
		}
		return keys[from:to], len(keys), err
	}
	var q *db.Query
	if b.mode == SemanticSearch {
		q = b.semantic(ix, vector)
	} else {
		q = b.database(ctx, ix).Select(ix.Key.Column)
	}
	total := 0
	if count {
		var err error
		if total, err = q.Count(ctx); err != nil {
			return nil, 0, err
		}
	}
	if limit > 0 {
		q = q.Limit(limit)
	}
	keys, err := ix.keys(ctx, q.Offset(offset))

	return keys, total, err
}

// load returns the models with keys in their order, through SearchIndexed
// and With, leaving out the keys whose rows are gone, which an index that's
// behind the database still holds.
func (b *Builder[T]) load(ctx context.Context, ix *index, keys []any) ([]T, error) {
	if len(keys) == 0 {
		return []T{}, nil
	}
	found, err := indexedQuery[T]().WhereIn(ix.keyColumn(), keys).With(b.with...).Get(ctx)
	if err != nil {
		return []T{}, err
	}
	byKey := make(map[string]T, len(found))
	for _, m := range found {
		byKey[keyString(reflect.ValueOf(m).FieldByIndex(ix.Key.path).Interface())] = m
	}
	models := make([]T, 0, len(keys))
	for _, key := range keys {
		if m, ok := byKey[keyString(key)]; ok {
			models = append(models, m)
		}
	}

	return models, nil
}

// parseKeys returns the keys an engine found, which it returns as text, as
// the model's key type holds them.
func (ix *index) parseKeys(texts []string) ([]any, error) {
	keys := make([]any, len(texts))
	for i, text := range texts {
		key := reflect.New(ix.Key.goType)
		var err error
		switch k := key.Interface().(type) {
		case encoding.TextUnmarshaler:
			err = k.UnmarshalText([]byte(text))
		default:
			switch key.Elem().Kind() {
			case reflect.String:
				key.Elem().SetString(text)
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
				var n int64
				if n, err = strconv.ParseInt(text, 10, 64); err == nil {
					key.Elem().SetInt(n)
				}
			case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
				var n uint64
				if n, err = strconv.ParseUint(text, 10, 64); err == nil {
					key.Elem().SetUint(n)
				}
			default:
				err = fmt.Errorf("it's a %s", ix.Key.goType)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("search: the engine found the key %q in index %s, which isn't a key of %s: %w", text, ix.Name, ix.Model, err)
		}
		keys[i] = key.Elem().Interface()
	}

	return keys, nil
}
