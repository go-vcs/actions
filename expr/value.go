package expr

import (
	"math"
	"reflect"
	"strconv"
	"strings"
)

// Values are JSON-shaped: nil, bool, float64, string, []any and
// map[string]any. Callers may pass other numeric types, named strings,
// slices and string-keyed maps; they are normalised on access (reflection
// fallback), never mutated.

// norm maps a caller value to its canonical dynamic type.
func norm(v any) any {
	switch x := v.(type) {
	case nil, bool, float64, string, []any, map[string]any:
		return v
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case int32:
		return float64(x)
	case uint:
		return float64(x)
	case uint64:
		return float64(x)
	case uint32:
		return float64(x)
	case float32:
		return float64(x)
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	case map[string]string:
		out := make(map[string]any, len(x))
		for k, s := range x {
			out[k] = s
		}
		return out
	case filtered:
		return []any(x)
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		t, ok := deref(rv)
		if !ok {
			return nil
		}
		return norm(t.Interface())
	case reflect.Bool:
		return rv.Bool()
	case reflect.String:
		return rv.String()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return float64(rv.Uint())
	case reflect.Float32, reflect.Float64:
		return rv.Float()
	case reflect.Slice, reflect.Array:
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = rv.Index(i).Interface()
		}
		return out
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return nil
		}
		out := make(map[string]any, rv.Len())
		it := rv.MapRange()
		for it.Next() {
			out[it.Key().String()] = it.Value().Interface()
		}
		return out
	}
	return nil
}

// deref follows pointers and interfaces to the value they hold, at most
// maxHops in a row: p = &p is a cycle, and null (false) is its answer, as it
// is for a nil pointer.
func deref(rv reflect.Value) (reflect.Value, bool) {
	for hops := 0; rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface; hops++ {
		if hops >= maxHops || rv.IsNil() {
			return rv, false
		}
		rv = rv.Elem()
	}
	return rv, true
}

// maxHops bounds the pointers norm follows in a row.
const maxHops = 32

// filtered is the result of the `.*` object filter; a property access on it
// maps over the elements.
type filtered []any

// Truthy implements the GitHub truthiness rules: false, 0, -0, NaN, "" and
// null are falsy; arrays and objects are truthy.
func Truthy(v any) bool {
	switch x := norm(v).(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	default:
		return true
	}
}

// ToNumber coerces to a number: null 0, true 1, false 0, "" 0, a numeric
// string its value, anything else NaN.
func ToNumber(v any) float64 {
	switch x := norm(v).(type) {
	case nil:
		return 0
	case bool:
		if x {
			return 1
		}
		return 0
	case float64:
		return x
	case string:
		return parseNumberString(x)
	}
	return math.NaN()
}

func parseNumberString(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	switch s {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if len(s) > 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		if n, err := strconv.ParseUint(s[2:], 16, 64); err == nil {
			return float64(n)
		}
		return math.NaN()
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c == '.' || c == '-' || c == '+' || c == 'e' || c == 'E') {
			return math.NaN()
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return math.NaN()
	}
	return f
}

// ToString coerces to a string: null "", numbers in a JavaScript-like form,
// arrays "Array", objects "Object".
func ToString(v any) string {
	switch x := norm(v).(type) {
	case nil:
		return ""
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return formatNumber(x)
	case string:
		return x
	case []any:
		return "Array"
	}
	return "Object"
}

func formatNumber(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0"
	case f == math.Trunc(f) && math.Abs(f) < 1e21:
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return strconv.FormatFloat(f, 'g', 15, 64)
}

// kind ranks for comparison: operands of the same kind compare natively, any
// other pair is coerced to numbers.
func sameKind(a, b any) bool {
	switch a.(type) {
	case nil:
		return b == nil
	case bool:
		_, ok := b.(bool)
		return ok
	case float64:
		_, ok := b.(float64)
		return ok
	case string:
		_, ok := b.(string)
		return ok
	}
	return false
}

// Equal implements ==: same-kind operands compare natively (strings
// case-insensitively), others as numbers; NaN is never equal; arrays and
// objects are never equal (reference equality cannot hold across contexts).
func Equal(a, b any) bool {
	a, b = norm(a), norm(b)
	// Composites fall through to ToNumber, which is NaN for them: never equal.
	if sameKind(a, b) {
		switch x := a.(type) {
		case nil:
			return true
		case bool:
			return x == b.(bool)
		case float64:
			return x == b.(float64)
		case string:
			return asciiEqualFold(x, b.(string))
		}
	}
	return ToNumber(a) == ToNumber(b)
}

// Compare implements < <= > >=; ok is false when either side is NaN or a
// composite (the comparison is then false).
func compareOrdered(a, b any) (c int, ok bool) {
	a, b = norm(a), norm(b)
	// Composites are NaN as numbers, hence unordered below.
	if x, isS := a.(string); isS {
		if y, isS2 := b.(string); isS2 {
			return strings.Compare(asciiLower(x), asciiLower(y)), true
		}
	}
	x, y := ToNumber(a), ToNumber(b)
	if math.IsNaN(x) || math.IsNaN(y) {
		return 0, false
	}
	switch {
	case x < y:
		return -1, true
	case x > y:
		return 1, true
	}
	return 0, true
}
