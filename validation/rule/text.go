package rule

import (
	"encoding"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.laravel.com/date"
	"go.laravel.com/internal/datetime"
	"go.laravel.com/internal/dot"
	"go.laravel.com/internal/scalar"
	"go.laravel.com/numeric"
	"go.laravel.com/validation"
)

// Scalar constrains values compared by rules such as [In], [NotIn], and
// [Contains]: strings, booleans, numbers, or defined types with one of those
// underlying types (such as enum types). Every argument in a single call must
// share one type, so pass a typed slice such as []string rather than []any:
//
//	colors := []string{"gray", "red"}
//	rule.Field(&f.Color, rule.Required, rule.In(colors...))
type Scalar interface {
	~string | ~bool | Number
}

var (
	// String requires the field's value to be a string, useful for fields typed
	// as any.
	String = Check{name: "string", passes: func(f validation.Field) bool {
		_, ok := stringValue(f.Value)
		return ok
	}}
	// Alpha requires text containing only Unicode letters and marks.
	Alpha = Check{name: "alpha", passes: func(f validation.Field) bool {
		text, ok := textOf(f)
		return ok && isAlpha(text)
	}}
	// AlphaNum requires text containing only Unicode letters, marks, and digits.
	AlphaNum = Check{name: "alpha_num", passes: func(f validation.Field) bool {
		text, ok := textOf(f)
		return ok && isAlphaNum(text)
	}}
	// AlphaDash requires text containing only Unicode letters, marks, digits,
	// hyphens, and underscores.
	AlphaDash = Check{name: "alpha_dash", passes: func(f validation.Field) bool {
		text, ok := textOf(f)
		return ok && isAlphaDash(text)
	}}
	// ASCII requires text containing only 7-bit ASCII characters.
	ASCII = Check{name: "ascii", passes: func(f validation.Field) bool {
		text, ok := stringValue(f.Value)
		return ok && !strings.ContainsFunc(text, func(r rune) bool { return r >= utf8.RuneSelf })
	}}
	// Lowercase requires text that equals its lowercase form.
	Lowercase = Check{name: "lowercase", passes: func(f validation.Field) bool {
		text, ok := stringValue(f.Value)
		return ok && strings.ToLower(text) == text
	}}
	// Uppercase requires text that equals its uppercase form.
	Uppercase = Check{name: "uppercase", passes: func(f validation.Field) bool {
		text, ok := stringValue(f.Value)
		return ok && strings.ToUpper(text) == text
	}}
	// Confirmed requires the field to match a sibling field named with a
	// "_confirmation" suffix, such as "password_confirmation" for "password".
	Confirmed = Check{name: "confirmed", passes: func(f validation.Field) bool {
		return equalFields(f, f.Confirmation())
	}}
)

// In requires the field to equal one of values. For a list or map field, every
// element must equal one of values.
//
// Enum constants work directly: In compares each value using its MarshalText
// output if it implements [encoding.TextMarshaler], or its underlying number,
// boolean, or string otherwise. For example, In(StatusDraft, StatusPublished)
// on an int enum accepts 0 and 1 regardless of any String method. All arguments
// must share one type, so pass a typed slice such as []string rather than
// []any.
func In[T Scalar](values ...T) Check {
	if ss, ok := any(values).([]string); ok {
		return Check{name: "in", stringListOp: stringListIn, stringList: ss}
	}
	allowed := scalarTargets(values)

	return Check{name: "in", passes: func(f validation.Field) bool {
		return !f.Empty() && everyItem(f, func(item validation.Field) bool { return chosen(allowed, item) })
	}}
}

// NotIn requires the field not to equal any of values. For a list or map
// field, none of its elements may equal any of values.
func NotIn[T Scalar](values ...T) Check {
	if ss, ok := any(values).([]string); ok {
		return Check{name: "not_in", stringListOp: stringListNotIn, stringList: ss}
	}
	forbidden := scalarTargets(values)

	return Check{name: "not_in", passes: func(f validation.Field) bool {
		return everyItem(f, func(item validation.Field) bool { return !chosen(forbidden, item) })
	}}
}

