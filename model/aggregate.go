package model

import (
	"context"
	"fmt"
	"reflect"
	"strconv"

	"go.laravel.com/db"
)

// An aggregateLoad is an aggregate of a relationship's rows to load into
// the field tagged for it, of the rows that query keeps when it isn't nil.
type aggregateLoad struct {
	relation, fn, column string
	query                constraint
}

// WithCount populates each model's count field (tagged model:"count" and named
// after the relationship plus Count) without loading the related models:
//
//	type Post struct {
//		// ...
//		Comments      []Comment `json:"comments,omitzero" model:"has_many"`
//		CommentsCount *int      `json:"comments_count,omitzero" model:"count"`
//	}
//
//	posts, err := model.Query[Post]().WithCount("comments").Get(ctx)
//
// Using *int with omitzero leaves the count out of JSON when it wasn't loaded,
// while a loaded count of 0 still encodes as 0. Plain integer fields are also
// supported.
//
// WithCount panics if any relation does not exist, is a morph_to relationship,
// or has no matching count field on T.
func (b *Builder[T]) WithCount(relations ...string) *Builder[T] {
	c := b
	for _, relation := range relations {
		c = c.withAggregate(relation, "count", "", nil)
	}

	return c
}

// WithCountQuery populates each model's count field for relation like
// [Builder.WithCount], counting only related models that match query's
// clauses, such as approved comments.
func (b *Builder[T]) WithCountQuery[R any](relation string, query func(*Builder[R]) *Builder[R]) *Builder[T] {
	b.schema.aggregated(relation, "count", "")
	checkRelated[R](b.schema, relation, "WithCountQuery")

	return b.withAggregate(relation, "count", "", constrain(query))
}

// WithSum computes the sum of column across each model's related rows without
// loading them and stores the result in the field tagged
// model:"sum=relation.column":
//
//	type User struct {
//		// ...
//		Posts      []Post `json:"posts,omitzero" model:"has_many"`
//		PostsVotes *int64 `json:"posts_votes,omitzero" model:"sum=posts.votes"`
//	}
//
//	users, err := model.Query[User]().WithSum("posts", "votes").Get(ctx)
//
// Models with no related rows receive nil for a pointer field (or 0 for a value
// field).
func (b *Builder[T]) WithSum(relation, column string) *Builder[T] {
	return b.withAggregate(relation, "sum", column, nil)
}

// WithAvg computes the average of column across each model's related rows and
// stores the result in the field tagged model:"avg=relation.column". Use a
// pointer type such as *float64 when a model may have no related rows, in
// which case the field remains nil.
func (b *Builder[T]) WithAvg(relation, column string) *Builder[T] {
	return b.withAggregate(relation, "avg", column, nil)
}

// WithMin computes the minimum value of column across each model's related
// rows and stores the result in the field tagged model:"min=relation.column".
// Use a pointer field when a model may have no related rows so it remains nil.
func (b *Builder[T]) WithMin(relation, column string) *Builder[T] {
	return b.withAggregate(relation, "min", column, nil)
}

// WithMax computes the maximum value of column across each model's related
// rows and stores the result in the field tagged model:"max=relation.column".
// Use a pointer field when a model may have no related rows so it remains nil.
func (b *Builder[T]) WithMax(relation, column string) *Builder[T] {
	return b.withAggregate(relation, "max", column, nil)
}

// WithExists populates each model's boolean field (*bool or bool) tagged
// model:"exists=relation" indicating whether at least one related row exists,
// without loading the related models. Using *bool with omitzero leaves the
// field out of JSON when unloaded while still encoding false when loaded.
func (b *Builder[T]) WithExists(relations ...string) *Builder[T] {
	c := b
	for _, relation := range relations {
		c = c.withAggregate(relation, "exists", "", nil)
	}

	return c
}

// LoadCount populates count fields on an already-loaded model, as described by
// [Builder.WithCount]:
//
//	user, err := model.Find[User](ctx, r.PathValue("user"))
//	if err != nil {
//		return web.Fail(err)
//	}
//	err = model.LoadCount(ctx, &user, "posts")
//
// When querying multiple models, prefer [Builder.WithCount] to load counts in
// a single query.
func LoadCount[T any](ctx context.Context, m *T, relations ...string) error {
	return query[T]().WithCount(relations...).load(ctx, values(m))
}

// LoadExists populates model:"exists=relation" fields on an already-loaded
// model, as described by [Builder.WithExists].
func LoadExists[T any](ctx context.Context, m *T, relations ...string) error {
	return query[T]().WithExists(relations...).load(ctx, values(m))
}

