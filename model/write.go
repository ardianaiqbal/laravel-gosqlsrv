package model

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/internal/scope"
)

// Find returns the model of type T whose primary key equals key, as described
// by [Builder.Find]. If no row matches, Find returns [*db.NotFoundError],
// which maps to HTTP 404:
//
//	post, err := model.Find[Post](r, r.PathValue("post"))
//	if err != nil {
//		return web.Fail(err)
//	}
func Find[T any](ctx context.Context, key any) (T, error) {
	return Query[T]().Find(ctx, key)
}

// FindMany returns the models of type T whose primary keys match keys, as
// described by [Builder.FindMany].
func FindMany[T any](ctx context.Context, keys any) ([]T, error) {
	return Query[T]().FindMany(ctx, keys)
}

// Create inserts m into the database and populates its fields with the stored
// row, including the generated ID and any database defaults. If CreatedAt or
// UpdatedAt is zero, Create sets it to the current UTC time truncated to the
// connection's precision.
//
// Every column is written, including zero values, except a zero ID and zero
// fields tagged db:",default", which let the database apply column defaults.
// PostgreSQL and SQLite return the stored row via RETURNING; MySQL and
// MariaDB read it back by ID in a second query.
//
// If *T implements [CreatingHook], Creating runs inside a transaction with the
// insert. Create then dispatches a [Created] event.
func Create[T any](ctx context.Context, m *T) error {
	s := writeSchema[T]("Create")
	create := func(ctx context.Context) error {
		if err := s.create(ctx, reflect.ValueOf(m).Elem()); err != nil {
			return err
		}

		return dispatcher(ctx).Dispatch(ctx, Created[T]{Model: *m})
	}

	hook, ok := any(m).(CreatingHook)
	if !ok {
		return create(ctx)
	}

	return db.Transaction(ctx, func(ctx context.Context) error {
		if err := hook.Creating(ctx); err != nil {
			return err
		}

		return create(ctx)
	})
}

// CreateMany inserts each element of models using [Create] inside a single
// transaction and updates each element with the stored row:
//
//	posts := []models.Post{{Title: "One", UserID: user.ID}, {Title: "Two", UserID: user.ID}}
//	err := model.CreateMany(ctx, posts)
//
// Each model runs its [CreatingHook] and queues a [Created] event until the
// transaction commits. If any insert fails, the transaction rolls back, no
// events are dispatched, and models is left unchanged.
func CreateMany[T any](ctx context.Context, models []T) error {
	writeSchema[T]("CreateMany")

	return createAll(ctx, models, Create[T])
}

// CreateRelated inserts related through one of m's relationships, setting its
// foreign key (and morph type for polymorphic relationships) from m before
// inserting it with [Create]:
//
//	comment := models.Comment{UserID: user.ID, Body: form.Body}
//	err := model.CreateRelated(ctx, &post, "comments", &comment)
//
// For a belongs_to_many or morph_to_many relationship, CreateRelated inserts
// both the related model and the join table row in one transaction:
//
//	tag := models.Tag{Name: "Go"}
//	err := model.CreateRelated(ctx, &post, "tags", &tag)
//
// CreateRelated runs [CreatingHook] and dispatches [Created] for related. It
// returns an error if m has a zero ID, and panics if relation is belongs_to,
// morph_to, read-only, or does not hold type R.
func CreateRelated[T, R any](ctx context.Context, m *T, relation string, related *R) error {
	create, err := creator[T, R](m, relation, "CreateRelated")
	if err != nil {
		return err
	}

	return create(ctx, related)
}

// CreateManyRelated inserts every element of related through one of m's
// relationships in a single transaction, as described by [CreateRelated]. If
// any insert fails, the transaction rolls back and related is left unchanged:
//
//	tags := []models.Tag{{Name: "Go"}, {Name: "Laravel"}}
//	err := model.CreateManyRelated(ctx, &post, "tags", tags)
func CreateManyRelated[T, R any](ctx context.Context, m *T, relation string, related []R) error {
	create, err := creator[T, R](m, relation, "CreateManyRelated")
	if err != nil {
		return err
	}

	return createAll(ctx, related, create)
}