func (c Check) checkStringList(f validation.Field) bool {
	if c.stringListOp == stringListIn {
		if f.Empty() {
			return false
		}
		if s, ok := f.Value.(string); ok {
			return slices.Contains(c.stringList, s)
		}
		return everyItem(f, func(item validation.Field) bool {
			return chosenString(c.stringList, item)
		})
	}
	if s, ok := f.Value.(string); ok {
		return !slices.Contains(c.stringList, s)
	}

	return everyItem(f, func(item validation.Field) bool {
		return !chosenString(c.stringList, item)
	})
}

func chosenString(values []string, f validation.Field) bool {
	if s, ok := f.Value.(string); ok {
		return slices.Contains(values, s)
	}
	targets := make([]scalarTarget, len(values))
	for i, v := range values {
		targets[i] = scalarTarget{text: v, isString: true}
	}

	return chosen(targets, f)
}

func isAlpha(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			for _, r := range s[i:] {
				if !unicode.IsLetter(r) && !unicode.IsMark(r) {
					return false
				}
			}
			return true
		}
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}

	return true
}

func isAlphaNum(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			for _, r := range s[i:] {
				if !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsNumber(r) {
					return false
				}
			}
			return true
		}
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}

	return true
}

func isAlphaDash(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			for _, r := range s[i:] {
				if !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsNumber(r) && r != '-' && r != '_' {
					return false
				}
			}
			return true
		}
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}

	return true
}

// Same requires the field to equal the field pointed to by other.
func Same[F any](other *F) Check {
	return Check{
		name:     "same",
		otherPtr: other,
		passesRef: func(f validation.Field, otherPath string) bool {
			return equalFields(f, f.Other(otherPath))
		},
		replaceRef: otherLabelRef,
	}
}

// Different requires the field to differ from the field pointed to by other, or
// passes if other is absent.
func Different[F any](other *F) Check {
	return Check{
		name:     "different",
		otherPtr: other,
		passesRef: func(f validation.Field, otherPath string) bool {
			o := f.Other(otherPath)
			return !o.Present || !equalFields(f, o)
		},
		replaceRef: otherLabelRef,
	}
}

// StartsWith requires text that begins with at least one of prefixes.
func StartsWith(prefixes ...string) Check {
	return affix("starts_with", prefixes, strings.HasPrefix, true)
}

// EndsWith requires text that ends with at least one of suffixes.
func EndsWith(suffixes ...string) Check {
	return affix("ends_with", suffixes, strings.HasSuffix, true)
}

// DoesntStartWith requires text that begins with none of prefixes.
func DoesntStartWith(prefixes ...string) Check {
	return affix("doesnt_start_with", prefixes, strings.HasPrefix, false)
}

// DoesntEndWith requires text that ends with none of suffixes.
func DoesntEndWith(suffixes ...string) Check {
	return affix("doesnt_end_with", suffixes, strings.HasSuffix, false)
}

// Digits requires a value consisting of exactly n ASCII digits, such as a PIN.
func Digits(n int) Check {
	return digits("digits", map[string]string{"digits": strconv.Itoa(n)}, func(count int) bool { return count == n })
}

// DigitsBetween requires a value consisting of between min and max ASCII
// digits, inclusive.
func DigitsBetween(min, max int) Check {
	return digits("digits_between", map[string]string{"min": strconv.Itoa(min), "max": strconv.Itoa(max)}, func(count int) bool {
		return count >= min && count <= max
	})
}

// MinDigits requires a value consisting of at least n ASCII digits.
func MinDigits(n int) Check {
	return digits("min_digits", map[string]string{"min": strconv.Itoa(n)}, func(count int) bool { return count >= n })
}

// MaxDigits requires a value consisting of at most n ASCII digits.
func MaxDigits(n int) Check {
	return digits("max_digits", map[string]string{"max": strconv.Itoa(n)}, func(count int) bool { return count <= n })
}

func matching(name string, pattern *regexp.Regexp) Check {
	return Check{name: name, passes: func(f validation.Field) bool {
		text, ok := textOf(f)
		return ok && pattern.MatchString(text)
	}}
}

func affix(name string, affixes []string, has func(s, affix string) bool, want bool) Check {
	return Check{
		name: name,
		passes: func(f validation.Field) bool {
			text, ok := textOf(f)
			return ok && slices.ContainsFunc(affixes, func(affix string) bool { return affix != "" && has(text, affix) }) == want
		},
		replace: fixed(map[string]string{"values": strings.Join(affixes, ", ")}),
	}
}