// LoadSum populates the model:"sum=relation.column" field on an already-loaded
// model, as described by [Builder.WithSum]:
//
//	err := model.LoadSum(ctx, &user, "posts", "votes")
func LoadSum[T any](ctx context.Context, m *T, relation, column string) error {
	return query[T]().WithSum(relation, column).load(ctx, values(m))
}

// LoadAvg populates the model:"avg=relation.column" field on an already-loaded
// model, as described by [Builder.WithAvg].
func LoadAvg[T any](ctx context.Context, m *T, relation, column string) error {
	return query[T]().WithAvg(relation, column).load(ctx, values(m))
}

// LoadMin populates the model:"min=relation.column" field on an already-loaded
// model, as described by [Builder.WithMin].
func LoadMin[T any](ctx context.Context, m *T, relation, column string) error {
	return query[T]().WithMin(relation, column).load(ctx, values(m))
}

// LoadMax populates the model:"max=relation.column" field on an already-loaded
// model, as described by [Builder.WithMax].
func LoadMax[T any](ctx context.Context, m *T, relation, column string) error {
	return query[T]().WithMax(relation, column).load(ctx, values(m))
}

func values[T any](m *T) []reflect.Value {
	return []reflect.Value{reflect.ValueOf(m).Elem()}
}

func (b *Builder[T]) withAggregate(relation, fn, column string, query constraint) *Builder[T] {
	r, _ := b.schema.aggregated(relation, fn, column)
	if column != "" {
		schemaFor(r.related).column(column)
	}

	return b.withLoading(loading{aggregates: []aggregateLoad{{relation, fn, column, query}}})
}

// aggregated returns the relationship called name, and its field tagged
// with the aggregate fn of column. It panics when it has no such field.
func (s *schema) aggregated(name, fn, column string) (*relation, aggregateField) {
	r := s.relation(name)
	if r.kind == morphTo {
		panic(fmt.Sprintf("model: %s's %s is a morph_to relationship, which refers to one model, so it has no %s: filter with Has instead", s.name, name, fn))
	}
	for _, a := range r.aggregates {
		if a.fn == fn && a.column == column {
			return r, a
		}
	}
	if fn == "count" {
		panic(fmt.Sprintf("model: %s's %s has no count field: add %sCount *int `json:\"%s_count,omitzero\" model:\"count\"`", s.name, name, r.fieldName, name))
	}
	tag := fn + "=" + name
	if column != "" {
		tag += "." + column
	}
	panic(fmt.Sprintf("model: %s has no field for the %s of its %s: add a field tagged model:%q", s.name, fn, name, tag))
}

// An inlinedAggregate is a correlatable aggregate folded into the parent model
// query's SELECT list, paired with the model field it populates.
type inlinedAggregate struct {
	alias     string
	fn        string
	field     aggregateField
	local     field
	fieldType reflect.Type
	valueType reflect.Type
	scanType  reflect.Type
}

// prepareAggregates folds correlatable exists, min, and max aggregates into q's
// SELECT list when b is a plain model query, returning the updated query, the
// inlined aggregate descriptors, and the remaining eager loaders.
func (b *Builder[T]) prepareAggregates(ctx context.Context, q *db.Query) (*db.Query, []inlinedAggregate, loading) {
	if len(b.loading.aggregates) == 0 || b.nonInline {
		return q, nil, b.loading
	}

	var inlined []inlinedAggregate
	var remaining []aggregateLoad
	nextAlias := 0
	for _, a := range b.loading.aggregates {
		r, f := b.schema.aggregated(a.relation, a.fn, a.column)
		related := schemaFor(r.related)
		k := r.keys(b.schema, related)
		sub, isExists, ok := correlatedAggregate(ctx, b.schema, r, related, k, a)
		if !ok {
			remaining = append(remaining, a)
			continue
		}

		var alias string
		for {
			candidate := "laravel_aggregate_" + strconv.Itoa(nextAlias)
			nextAlias++
			if _, taken := b.schema.fieldByColumn[candidate]; !taken {
				alias = candidate
				break
			}
		}
		if isExists {
			q = q.SelectExists(sub, alias)
		} else {
			q = q.SelectSub(sub, alias)
		}

		fieldType := b.schema.typ.FieldByIndex(f.index).Type
		valueType := fieldType
		if valueType.Kind() == reflect.Pointer {
			valueType = valueType.Elem()
		}
		scanType := valueType
		if isExists {
			scanType = reflect.TypeFor[bool]()
		}
		inlined = append(inlined, inlinedAggregate{
			alias:     alias,
			fn:        a.fn,
			field:     f,
			local:     b.schema.keyField(k.local, r),
			fieldType: fieldType,
			valueType: valueType,
			scanType:  scanType,
		})
	}

	if len(inlined) == 0 {
		return q, nil, b.loading
	}

	return q, inlined, loading{loads: b.loading.loads, aggregates: remaining}
}

