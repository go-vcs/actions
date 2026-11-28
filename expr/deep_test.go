package expr

import (
	"reflect"
	"strings"
	"testing"
)

func newEv() *evaluator { return &evaluator{env: &Env{}, lim: Limits{}.withDefaults()} }

func TestDeepNormalisesWithoutTouchingTheInput(t *testing.T) {
	ev := newEv()
	in := []any{1, "a", 2}
	out, changed, err := ev.deep(in, 10)
	got, _ := out.([]any)
	if err != nil || !changed || len(got) != 3 || got[0] != 1.0 || got[1] != "a" || got[2] != 2.0 || in[0] != 1 {
		t.Errorf("%#v %v %v (input %#v)", out, changed, err, in)
	}
	m := map[string]any{"a": 1, "b": "x", "c": []string{"y"}}
	out, changed, err = ev.deep(m, 10)
	gm, _ := out.(map[string]any)
	if err != nil || !changed || gm["a"] != 1.0 || gm["b"] != "x" || !reflect.DeepEqual(gm["c"], []any{"y"}) || m["a"] != 1 {
		t.Errorf("%#v %v %v", out, changed, err)
	}
	typed, _, _ := ev.deep(map[string][]string{"k": {"a"}}, 10)
	if !reflect.DeepEqual(typed, map[string]any{"k": []any{"a"}}) {
		t.Errorf("%#v", typed)
	}
	nested, _, _ := ev.deep([][]int{{1}, {2, 3}}, 10)
	if !reflect.DeepEqual(nested, []any{[]any{1.0}, []any{2.0, 3.0}}) {
		t.Errorf("%#v", nested)
	}
	if v, ch, _ := ev.deep(make(chan int), 10); v != nil || !ch {
		t.Errorf("an unsupported type is null: %v %v", v, ch)
	}
}

func TestDeepSharesWhatNeedsNoConversion(t *testing.T) {
	ev := newEv()
	s := []any{"a", 1.0, nil, true}
	out, changed, _ := ev.deep(s, 10)
	if changed || &out.([]any)[0] != &s[0] {
		t.Error("an already-normal slice was copied")
	}
	m := map[string]any{"a": s}
	out, changed, _ = ev.deep(m, 10)
	if changed || reflect.ValueOf(out).Pointer() != reflect.ValueOf(m).Pointer() {
		t.Error("an already-normal map was copied")
	}
}

func TestDeepStopsAtItsDepth(t *testing.T) {
	ev := newEv()
	nest := []any{[]any{[]any{"deep"}}}
	out, _, _ := ev.deep(nest, 1)
	if !reflect.DeepEqual(out, []any{[]any{nil}}) {
		t.Errorf("%#v", out)
	}
	out, _, _ = ev.deep(nest, 3)
	if !reflect.DeepEqual(out, []any{[]any{[]any{"deep"}}}) {
		t.Errorf("%#v", out)
	}
	cyc := map[string]any{}
	cyc["self"] = cyc
	if _, _, err := ev.deep(cyc, 1000); err != nil && err != errBudget {
		t.Error(err)
	}
}

func TestJSONWriterWritesNullBelowItsDepth(t *testing.T) {
	w := &jsonWriter{max: 1 << 10}
	w.value([]any{[]any{[]any{"deep"}}}, 1, 0)
	if w.failed || w.buf.String() != "[\n  [\n    null\n  ]\n]" {
		t.Errorf("%q", w.buf.String())
	}
}

// A value over the bound is refused before it is copied into the result.
func TestRefusalComesBeforeTheCopy(t *testing.T) {
	big := strings.Repeat("x", 8<<20)
	env := &Env{Limits: Limits{MaxResult: 1000}, Contexts: map[string]any{"github": map[string]any{"s": big, "l": []any{"a", "b"}}}}
	tm, err := ParseTemplate("a${{ github.s }}", Limits{})
	if err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func() error{
		"template": func() error { _, err := tm.Eval(env); return err },
		"format":   func() error { _, err := Evaluate("format('{0}', github.s)", env); return err },
		"join":     func() error { _, err := Evaluate("join(github.l, github.s)", env); return err },
	} {
		before := totalAlloc()
		if err := run(); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if used := (totalAlloc() - before) >> 20; used > 1 {
			t.Errorf("%s: %d MiB copied before the refusal", name, used)
		}
	}
	// the literal text of a format counts as well
	if _, err := Evaluate("format('abcdefghij')", &Env{Limits: Limits{MaxResult: 9}}); err == nil {
		t.Error("a 10-byte result accepted with a bound of 9")
	}
	if v, err := Evaluate("format('abcdefghi')", &Env{Limits: Limits{MaxResult: 9}}); err != nil || v != "abcdefghi" {
		t.Errorf("%v %v", v, err)
	}
}

func TestTemplateBoundsAndBudget(t *testing.T) {
	env := func(lim Limits) *Env {
		return &Env{Limits: lim, Contexts: map[string]any{"github": map[string]any{"s": "0123456789"}}}
	}
	parse := func(s string) *Template {
		tm, err := ParseTemplate(s, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	// a result of exactly MaxResult is accepted, one byte more is refused, for
	// a literal and for a value alike
	for _, c := range []struct {
		tmpl string
		max  int
		ok   bool
	}{
		{"${{ github.s }}-x", 12, true}, {"${{ github.s }}-x", 11, false},
		{"x-${{ github.s }}", 12, true}, {"x-${{ github.s }}", 11, false},
		{"0123456789abc${{ 1 }}", 14, true}, {"0123456789abc${{ 1 }}", 13, false},
	} {
		_, err := parse(c.tmpl).Eval(env(Limits{MaxResult: c.max}))
		if (err == nil) != c.ok {
			t.Errorf("%q with %d: %v", c.tmpl, c.max, err)
		}
	}
	// the copy of a value is charged: a budget below its length refuses
	tm := parse("-${{ github.s }}${{ github.s }}")
	var ok int
	for k := 1; k < 200; k++ {
		if _, err := tm.Eval(env(Limits{MaxWork: k})); err == nil {
			ok = k
			break
		}
	}
	if ok < 20 {
		t.Errorf("a template of two 10-byte values was accepted with a budget of %d", ok)
	}
}