var allDigits = regexp.MustCompile(`^[0-9]+$`)

func digits(name string, replace map[string]string, count func(int) bool) Check {
	return Check{
		name: name,
		passes: func(f validation.Field) bool {
			text, ok := textOf(f)
			return ok && allDigits.MatchString(text) && count(len(text))
		},
		replace: fixed(replace),
	}
}

func stringValue(value any) (string, bool) {
	if value == nil {
		return "", false
	}
	if text, ok := value.(string); ok {
		return text, true
	}
	if rv := reflect.ValueOf(value); rv.Kind() == reflect.String {
		return rv.String(), true
	}

	return "", false
}

// textOf returns a field's text: a string, or a number as submitted.
func textOf(f validation.Field) (string, bool) {
	if f.Value == nil {
		return "", false
	}
	switch v := f.Value.(type) {
	case string, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, numeric.Decimal, big.Int:
		return f.NumberText(), true
	case *big.Int:
		if v != nil {
			return f.NumberText(), true
		}
		return "", false
	}
	rv := reflect.ValueOf(f.Value)
	if rv.Kind() == reflect.String || rv.CanInt() || rv.CanUint() || rv.CanFloat() {
		return f.NumberText(), true
	}

	return "", false
}

var (
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
	plainStringType   = reflect.TypeFor[string]()
)

type scalarTarget struct {
	text     string
	rat      *big.Rat
	isString bool
	isBool   bool
	boolVal  bool
	invalid  bool
}

func scalarTargets[T Scalar](values []T) []scalarTarget {
	out := make([]scalarTarget, len(values))
	for i, value := range values {
		v := reflect.ValueOf(value)
		if marshaler, ok := textMarshalerOf(v); ok {
			if text, err := marshaler.MarshalText(); err == nil {
				out[i] = scalarTarget{text: string(text)}
			} else {
				out[i] = scalarTarget{invalid: true}
			}
			continue
		}

		switch {
		case v.Kind() == reflect.String:
			out[i] = scalarTarget{text: v.String(), isString: true}
		case v.Kind() == reflect.Bool:
			b := v.Bool()
			out[i] = scalarTarget{text: strconv.FormatBool(b), isBool: true, boolVal: b}
		case v.CanInt():
			n := v.Int()
			out[i] = scalarTarget{text: strconv.FormatInt(n, 10), rat: new(big.Rat).SetInt64(n)}
		case v.CanUint():
			n := v.Uint()
			out[i] = scalarTarget{text: strconv.FormatUint(n, 10), rat: new(big.Rat).SetInt(new(big.Int).SetUint64(n))}
		default:
			text := strconv.FormatFloat(v.Float(), 'f', -1, v.Type().Bits())
			rat, _ := scalar.ParseRat(strconv.FormatFloat(v.Float(), 'g', -1, v.Type().Bits()))
			out[i] = scalarTarget{text: text, rat: rat}
		}
	}

	return out
}

// matchesNumber reports whether the number n, spelled text, equals target,
// comparing exactly when both parse as numbers and by text otherwise.
func (target scalarTarget) matchesNumber(n *big.Rat, text string) bool {
	if n != nil {
		if target.rat != nil {
			return n.Cmp(target.rat) == 0
		}
		if tr, ok := scalar.ParseRat(target.text); ok {
			return n.Cmp(tr) == 0
		}
	}

	return text == target.text
}

// checkboxText returns how an HTML checkbox submits b.
func checkboxText(b bool) string {
	if b {
		return "1"
	}

	return ""
}