// getInlined runs q with inlined aggregate columns, scans each row into T and
// copies every inlined aggregate value onto its target field.
func (b *Builder[T]) getInlined(ctx context.Context, q *db.Query, inlined []inlinedAggregate) ([]T, error) {
	extra := make([]reflect.StructField, len(inlined))
	for i, inl := range inlined {
		extra[i] = reflect.StructField{
			Name: "LaravelAggregate" + strconv.Itoa(i),
			Type: reflect.PointerTo(inl.scanType),
			Tag:  reflect.StructTag(`db:"` + inl.alias + `"`),
		}
	}

	rows := reflect.New(reflect.SliceOf(b.schema.rowType(b.schema.typ, extra...))).Elem()
	if err := q.GetInto(ctx, rows.Addr().Interface()); err != nil {
		return nil, err
	}

	models := make([]T, rows.Len())
	for i := range rows.Len() {
		row := rows.Index(i)
		m := b.schema.fromRow(row)
		for j, inl := range inlined {
			_, hasKey := keyValue(inl.local.Value(m))
			scanned := row.Field(b.schema.extraField + j)
			var val reflect.Value
			ok := !scanned.IsNil()
			if ok {
				val = scanned.Elem()
			}
			setAggregateField(m.FieldByIndex(inl.field.index), inl.fieldType, inl.valueType, inl.fn, hasKey, true, val, ok)
		}
		models[i] = m.Interface().(T)
	}

	return models, nil
}

// correlatedAggregate builds a correlated subquery for a when correlation
// outperforms grouping, or reports false to stay on the grouped path.
func correlatedAggregate(ctx context.Context, parent *schema, r *relation, related *schema, k keys, a aggregateLoad) (sub *db.Query, isExists bool, ok bool) {
	if r.ofMany != nil || r.kind == belongsTo {
		return nil, false, false
	}

	outerLocal := parent.table + "." + k.local
	shadows := r.shadowsOuter(parent, related, parent.table)

	switch a.fn {
	case "exists":
		q := r.rows(parent, related, nil)
		if a.query != nil {
			q, _ = a.query(q)
		}
		if shadows {
			return existsSubquery(outerLocal, q.Reselect(k.remote+" as laravel_key").Reorder()), true, true
		}

		return q.Reselect().SelectRaw("1").WhereColumn(k.remote, "=", outerLocal).Reorder(), true, true

	case "min", "max":
		switch r.kind {
		case hasOne, hasMany, morphOne, morphMany:
		default:
			return nil, false, false
		}
		if a.query != nil {
			return nil, false, false
		}
		q, complexScope := r.scopedQuery(r.base(parent, related), related)
		if complexScope {
			return nil, false, false
		}

		col := related.column(a.column)
		keyCol, valCol := k.remote, col
		if shadows {
			inner := q.Reselect(k.remote+" as laravel_key", col+" as laravel_value").Reorder()
			q = db.TableSub(inner, "laravel_agg")
			keyCol, valCol = "laravel_agg.laravel_key", "laravel_agg.laravel_value"
		} else {
			q = q.Reorder()
		}

		return extremeQuery(q.WhereColumn(keyCol, "=", outerLocal), db.From(ctx).Dialect(), a.fn, keyCol, valCol, ""), false, true

	default:
		return nil, false, false
	}
}

// extremeQuery projects the minimum or maximum value of valCol from q. On
// MySQL and MariaDB, an ordered LIMIT 1 query lets the optimizer use an index
// on (keyCol, valCol) rather than scanning every matching row.
func extremeQuery(q *db.Query, dialect db.Dialect, fn, keyCol, valCol, alias string) *db.Query {
	suffix := ""
	if alias != "" {
		suffix = " as " + alias
	}
	if dialect == db.MySQL || dialect == db.MariaDB {
		q = q.Reselect(valCol + suffix).WhereNotNull(valCol)
		if fn == "max" {
			return q.OrderByDesc(keyCol).OrderByDesc(valCol).Limit(1)
		}

		return q.OrderBy(keyCol).OrderBy(valCol).Limit(1)
	}

	return q.Reselect().SelectRaw(fn + "(" + dialect.Quote(valCol) + ")" + suffix)
}

// setAggregateField assigns one loaded aggregate value to target, handling
// pointer fields, counts, exists, and missing keys consistently across both
// inlined and follow-up loads.
func setAggregateField(target reflect.Value, fieldType, valueType reflect.Type, fn string, hasKey, correlated bool, value reflect.Value, ok bool) {
	target.SetZero()
	switch {
	case fn == "count" && ok:
		value = value.Convert(valueType)
	case fn == "count":
		value, ok = reflect.Zero(valueType), true
	case fn == "exists" && hasKey:
		exists := ok && ((correlated && value.Bool()) || (!correlated && value.Int() > 0))
		value, ok = reflect.ValueOf(exists).Convert(valueType), true
	}
	switch {
	case !ok:
	case target.Kind() == reflect.Pointer:
		target.Set(reflect.New(fieldType.Elem()))
		target.Elem().Set(value)
	default:
		target.Set(value)
	}
}