// createAll creates copies of the models in a transaction, and copies them
// back once it commits.
func createAll[T any](ctx context.Context, models []T, create func(context.Context, *T) error) error {
	if len(models) == 0 {
		return nil
	}
	created := slices.Clone(models)
	err := db.Transaction(ctx, func(ctx context.Context) error {
		for i := range created {
			if err := create(ctx, &created[i]); err != nil {
				return err
			}
		}

		return nil
	})
	if err == nil {
		copy(models, created)
	}

	return err
}

// creator returns the function that creates an R through m's relationship.
// It panics when the relationship doesn't read R models or is belongs_to,
// and returns an error when m has no ID yet.
func creator[T, R any](m *T, relation, operation string) (func(context.Context, *R) error, error) {
	s := writeSchema[T](operation)
	r := s.relation(relation)
	if r.kind == morphTo {
		panic(fmt.Sprintf("model: %s creates a model whose row refers to the %s, but %s's %s is the %s's own type and key columns: create the parent with model.Create, then set it with model.Associate", operation, s.name, s.name, relation, s.name))
	}
	r.readOnly(s, operation)
	related := schemaFor(r.related)
	if reflect.TypeFor[R]() != related.model {
		panic(fmt.Sprintf("model: %s's %s are %s models, but %s was given a %s", s.name, relation, related.model, operation, reflect.TypeFor[R]()))
	}
	if r.kind == belongsTo {
		panic(fmt.Sprintf("model: %s creates a model whose row refers to the %s, but %s's %s is the %s's foreign key: create the %s with model.Create, then set the key", operation, s.name, s.name, relation, s.name, related.name))
	}
	v := reflect.ValueOf(m).Elem()
	if err := s.requireID(v, operation); err != nil {
		return nil, err
	}

	if r.kind.joined() {
		j := r.joinFor(s, related, s.keyOf(v))
		modelSchema := schemaOf[R]()
		return func(ctx context.Context, m *R) error {
			return db.Transaction(ctx, func(ctx context.Context) error {
				if err := Create(ctx, m); err != nil {
					return err
				}

				return j.insert(ctx, []any{modelSchema.keyOf(reflect.ValueOf(m).Elem())}, nil)
			})
		}, nil
	}

	relate, err := relater[R](s, r, related, v, operation)
	if err != nil {
		return nil, err
	}

	return func(ctx context.Context, m *R) error {
		if err := relate(m); err != nil {
			return err
		}

		return Create(ctx, m)
	}, nil
}

// relater returns the function that sets an R's foreign key to the key of
// the model that v holds, through r, a has_one or has_many relationship,
// or a morph_one or morph_many relationship, which sets R's type column to
// the model's morph name too. It returns an error when the model's key is
// null.
func relater[R any](s *schema, r *relation, related *schema, v reflect.Value, operation string) (func(m *R) error, error) {
	k := r.keys(s, related)
	local := s.keyField(k.local, r).Value(v)
	if _, ok := keyValue(local); !ok {
		return nil, fmt.Errorf("model: %s sets the keys of %s's %s, which refer to its %s, but this %s's %s is null", operation, s.name, r.name, k.local, s.name, k.local)
	}
	for local.Kind() == reflect.Pointer {
		local = local.Elem()
	}
	foreign := related.keyField(strings.TrimPrefix(k.remote, related.table+"."), r)
	var morphType *field
	if r.kind == morphOne || r.kind == morphMany {
		f := related.keyField(r.morph+"_type", r)
		morphType = &f
	}

	return func(m *R) error {
		v := reflect.ValueOf(m).Elem()
		if err := assign(foreign.Value(v), local.Interface()); err != nil {
			return fmt.Errorf("model: %s sets %s.%s to the %s's %s: %w", operation, related.name, foreign.Column, s.name, k.local, err)
		}
		if morphType != nil {
			if err := assign(morphType.Value(v), morphNameOf(s.model)); err != nil {
				return fmt.Errorf("model: %s sets %s.%s to the %s's morph name: %w", operation, related.name, morphType.Column, s.name, err)
			}
		}

		return nil
	}, nil
}

