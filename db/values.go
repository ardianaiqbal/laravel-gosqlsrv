package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding"
	"errors"
	"fmt"
	"reflect"
	"time"

	"go.laravel.com/crypt"
	"go.laravel.com/internal/scope"
)

// A clock is a value that a relative date condition, such as
// [Query.WherePast], binds in place of the current time or today's date,
// which the query reads from its context when it runs.
type clock struct {
	today bool
}

// value returns the time the clock stands for with ctx: now, or today's
// date in UTC.
func (c clock) value(ctx context.Context) any {
	if c.today {
		return scope.Now(ctx).UTC().Format(time.DateOnly)
	}

	return scope.Now(ctx).UTC()
}

// bound returns the values a statement binds, each as bind converts it.
func (d *DB) bound(ctx context.Context, args []any) ([]any, error) {
	if len(args) == 0 {
		return nil, nil
	}
	var out []any
	for i, arg := range args {
		v, changed, err := d.bindArg(ctx, arg)
		if err != nil {
			return nil, err
		}
		if changed && out == nil {
			out = make([]any, len(args))
			copy(out[:i], args[:i])
		}
		if out != nil {
			out[i] = v
		}
	}
	if out == nil {
		return args, nil
	}

	return out, nil
}

// bindArg converts arg for database binding and reports whether the value changed.
func (d *DB) bindArg(ctx context.Context, arg any) (any, bool, error) {
	switch v := arg.(type) {
	case nil, string, int64, int, int32, int16, int8,
		uint64, uint, uint32, uint16, uint8,
		bool, float64, float32, []byte:
		return arg, false, nil
	case clock:
		val, _, err := d.bindArg(ctx, v.value(ctx))
		return val, true, err
	case time.Time:
		return d.bindTime(v), true, nil
	case *time.Time:
		if v == nil {
			return nil, true, nil
		}
		return d.bindTime(*v), true, nil
	case sql.NullTime:
		if !v.Valid {
			return nil, true, nil
		}
		return d.bindTime(v.Time), true, nil
	case encryptedValue:
		if rv := reflect.ValueOf(arg); rv.Kind() == reflect.Pointer && rv.IsNil() {
			return nil, true, nil
		}
		if d.encrypter == nil {
			return nil, true, errNoEncrypter
		}
		enc, err := v.Encrypt(d.encrypter)
		return enc, true, err
	}

	v := reflect.ValueOf(arg)
	if v.Kind() == reflect.Pointer && textual(v.Type().Elem()) {
		if v.IsNil() {
			return nil, true, nil
		}
		v = v.Elem()
	} else if !textual(v.Type()) {
		return arg, false, nil
	}
	text, err := v.Interface().(encoding.TextMarshaler).MarshalText()
	if err != nil {
		return nil, true, err
	}

	return string(text), true, nil
}

// bindTime truncates t to the connection's precision, so the database
// stores it as written rather than rounding it, which could move a time
// written now into the future. On SQLite, it writes t in UTC without a
// zone, as SQLite's CURRENT_TIMESTAMP and hand-written SQL write it: SQLite
// compares times as text, so a zone suffix, such as the driver's +00:00,
// made equal times unequal and sorted them apart.
func (d *DB) bindTime(t time.Time) any {
	t = t.Truncate(d.precision)
	switch d.dialect {
	case SQLite:
		return t.UTC().Format("2006-01-02 15:04:05.999999999")
	case SQLServer:
		return t.UTC()
	}

	return t
}

var (
	timeType            = reflect.TypeFor[time.Time]()
	scannerType         = reflect.TypeFor[sql.Scanner]()
	valuerType          = reflect.TypeFor[driver.Valuer]()
	textMarshalerType   = reflect.TypeFor[encoding.TextMarshaler]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
	encryptedColumnType = reflect.TypeFor[encryptedColumn]()
)

// textual reports whether t binds as the text of its MarshalText method and
// scans through its UnmarshalText method, as uuid.UUID and netip.Addr do,
// because it has both.
// database/sql binds and scans strings, numbers, bools, and times itself,
// and a type with a Value or Scan method decides for itself, so those keep
// their own way.
func textual(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Bool, reflect.String, reflect.Float32, reflect.Float64,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return false
	}
	if t == timeType || t.Implements(valuerType) || reflect.PointerTo(t).Implements(scannerType) {
		return false
	}

	return t.Implements(textMarshalerType) && reflect.PointerTo(t).Implements(textUnmarshalerType)
}

var errNoEncrypter = errors.New("db: a crypt.Encrypted column needs an encrypter, but this connection has none; the application's connections have its encrypter when APP_KEY holds a valid key, and a connection you open yourself takes one from WithEncrypter")

