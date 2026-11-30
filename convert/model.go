package convert

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/go-vcs/actions/expr"
)

// dump lists a workflow as one "path=value" line per leaf, in a fixed order,
// with the differences that legitimately exist between the two front ends
// removed: Size and Line (positions in the source text), the spelling of every
// expression (it is printed in canonical form), and a bare "if" expression
// (the same as the one written between ${{ }}).
func dump(v any) []string {
	var out []string
	walk(&out, "", "", reflect.ValueOf(v))
	return out
}

func walk(out *[]string, path, field string, v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			*out = append(*out, path+"=nil")
			return
		}
		walk(out, path, field, v.Elem())
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if !f.IsExported() || f.Name == "Size" || f.Name == "Line" {
				continue
			}
			walk(out, path+"."+f.Name, f.Name, v.Field(i))
		}
	case reflect.Slice:
		*out = append(*out, fmt.Sprintf("%s#len=%d", path, v.Len()))
		for i := 0; i < v.Len(); i++ {
			walk(out, fmt.Sprintf("%s[%d]", path, i), field, v.Index(i))
		}
	case reflect.Map:
		keys := make([]string, 0, v.Len())
		byKey := map[string]reflect.Value{}
		for _, k := range v.MapKeys() {
			ks := fmt.Sprint(k.Interface())
			keys = append(keys, ks)
			byKey[ks] = v.MapIndex(k)
		}
		sort.Strings(keys)
		*out = append(*out, fmt.Sprintf("%s#len=%d", path, len(keys)))
		for _, k := range keys {
			walk(out, path+"["+k+"]", field, byKey[k])
		}
	case reflect.String:
		s := v.String()
		if field == "If" {
			s = canonIf(s)
		} else {
			s = canonString(s)
		}
		*out = append(*out, path+"="+s)
	default:
		*out = append(*out, fmt.Sprintf("%s=%T:%v", path, v.Interface(), v.Interface()))
	}
}

// canonString prints every ${{ }} expression of s in canonical form.
func canonString(s string) string {
	if !strings.Contains(s, "${{") {
		return s
	}
	t, err := expr.ParseTemplate(s, expr.Limits{})
	if err != nil {
		return s
	}
	return t.Canonical()
}

// canonIf canonicalises a condition: without ${{ }} the whole text is the
// expression.
func canonIf(s string) string {
	if strings.Contains(s, "${{") {
		return canonString(s)
	}
	n, err := expr.Parse(s, expr.Limits{})
	if err != nil {
		return s
	}
	return "${{ " + expr.Canonical(n) + " }}"
}

// firstDifference returns the path of the first line on which a and b differ.
func firstDifference(a, b []string) (string, bool) {
	for i := 0; i < len(a) || i < len(b); i++ {
		switch {
		case i >= len(a):
			return pathOf(b[i]), true
		case i >= len(b):
			return pathOf(a[i]), true
		case a[i] != b[i]:
			return pathOf(a[i]), true
		}
	}
	return "", false
}

// pathOf cuts a dump line before its value: a path names a place, a value may
// be a secret.
func pathOf(line string) string {
	if i := strings.Index(line, "="); i >= 0 {
		line = line[:i]
	}
	if i := strings.Index(line, "#len"); i >= 0 {
		line = line[:i]
	}
	return line
}