// writeSchema returns T's schema for a write. It panics when T is an
// element type such as UserRole: the write takes the model it embeds, so
// that the model's hooks run and its events dispatch.
func writeSchema[T any](operation string) *schema {
	s := schemaOf[T]()
	if s.join != nil {
		panic(fmt.Sprintf("model: %s takes a model, but %s holds a %s with its join row: pass the %[3]s it embeds, such as &x.%[3]s", operation, reflect.TypeFor[T](), s.name))
	}

	return s
}

func (s *schema) create(ctx context.Context, v reflect.Value) error {
	at := stampTime(ctx)
	stamp(v, s.createdAt, at, true)
	stamp(v, s.updatedAt, at, true)

	values := make(db.Values, len(s.fields))
	for _, f := range s.fields {
		value := f.Value(v)
		if value.IsZero() && (f.fallback || f.Column == s.key.Column) {
			continue
		}
		values[f.Column] = value.Interface()
	}

	return s.insert(ctx, v, values)
}

// Save updates every non-key, non-created_at column of an existing model,
// updates UpdatedAt, and reloads m from the stored row. It returns an error if
// m has a zero ID, or [*db.NotFoundError] if the row no longer exists.
//
// If *T implements [UpdatingHook], Updating runs first. Save then dispatches
// an [Updated] event; when listeners are registered, Save locks and reads the
// previous row in the same transaction to populate [Updated.Changes].
func Save[T any](ctx context.Context, m *T) error {
	s := writeSchema[T]("Save")
	v := reflect.ValueOf(m).Elem()
	if err := s.requireID(v, "Save"); err != nil {
		return err
	}
	stamp(v, s.updatedAt, stampTime(ctx), false)

	values := db.Values{}
	for _, f := range s.fields {
		if f.Column != s.key.Column && (s.createdAt == nil || f.Column != s.createdAt.Column) {
			values[f.Column] = f.Value(v).Interface()
		}
	}

	if !dispatcher(ctx).HasListeners(ctx, Updated[T]{}) {
		return updating(ctx, m, values, false, nil)
	}

	return db.Transaction(ctx, func(ctx context.Context) error {
		before, err := Query[T]().Where(s.key.Column, "=", s.keyOf(v)).LockForUpdate().First(ctx)
		if err != nil {
			return err
		}

		return updating(ctx, m, values, false, &before)
	})
}

// Update writes only the columns in values whose new value differs from m's
// current field (plus updated_at unless values sets it), then refreshes those
// fields on m from the database. Values may include [db.Expr] expressions,
// which are always written:
//
//	err := model.Update(ctx, &post, db.Values{"title": form.Title, "views": db.Raw("views + 1")})
//
// If every entry in values matches m's current fields, Update runs no query,
// skips hooks, and dispatches no event. Update returns an error if m has a
// zero ID, or [*db.NotFoundError] if the row no longer exists. If *T
// implements [UpdatingHook], Updating runs before the write, and Update
// dispatches an [Updated] event afterward.
func Update[T any](ctx context.Context, m *T, values db.Values) error {
	s := writeSchema[T]("Update")
	v := reflect.ValueOf(m).Elem()
	if err := s.requireID(v, "Update"); err != nil {
		return err
	}
	values = s.dirty(v, s.expand(resolveValues(values)))
	if len(values) == 0 {
		return nil
	}
	values = s.touched(ctx, values)
	before := *m

	return updating(ctx, m, values, true, &before)
}