// encryptedValue is a [crypt.Encrypted], which a query binds as its
// ciphertext.
type encryptedValue interface {
	Encrypt(*crypt.Encrypter) (string, error)
}

// encryptedColumn is a pointer to a [crypt.Encrypted], which a query scans
// a column into by decrypting it.
type encryptedColumn interface {
	Decrypt(*crypt.Encrypter, string) error
}

// target returns what a query scans a column into for the addressable v:
// a [fieldScanner] for a [textual] type, a [crypt.Encrypted], and on SQLite
// a time, or a pointer to one, and v's address for every other type.
func (d *DB) target(v reflect.Value) any {
	t := v.Type()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == timeType && d.dialect == SQLite:
		return fieldScanner{v, readSQLiteTime}
	case textual(t):
		return fieldScanner{v, readText}
	case reflect.PointerTo(t).Implements(encryptedColumnType):
		return fieldScanner{v, d.readEncrypted}
	}

	return v.Addr().Interface()
}

// A fieldScanner scans a column into a field, or a pointer to one, which
// NULL sets to nil. read sets the field, or the value the pointer will
// point to, from the column's value.
type fieldScanner struct {
	field reflect.Value
	read  func(dst reflect.Value, src any) error
}

func (s fieldScanner) Scan(src any) error {
	if src == nil {
		if s.field.Kind() != reflect.Pointer {
			return fmt.Errorf("db: the column is NULL, which a %s can't hold: declare the field as a *%[1]s", s.field.Type())
		}
		s.field.SetZero()
		return nil
	}
	if s.field.Kind() != reflect.Pointer {
		return s.read(s.field, src)
	}

	dst := reflect.New(s.field.Type().Elem())
	if err := s.read(dst.Elem(), src); err != nil {
		return err
	}
	s.field.Set(dst)

	return nil
}

// readText unmarshals a column's text into a [textual] value.
func readText(dst reflect.Value, src any) error {
	var text []byte
	switch src := src.(type) {
	case string:
		text = []byte(src)
	case []byte:
		text = src
	default:
		return fmt.Errorf("db: a %s reads text, but the column holds a %T", dst.Type(), src)
	}

	return dst.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText(text)
}

// readEncrypted decrypts a column into a [crypt.Encrypted].
func (d *DB) readEncrypted(dst reflect.Value, src any) error {
	var payload string
	switch src := src.(type) {
	case string:
		payload = src
	case []byte:
		payload = string(src)
	default:
		return fmt.Errorf("db: an encrypted column holds text, but this one holds a %T", src)
	}
	if d.encrypter == nil {
		return errNoEncrypter
	}

	return dst.Addr().Interface().(encryptedColumn).Decrypt(d.encrypter, payload)
}

// decodeSQLiteTime reads a time value returned by the SQLite driver.
func decodeSQLiteTime(src any) (time.Time, error) {
	switch src := src.(type) {
	case time.Time:
		return src, nil
	case string:
		return parseSQLiteTime(src)
	case []byte:
		return parseSQLiteTime(string(src))
	default:
		return time.Time{}, fmt.Errorf("db: a time column holds a time or text, but this one holds a %T", src)
	}
}

type sqliteTimeScanner struct {
	dst *time.Time
}

func (s *sqliteTimeScanner) Scan(src any) error {
	if src == nil {
		return errors.New("db: the column is NULL, which a time.Time can't hold: declare the field as a *time.Time")
	}
	t, err := decodeSQLiteTime(src)
	if err != nil {
		return err
	}
	*s.dst = t

	return nil
}

type sqliteTimePtrScanner struct {
	dst **time.Time
}

func (s *sqliteTimePtrScanner) Scan(src any) error {
	if src == nil {
		*s.dst = nil
		return nil
	}
	t, err := decodeSQLiteTime(src)
	if err != nil {
		return err
	}
	*s.dst = &t

	return nil
}

// readSQLiteTime reads a time on SQLite. The driver reads a column declared
// as a date or time as a time, but an expression, such as
// max(published_at), has no declared type, so it reads the text that SQLite
// stores.
func readSQLiteTime(dst reflect.Value, src any) error {
	t, err := decodeSQLiteTime(src)
	if err != nil {
		return err
	}
	dst.Set(reflect.ValueOf(t))

	return nil
}

// sqliteTimeLayouts are the formats SQLite's date and time functions and
// the driver write.
var sqliteTimeLayouts = []string{
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04",
	"2006-01-02T15:04",
	time.DateOnly,
}

func parseSQLiteTime(text string) (time.Time, error) {
	for _, layout := range sqliteTimeLayouts {
		if t, err := time.ParseInLocation(layout, text, time.UTC); err == nil {
			return t, nil
		}
	}

	return time.Time{}, fmt.Errorf("db: %q isn't a time that SQLite writes", text)
}