// loadAggregate reads the aggregate of every model's related rows in one
// query, and sets each model's field for it. A model without related rows
// counts 0, and holds the zero value of another aggregate's field.
func (s *schema) loadAggregate(ctx context.Context, models []reflect.Value, a aggregateLoad) error {
	r, f := s.aggregated(a.relation, a.fn, a.column)
	related := schemaFor(r.related)
	k := r.keys(s, related)
	local := s.keyField(k.local, r)
	fieldType := models[0].FieldByIndex(f.index).Type()
	valueType := fieldType
	if valueType.Kind() == reflect.Pointer {
		valueType = valueType.Elem()
	}

	sub, isExists, correlated := correlatedAggregate(ctx, s, r, related, k, a)
	counts := a.fn == "count" || (a.fn == "exists" && !correlated)
	scanType := valueType
	switch {
	case correlated && isExists:
		scanType = reflect.TypeFor[bool]()
	case counts:
		scanType = reflect.TypeFor[int64]()
	}

	values := map[string]reflect.Value{}
	if keys := keysOf(models, local); len(keys) > 0 {
		if correlated && len(keys) == 1 {
			key := keys[0]
			if isExists {
				single := r.rows(s, related, nil).Where(k.remote, "=", key)
				if a.query != nil {
					single, _ = a.query(single)
				}
				found, err := single.Reorder().Exists(ctx)
				if err != nil {
					return err
				}
				values[keyString(key)] = reflect.ValueOf(found)
			} else {
				base := r.scoped(r.base(s, related), related).Where(k.remote, "=", key).Reorder()
				single := extremeQuery(base, db.From(ctx).Dialect(), a.fn, k.remote, related.column(a.column), "laravel_value")
				rows := reflect.New(reflect.SliceOf(reflect.StructOf([]reflect.StructField{
					{Name: "LaravelValue", Type: reflect.PointerTo(scanType), Tag: `db:"laravel_value"`},
				}))).Elem()
				if err := single.GetInto(ctx, rows.Addr().Interface()); err != nil {
					return err
				}
				if rows.Len() > 0 {
					if value := rows.Index(0).Field(0); !value.IsNil() {
						values[keyString(key)] = value.Elem()
					}
				}
			}
		} else {
			rows := reflect.New(reflect.SliceOf(reflect.StructOf([]reflect.StructField{
				{Name: "LaravelParent", Type: reflect.TypeFor[any](), Tag: `db:"laravel_parent"`},
				{Name: "LaravelValue", Type: reflect.PointerTo(scanType), Tag: `db:"laravel_value"`},
			}))).Elem()

			var q *db.Query
			if correlated {
				parentLocal := s.table + "." + k.local
				q = db.Table(s.table).Select(parentLocal+" as laravel_parent").WhereIn(parentLocal, keys)
				if isExists {
					q = q.SelectExists(sub, "laravel_value")
				} else {
					q = q.SelectSub(sub, "laravel_value")
				}
				if k.local != s.key.Column {
					q = q.GroupBy(parentLocal)
				}
			} else {
				expr := "count(*)"
				if !counts {
					quoted := db.From(ctx).Dialect().Quote(related.column(a.column))
					if a.fn == "avg" && db.From(ctx).Dialect() == db.SQLServer {
						expr = "avg(cast(" + quoted + " as float))"
					} else {
						expr = a.fn + "(" + quoted + ")"
					}
				}
				q = r.rows(s, related, keys).WhereIn(k.remote, keys)
				if a.query != nil {
					q, _ = a.query(q)
				}
				q = q.Select(k.remote + " as laravel_parent").
					SelectRaw(expr + " as laravel_value").
					GroupBy(k.remote).
					Reorder()
			}
			if err := q.GetInto(ctx, rows.Addr().Interface()); err != nil {
				return err
			}
			for i := range rows.Len() {
				row := rows.Index(i)
				if value := row.Field(1); !value.IsNil() {
					values[keyString(row.Field(0).Interface())] = value.Elem()
				}
			}
		}
	}

	for _, m := range models {
		var value reflect.Value
		key, hasKey := keyValue(local.Value(m))
		ok := false
		if hasKey {
			value, ok = values[keyString(key)]
		}
		setAggregateField(m.FieldByIndex(f.index), fieldType, valueType, a.fn, hasKey, correlated, value, ok)
	}

	return nil
}