type optionalValue interface {
	OptionalValue() (any, bool)
}

// resolveValues returns values with any optional values (such as
// validation.Sometimes) unwrapped when present and omitted when absent.
func resolveValues(values db.Values) db.Values {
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

	return resolved
}

// Increment atomically adds by to column on m's database row (column = column
// + by) so concurrent requests do not overwrite each other, then updates that
// field on m with the stored value:
//
//	err := model.Increment(ctx, &post, "views", 1)
//
// Increment updates updated_at, runs [UpdatingHook], and dispatches [Updated]
// just like [Update].
func Increment[T any](ctx context.Context, m *T, column string, by int64) error {
	return Update(ctx, m, db.Values{column: adding(ctx, column, by)})
}

// Decrement atomically subtracts by from column on m's database row and
// updates that field on m, as described by [Increment].
func Decrement[T any](ctx context.Context, m *T, column string, by int64) error {
	return Update(ctx, m, db.Values{column: adding(ctx, column, -by)})
}

func adding(ctx context.Context, column string, by int64) db.Expr {
	return db.Raw(quote(db.From(ctx), column)+" + ?", by)
}

// updating writes values to the model's row, after its Updating hook when
// it has one, in a transaction with the update. With named, it reads back
// only the columns it writes, and otherwise every column. With before, the
// model as its row was, it then dispatches an [Updated] event.
func updating[T any](ctx context.Context, m *T, values db.Values, named bool, before *T) error {
	s := schemaOf[T]()
	v := reflect.ValueOf(m).Elem()
	write := func(ctx context.Context, values db.Values) error {
		if len(values) == 0 {
			return nil
		}
		var returned []string
		if named {
			for column := range values {
				if column := jsonColumn(column); !slices.Contains(returned, column) {
					returned = append(returned, column)
				}
			}
			slices.Sort(returned)
		}
		if err := s.update(ctx, v, values, returned); err != nil || before == nil {
			return err
		}

		return dispatcher(ctx).Dispatch(ctx, Updated[T]{Model: *m, Changes: s.changes(reflect.ValueOf(before).Elem(), v, values)})
	}

	hook, ok := v.Addr().Interface().(UpdatingHook)
	if !ok {
		return write(ctx, values)
	}

	return db.Transaction(ctx, func(ctx context.Context) error {
		values := maps.Clone(values)
		if err := hook.Updating(ctx, values); err != nil {
			return err
		}
		values = s.expand(values)
		for column := range values {
			s.field(jsonColumn(column))
		}

		return write(ctx, values)
	})
}

// Delete removes m's row from the database. If the row no longer exists,
// Delete returns [*db.NotFoundError]. If *T implements [DeletingHook],
// Deleting runs inside a transaction with the delete. Delete then dispatches a
// [Deleted] event.
func Delete[T any](ctx context.Context, m *T) error {
	s := writeSchema[T]("Delete")
	remove := func(ctx context.Context) error {
		deleted, err := db.Table(s.table).Where(s.key.Column, "=", s.keyOf(reflect.ValueOf(m).Elem())).Delete(ctx)
		if err != nil {
			return err
		}
		if deleted == 0 {
			return &db.NotFoundError{Table: s.table}
		}

		return dispatcher(ctx).Dispatch(ctx, Deleted[T]{Model: *m})
	}

	hook, ok := any(m).(DeletingHook)
	if !ok {
		return remove(ctx)
	}

	return db.Transaction(ctx, func(ctx context.Context) error {
		if err := hook.Deleting(ctx); err != nil {
			return err
		}

		return remove(ctx)
	})
}