func matchesBoundScalar(bound any, f validation.Field, target scalarTarget, allowCheckbox bool) (matched, handled bool) {
	switch v := bound.(type) {
	case numeric.Decimal:
		fr, _ := scalar.ParseRat(v.String())
		return target.matchesNumber(fr, v.String()), true
	case big.Int:
		return target.matchesNumber(new(big.Rat).SetInt(&v), v.String()), true
	case *big.Int:
		return v != nil && target.matchesNumber(new(big.Rat).SetInt(v), v.String()), true
	case time.Time:
		if parsed, ok := datetime.Time(target.text); ok {
			return v.Equal(parsed), true
		}
		return f.String() == target.text, true
	}

	rv := reflect.ValueOf(bound)
	if tm, ok := textMarshalerOf(rv); ok {
		text, err := tm.MarshalText()
		return err == nil && string(text) == target.text, true
	}

	switch {
	case rv.Kind() == reflect.Bool:
		b := rv.Bool()
		if target.isBool {
			return b == target.boolVal, true
		}
		if target.text == strconv.FormatBool(b) {
			return true, true
		}
		return allowCheckbox && target.text == checkboxText(b), true
	case rv.Kind() == reflect.String:
		return rv.String() == target.text, true
	case rv.CanInt(), rv.CanUint(), rv.CanFloat():
		return target.matchesNumber(boundRat(rv), canonicalNumberString(rv)), true
	}

	return false, false
}

// matchesScalar reports whether f's value matches target. For concrete Go field
// types, comparisons use the bound value on Input.Target; untyped any fields
// compare as sent.
func matchesScalar(f validation.Field, target scalarTarget, allowCheckbox bool) bool {
	if target.invalid || f.Value == nil || isList(f) {
		return false
	}

	if bound, ok := f.Bound(); ok {
		if matched, handled := matchesBoundScalar(bound, f, target, allowCheckbox); handled {
			return matched
		}
	} else {
		switch f.Value.(type) {
		case time.Time, date.Date, numeric.Decimal, big.Int, *big.Int:
			if matched, handled := matchesBoundScalar(f.Value, f, target, allowCheckbox); handled {
				return matched
			}
		}
	}

	if !allowCheckbox {
		if target.isString {
			switch f.Value.(type) {
			case float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, numeric.Decimal, big.Int, *big.Int:
				return false
			default:
				if rv := reflect.ValueOf(f.Value); rv.CanInt() || rv.CanUint() || rv.CanFloat() {
					return false
				}
			}
		}
		return f.String() == target.text
	}

	if rv := reflect.ValueOf(f.Value); rv.Kind() == reflect.Bool && target.text == checkboxText(rv.Bool()) {
		return true
	}

	return f.String() == target.text
}

// equalFields compares two fields for Same, Different, and Confirmed using
// canonical bound/value equality (including exact rational comparison for
// numbers and MarshalText comparison for TextMarshaler types).
func equalFields(a, b validation.Field) bool {
	if !a.Present || !b.Present {
		return !a.Present && !b.Present
	}
	if a.Value == nil || b.Value == nil {
		return a.Value == nil && b.Value == nil
	}

	if ra, okA := fieldNumericRat(a); okA {
		if rb, okB := fieldNumericRat(b); okB {
			return ra.Cmp(rb) == 0
		}
	}

	av := a.Value
	if ab, ok := a.Bound(); ok {
		av = ab
	}
	bv := b.Value
	if bb, ok := b.Bound(); ok {
		bv = bb
	}

	return equalBoundValues(av, bv)
}

func fieldNumericRat(f validation.Field) (*big.Rat, bool) {
	if bound, ok := f.Bound(); ok {
		return numericRat(bound)
	}
	if v, ok := f.Value.(float64); ok {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, false
		}
		if text := f.NumberText(); text != "" {
			if rat, ok := scalar.ParseRat(text); ok {
				return rat, true
			}
		}
		return scalar.ParseRat(strconv.FormatFloat(v, 'g', -1, 64))
	}

	return numericRat(f.Value)
}

type seenPair struct {
	a, b uintptr
	typ  reflect.Type
}

func equalBoundValues(a, b any) bool {
	return equalBoundReflect(reflect.ValueOf(a), reflect.ValueOf(b), map[seenPair]bool{})
}