// Is reports whether a and b represent the same database row by comparing
// their non-zero primary keys while ignoring other fields:
//
//	fromAuthor := model.Is(comment.User, post.User)
//
// Is returns false if either pointer is nil or has a zero primary key.
func Is[T any](a, b *T) bool {
	if a == nil || b == nil {
		return false
	}
	s := schemaOf[T]()
	ka, okA := keyValue(s.key.Value(reflect.ValueOf(a).Elem()))
	kb, okB := keyValue(s.key.Value(reflect.ValueOf(b).Elem()))

	return okA && okB && !reflect.ValueOf(ka).IsZero() && keyString(ka) == keyString(kb)
}

// Replicate returns a copy of m prepared for insertion as a new row, with its
// ID, timestamps, loaded relationships, and aggregate counts cleared:
//
//	billing := model.Replicate(shipping)
//	billing.Kind = "billing"
//	err := model.Create(ctx, &billing)
//
// Zero out any additional fields before calling [Create] to let the database
// apply their default or NULL values.
func Replicate[T any](m T) T {
	s := writeSchema[T]("Replicate")
	v := WithoutRelations(reflect.ValueOf(m))
	for _, f := range []*field{&s.key, s.createdAt, s.updatedAt} {
		if f != nil {
			unshared(v, f.Index).SetZero()
		}
	}

	return v.Interface().(T)
}

// unshared returns the field of v at index, after pointing each embedded
// pointer on the way to it at a copy, so setting the field leaves the
// struct that v shares the pointer with as it was.
func unshared(v reflect.Value, index []int) reflect.Value {
	for i, x := range index {
		if i > 0 && v.Kind() == reflect.Pointer {
			copied := reflect.New(v.Type().Elem())
			if !v.IsNil() {
				copied.Elem().Set(v.Elem())
			}
			v.Set(copied)
			v = copied.Elem()
		}
		v = v.Field(x)
	}

	return v
}

// Refresh reloads m's row from the database in place and re-fetches any
// relationships that are currently loaded on m. If the row no longer exists,
// Refresh returns [*db.NotFoundError] and leaves m unchanged.
func Refresh[T any](ctx context.Context, m *T) error {
	s := writeSchema[T]("Refresh")
	var held []string
	v := reflect.ValueOf(m).Elem()
	for _, r := range s.relations {
		if field := v.FieldByIndex(r.index); !field.IsNil() {
			held = append(held, r.name)
		}
	}
	fresh, err := Query[T]().With(held...).Where(s.key.Column, "=", s.keyOf(v)).First(ctx)
	if err == nil {
		*m = fresh
	}

	return err
}

// Fresh fetches a fresh copy of m's row from the database without modifying m
// or loading relationships. If the row no longer exists, Fresh returns
// [*db.NotFoundError].
func Fresh[T any](ctx context.Context, m *T) (T, error) {
	s := writeSchema[T]("Fresh")

	return Query[T]().Where(s.key.Column, "=", s.keyOf(reflect.ValueOf(m).Elem())).First(ctx)
}

// Destroy loads and deletes the models whose primary keys are in keys inside a
// single transaction, returning the number of deleted rows:
//
//	deleted, err := model.Destroy[Post](ctx, form.PostIDs...)
//
// Each matched model runs its [DeletingHook] and dispatches [Deleted]. Missing
// keys are skipped. To delete rows directly without running hooks or events,
// call [Builder.Delete].
func Destroy[T any, K any](ctx context.Context, keys ...K) (int64, error) {
	s := writeSchema[T]("Destroy")
	if len(keys) == 0 {
		return 0, nil
	}

	var deleted int64
	err := db.Transaction(ctx, func(ctx context.Context) error {
		models, err := Query[T]().WhereIn(s.key.Column, keys).Get(ctx)
		if err != nil {
			return err
		}
		for i := range models {
			if err := Delete(ctx, &models[i]); err != nil {
				return err
			}
			deleted++
		}

		return nil
	})
	if err != nil {
		return 0, err
	}

	return deleted, nil
}