func equalBoundReflect(av, bv reflect.Value, seen map[seenPair]bool) bool {
	for av.IsValid() && av.Kind() == reflect.Interface {
		if av.IsNil() {
			av = reflect.Value{}
			break
		}
		av = av.Elem()
	}
	for bv.IsValid() && bv.Kind() == reflect.Interface {
		if bv.IsNil() {
			bv = reflect.Value{}
			break
		}
		bv = bv.Elem()
	}
	if !av.IsValid() || !bv.IsValid() {
		return av.IsValid() == bv.IsValid()
	}

	if av.Kind() == reflect.Pointer || bv.Kind() == reflect.Pointer {
		if av.Kind() == reflect.Pointer && bv.Kind() == reflect.Pointer {
			if av.IsNil() || bv.IsNil() {
				return av.IsNil() && bv.IsNil()
			}
			if av.Type() == bv.Type() {
				key := seenPair{a: av.Pointer(), b: bv.Pointer(), typ: av.Type()}
				if seen[key] {
					return true
				}
				seen[key] = true
			}
			return equalBoundReflect(av.Elem(), bv.Elem(), seen)
		}
		if av.Kind() == reflect.Pointer {
			if av.IsNil() {
				return false
			}
			return equalBoundReflect(av.Elem(), bv, seen)
		}
		if bv.IsNil() {
			return false
		}
		return equalBoundReflect(av, bv.Elem(), seen)
	}

	if dot.Sometimes(av.Type()) && dot.Sometimes(bv.Type()) {
		ap, bp := av.Field(1).Bool(), bv.Field(1).Bool()
		if ap != bp {
			return false
		}
		if !ap {
			return true
		}
		return equalBoundReflect(av.Field(0), bv.Field(0), seen)
	}

	if av.CanInterface() && bv.CanInterface() {
		if av.Type() == plainStringType && bv.Type() != plainStringType {
			av, bv = bv, av
		}
		ai, bi := av.Interface(), bv.Interface()
		isString := bv.Type() == plainStringType
		if ta, ok := ai.(time.Time); ok {
			if tb, ok := bi.(time.Time); ok {
				return ta.Equal(tb)
			}
			if isString {
				if parsed, ok := datetime.Time(bv.String()); ok {
					return ta.Equal(parsed)
				}
			}
		}
		if da, ok := ai.(numeric.Decimal); ok {
			if db, ok := bi.(numeric.Decimal); ok {
				return da.Equal(db)
			}
			if isString {
				parsed, err := numeric.Parse(bv.String())
				return err == nil && da.Equal(parsed)
			}
		}
		if ba, ok := ai.(big.Int); ok && isString {
			var parsed big.Int
			return parsed.UnmarshalText([]byte(bv.String())) == nil && ba.Cmp(&parsed) == 0
		}
		if ra, okA := numericRat(ai); okA {
			if rb, okB := numericRat(bi); okB {
				return ra.Cmp(rb) == 0
			}
			return false
		}
		if _, okB := numericRat(bi); okB {
			return false
		}
		switch {
		case av.Type() == bv.Type():
			if aText, okA := marshalText(av); okA {
				if bText, okB := marshalText(bv); okB {
					return aText == bText
				}
			}
		case isString:
			if aText, okA := marshalText(av); okA {
				return aText == bv.String()
			}
		}
	}

	switch av.Kind() {
	case reflect.Bool:
		return bv.Kind() == reflect.Bool && av.Bool() == bv.Bool()
	case reflect.String:
		if bv.Kind() != reflect.String {
			return false
		}
		_, aMarshaler := textMarshalerOf(av)
		_, bMarshaler := textMarshalerOf(bv)
		if !aMarshaler && !bMarshaler {
			return av.String() == bv.String()
		}
	case reflect.Slice:
		if bv.Kind() != reflect.Slice || av.IsNil() != bv.IsNil() || av.Len() != bv.Len() {
			return false
		}
		for i := range av.Len() {
			if !equalBoundReflect(av.Index(i), bv.Index(i), seen) {
				return false
			}
		}
		return true
	case reflect.Array:
		if bv.Kind() != reflect.Array || av.Len() != bv.Len() {
			return false
		}
		for i := range av.Len() {
			if !equalBoundReflect(av.Index(i), bv.Index(i), seen) {
				return false
			}
		}
		return true
	case reflect.Map:
		if bv.Kind() != reflect.Map || av.Type().Key() != bv.Type().Key() || av.IsNil() != bv.IsNil() || av.Len() != bv.Len() {
			return false
		}
		iter := av.MapRange()
		for iter.Next() {
			mv := bv.MapIndex(iter.Key())
			if !mv.IsValid() || !equalBoundReflect(iter.Value(), mv, seen) {
				return false
			}
		}
		return true
	case reflect.Struct:
		if bv.Kind() != reflect.Struct || av.Type() != bv.Type() {
			return false
		}
		t := av.Type()
		unexported := false
		for i := range t.NumField() {
			if !t.Field(i).IsExported() {
				unexported = true
				continue
			}
			if !equalBoundReflect(av.Field(i), bv.Field(i), seen) {
				return false
			}
		}
		if !unexported {
			return true
		}
		if !av.CanInterface() || !bv.CanInterface() {
			return false
		}
		return reflect.DeepEqual(unexportedOnly(av), unexportedOnly(bv))
	}

	if av.CanInterface() && bv.CanInterface() {
		return reflect.DeepEqual(av.Interface(), bv.Interface())
	}

	return false
}