// Keys extracts the primary key of each model in models in order:
//
//	posts, err := model.Query[Post]().WhereIn("user_id", model.Keys(users)).Get(ctx)
func Keys[T any](models []T) []any {
	s := schemaOf[T]()
	keys := make([]any, len(models))
	for i := range models {
		keys[i] = s.keyOf(reflect.ValueOf(&models[i]).Elem())
	}

	return keys
}

// FirstOrCreate returns the first model matching attributes, or inserts a new
// model combining attributes and values if none exists, dispatching [Created].
// The created return value reports whether a new row was inserted:
//
//	user, created, err := model.FirstOrCreate[User](ctx, db.Values{"email": email}, db.Values{"name": name})
//
// Add a unique index on the attributes columns so concurrent calls race
// safely: if another request inserts the same row first, FirstOrCreate catches
// the unique constraint violation and returns the existing row with created
// set to false.
func FirstOrCreate[T any](ctx context.Context, attributes, values db.Values) (m T, created bool, err error) {
	query := Query[T]()
	s := query.schema
	for _, column := range slices.Sorted(maps.Keys(attributes)) {
		query = query.Where(column, "=", attributes[column])
	}
	values = s.expand(resolveValues(values))
	for column := range values {
		s.field(column)
	}

	conn := db.From(ctx)
	query = query.On(conn.Writer())
	m, err = query.First(ctx)
	if !errors.Is(err, sql.ErrNoRows) {
		return m, false, err
	}

	row := db.Values{}
	maps.Copy(row, s.expand(attributes))
	maps.Copy(row, values)
	at := stampTime(ctx)
	for _, f := range []*field{s.createdAt, s.updatedAt} {
		if f == nil {
			continue
		}
		if _, set := row[f.Column]; !set {
			row[f.Column] = at
		}
	}

	// On PostgreSQL a failed statement ends the transaction it's in, so
	// inside one the insert runs in a savepoint. A Creating hook runs in a
	// transaction with the insert.
	insert := func(ctx context.Context) error {
		v := reflect.ValueOf(&m).Elem()
		row, err := s.creating(ctx, v, row)
		if err != nil {
			return err
		}
		if err := s.insert(ctx, v, row); err != nil {
			return err
		}

		return dispatcher(ctx).Dispatch(ctx, Created[T]{Model: m})
	}
	if _, hooked := any(&m).(CreatingHook); hooked || conn.InTransaction() {
		err = db.Transaction(ctx, insert)
	} else {
		err = insert(ctx)
	}
	if db.IsUniqueViolation(err) {
		// MySQL's plain reads in a transaction see the rows as of its first
		// read, so only a locking read sees the row another request committed.
		if existing, findErr := query.SharedLock().First(ctx); findErr == nil {
			return existing, false, nil
		}
	}

	return m, err == nil, err
}

// UpdateOrCreate updates the first model matching attributes with values using
// [Update], or creates a new model from attributes and values using
// [FirstOrCreate] when none exists. The created return value reports whether a
// new row was inserted.
func UpdateOrCreate[T any](ctx context.Context, attributes, values db.Values) (m T, created bool, err error) {
	values = resolveValues(values)
	m, created, err = FirstOrCreate[T](ctx, attributes, values)
	if err != nil || created || len(values) == 0 {
		return m, created, err
	}

	return m, false, Update(ctx, &m, values)
}

// Upsert inserts models and updates conflicting rows identified by the unique
// columns (which must have a unique index), returning the number of affected
// rows reported by the database.
//
// Pass update to choose which columns are overwritten on conflict; when update
// is empty, Upsert updates every column except ID, created_at, and unique
// columns. Zero IDs and zero db:",default" fields are omitted when zero across
// all models, and timestamps are populated automatically.
func Upsert[T any](ctx context.Context, models []T, unique []string, update ...string) (int64, error) {
	s := writeSchema[T]("Upsert")
	for _, column := range slices.Concat(unique, update) {
		s.field(column)
	}
	if len(models) == 0 {
		return 0, nil
	}

	columns, rows := rowsOf(ctx, s, models)
	if len(update) == 0 {
		update = []string{}
		for _, f := range columns {
			if f.Column != s.key.Column && (s.createdAt == nil || f.Column != s.createdAt.Column) && !slices.Contains(unique, f.Column) {
				update = append(update, f.Column)
			}
		}
	}
	if s.updatedAt != nil && !slices.Contains(update, s.updatedAt.Column) {
		update = append(slices.Clip(update), s.updatedAt.Column)
	}

	return db.Table(s.table).Upsert(ctx, rows, unique, update)
}

// InsertMany bulk-inserts models using multi-row INSERT statements inside a
// single transaction, suitable for seeding large datasets:
//
//	err := model.InsertMany(ctx, comments)
//
// InsertMany skips hooks and events and leaves models unmodified (their IDs
// remain zero). Unset timestamps are set to the current time, zero IDs and
// zero db:",default" fields are omitted when zero across all models, and
// batches stay under 30,000 bound parameters per statement.
func InsertMany[T any](ctx context.Context, models []T) error {
	s := writeSchema[T]("InsertMany")
	if len(models) == 0 {
		return nil
	}

	columns, rows := rowsOf(ctx, s, models)
	size := max(1, maxBindings/max(1, len(columns)))
	if db.From(ctx).Dialect() == db.SQLServer {
		size = min(1000, max(1, 2000/max(1, len(columns))))
	}

	return db.Transaction(ctx, func(ctx context.Context) error {
		for chunk := range slices.Chunk(rows, size) {
			if err := db.Table(s.table).Insert(ctx, chunk...); err != nil {
				return err
			}
		}

		return nil
	})
}

// maxBindings is the most values InsertMany binds in one statement.
// SQLite allows 32,766, and PostgreSQL and MySQL 65,535.
const maxBindings = 30_000

// rowsOf returns the rows that insert the models, with their timestamps
// set unless they're set, and the columns that every row has. The ID and
// the db:",default" fields are left out when they're zero in every model.
func rowsOf[T any](ctx context.Context, s *schema, models []T) ([]field, []db.Values) {
	at := stampTime(ctx)
	stamped := make([]reflect.Value, len(models))
	for i := range models {
		v := reflect.New(reflect.TypeFor[T]()).Elem()
		v.Set(reflect.ValueOf(models[i]))
		if s.key.Value(v).IsZero() {
			if generated, ok := s.generateKey(); ok {
				s.key.Value(v).Set(reflect.ValueOf(generated))
			}
		}
		stamp(v, s.createdAt, at, true)
		stamp(v, s.updatedAt, at, true)
		stamped[i] = v
	}

	var columns []field
	for _, f := range s.fields {
		optional := f.fallback || f.Column == s.key.Column
		if !optional || slices.ContainsFunc(stamped, func(v reflect.Value) bool { return !f.Value(v).IsZero() }) {
			columns = append(columns, f)
		}
	}

	rows := make([]db.Values, len(stamped))
	for i, v := range stamped {
		rows[i] = db.Values{}
		for _, f := range columns {
			rows[i][f.Column] = f.Value(v).Interface()
		}
	}

	return columns, rows
}

// requireID returns an error for a model without an ID, which has no row
// to write yet.
func (s *schema) requireID(v reflect.Value, operation string) error {
	if s.key.Value(v).IsZero() {
		return fmt.Errorf("model: %s writes a %s that exists, but this one's ID is zero: insert it with model.Create", operation, s.name)
	}

	return nil
}