func unexportedOnly(v reflect.Value) any {
	cp := reflect.New(v.Type()).Elem()
	cp.Set(v)
	t := v.Type()
	for i := range t.NumField() {
		if t.Field(i).IsExported() {
			cp.Field(i).SetZero()
		}
	}

	return cp.Interface()
}

func marshalText(rv reflect.Value) (string, bool) {
	tm, ok := textMarshalerOf(rv)
	if !ok {
		return "", false
	}
	text, err := tm.MarshalText()
	if err != nil {
		return "", false
	}

	return string(text), true
}

func textMarshalerOf(rv reflect.Value) (encoding.TextMarshaler, bool) {
	if !rv.IsValid() || !rv.CanInterface() || (rv.Kind() == reflect.Pointer && rv.IsNil()) {
		return nil, false
	}
	if tm, ok := rv.Interface().(encoding.TextMarshaler); ok {
		return tm, true
	}
	if rv.CanAddr() && rv.Addr().CanInterface() {
		if tm, ok := rv.Addr().Interface().(encoding.TextMarshaler); ok {
			return tm, true
		}
	}
	if reflect.PointerTo(rv.Type()).Implements(textMarshalerType) {
		cp := reflect.New(rv.Type())
		cp.Elem().Set(rv)
		return cp.Interface().(encoding.TextMarshaler), true
	}

	return nil, false
}

func numericRat(v any) (*big.Rat, bool) {
	switch n := v.(type) {
	case numeric.Decimal:
		return scalar.ParseRat(n.String())
	case big.Int:
		return new(big.Rat).SetInt(&n), true
	case *big.Int:
		if n == nil {
			return nil, false
		}
		return new(big.Rat).SetInt(n), true
	}
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return nil, false
	}
	if _, ok := textMarshalerOf(rv); ok {
		return nil, false
	}
	rat := boundRat(rv)

	return rat, rat != nil
}

func boundRat(rv reflect.Value) *big.Rat {
	switch {
	case rv.CanInt():
		return new(big.Rat).SetInt64(rv.Int())
	case rv.CanUint():
		return new(big.Rat).SetInt(new(big.Int).SetUint64(rv.Uint()))
	case rv.CanFloat():
		text := strconv.FormatFloat(rv.Float(), 'g', -1, rv.Type().Bits())
		rat, _ := scalar.ParseRat(text)
		return rat
	}

	return nil
}

func canonicalNumberString(rv reflect.Value) string {
	switch {
	case rv.CanInt():
		return strconv.FormatInt(rv.Int(), 10)
	case rv.CanUint():
		return strconv.FormatUint(rv.Uint(), 10)
	case rv.CanFloat():
		return strconv.FormatFloat(rv.Float(), 'f', -1, rv.Type().Bits())
	}

	return ""
}

func chosen(values []scalarTarget, f validation.Field) bool {
	return slices.ContainsFunc(values, func(target scalarTarget) bool {
		return matchesScalar(f, target, true)
	})
}

func everyItem(f validation.Field, passes func(validation.Field) bool) bool {
	if isList(f) {
		return !slices.ContainsFunc(f.Items(), func(item validation.Field) bool { return !passes(item) })
	}

	return passes(f)
}

func targetTexts(targets []scalarTarget) []string {
	out := make([]string, len(targets))
	for i, target := range targets {
		out[i] = target.text
	}

	return out
}