// insert inserts values as a row and scans the stored row into v. PostgreSQL
// and SQLite return it from the insert. MySQL and MariaDB read it back by
// its ID.
func (s *schema) insert(ctx context.Context, v reflect.Value, values db.Values) error {
	if _, set := values[s.key.Column]; !set {
		if generated, ok := s.generateKey(); ok {
			values[s.key.Column] = generated
		}
	}
	conn := db.From(ctx)
	values, err := s.encrypting(values)
	if err != nil {
		return err
	}
	if len(values) == 0 {
		return s.insertDefaults(ctx, conn, v)
	}
	if returns(conn) {
		return s.returningQuery.InsertReturningInto(ctx, v.Addr().Interface(), values)
	}

	key, ok := values[s.key.Column]
	if ok {
		if err := db.Table(s.table).Insert(ctx, values); err != nil {
			return err
		}
	} else if key, err = db.Table(s.table).InsertGetID(ctx, values); err != nil {
		return err
	}

	return s.readBack(ctx, conn, v, key)
}

// insertDefaults inserts a row whose columns all take their database defaults
// and scans it into v.
func (s *schema) insertDefaults(ctx context.Context, conn *db.DB, v reflect.Value) error {
	if returns(conn) {
		if conn.Dialect() == db.SQLServer {
			inserted := make([]string, len(s.columnNames))
			for i, col := range s.columnNames {
				inserted[i] = "inserted." + quote(conn, col)
			}
			return conn.SelectOneInto(ctx, v.Addr().Interface(), "insert into "+quote(conn, s.table)+" output "+strings.Join(inserted, ", ")+" default values")
		}
		return conn.SelectOneInto(ctx, v.Addr().Interface(), "insert into "+quote(conn, s.table)+" default values returning "+s.quotedColumns(conn))
	}
	result, err := conn.Exec(ctx, "insert into "+quote(conn, s.table)+" () values ()")
	if err != nil {
		return err
	}
	key, err := result.LastInsertId()
	if err != nil {
		return err
	}

	return s.readBack(ctx, conn, v, key)
}

// readBack scans the stored row whose ID is key into v, reading from the
// writer so the row is there on a replica-backed connection.
func (s *schema) readBack(ctx context.Context, conn *db.DB, v reflect.Value, key any) error {
	return s.baseQuery.On(conn.Writer()).Where(s.key.Column, "=", key).FirstInto(ctx, v.Addr().Interface())
}

// update sets values on the model's row and scans the returned columns of
// the stored row into v. Nil returned means every column of the model.
func (s *schema) update(ctx context.Context, v reflect.Value, values db.Values, returned []string) error {
	values, err := s.encrypting(values)
	if err != nil {
		return err
	}

	conn := db.From(ctx)
	query := db.Table(s.table).On(conn.Writer()).Where(s.key.Column, "=", s.keyOf(v))
	if returned == nil {
		returned = s.columnNames
	}
	query = query.Select(returned...)
	if returns(conn) {
		return query.UpdateReturningInto(ctx, v.Addr().Interface(), values)
	}
	if _, err := query.Update(ctx, values); err != nil {
		return err
	}

	return query.FirstInto(ctx, v.Addr().Interface())
}

func (s *schema) quotedColumns(conn *db.DB) string {
	quoted := make([]string, len(s.columnNames))
	for i, column := range s.columnNames {
		quoted[i] = quote(conn, column)
	}

	return strings.Join(quoted, ", ")
}

// returns reports whether the database returns the rows a write changes.
// MariaDB returns inserted rows but not updated ones, so it reads them back
// as MySQL does.
func returns(conn *db.DB) bool {
	return conn.Dialect() == db.Postgres || conn.Dialect() == db.SQLite || conn.Dialect() == db.SQLServer
}

func quote(conn *db.DB, identifier string) string {
	return conn.Dialect().Quote(identifier)
}

// dispatcher returns the event dispatcher of the application that ctx
// carries, or nil, which dispatches to no listener, when ctx carries a
// connection but no application.
func dispatcher(ctx context.Context) *event.Dispatcher {
	if app, ok := scope.Find[interface{ Events() *event.Dispatcher }](ctx); ok {
		return app.Events()
	}

	return nil
}
