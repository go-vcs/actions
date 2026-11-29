package expr

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// noDeadline raises MaxTime out of reach, so that what refuses an evaluation
// in the tests below is the work budget alone: a charge that went missing must
// not be hidden by the wall-clock deadline behind it.
var noDeadline = Limits{MaxTime: time.Hour}

// refused evaluates src under a memory limit and asserts the work budget
// stops it, quickly and without allocating far past the budget.
func refused(t *testing.T, name string, run func() error) {
	t.Helper()
	withMemLimit(t, func() {
		before := totalAlloc()
		start := time.Now()
		err := run()
		if err == nil || !strings.Contains(err.Error(), "work budget") {
			t.Errorf("%s: not refused: %v", name, err)
		}
		// total allocation (garbage included) is at most a few dozen bytes
		// per unit of the 16M budget; live memory is held by the limit above
		if used := (totalAlloc() - before) >> 20; used > 2000 {
			t.Errorf("%s: refused after %d MiB of allocation", name, used)
		}
		if d := time.Since(start); d > 60*time.Second { // -race makes the decoder ten times slower
			t.Errorf("%s: refused after %v", name, d)
		}
	})
}

func gridCtx(n int) map[string]any {
	rows := make([]any, n)
	for i := range rows {
		row := make([]any, n)
		for j := range row {
			row[j] = 1.0
		}
		rows[i] = row
	}
	return map[string]any{"github": map[string]any{"grid": rows}}
}

func TestBypassFlattenIsCharged(t *testing.T) {
	env := &Env{Limits: noDeadline, Contexts: gridCtx(1000)}
	src := strings.Repeat("!github.grid.*.*||", 300) + "1"
	refused(t, "flatten", func() error { _, err := Evaluate(src, env); return err })
}

func TestBypassTemplateSharesOneBudget(t *testing.T) {
	env := &Env{Limits: noDeadline, Contexts: gridCtx(1000)}
	tm, err := ParseTemplate(strings.Repeat("${{ !github.grid.*.* }}", 200), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	refused(t, "template", func() error { _, err := tm.Eval(env); return err })
}

func TestBypassStarSortIsCharged(t *testing.T) {
	m := make(map[string]any, 200000)
	for i := 0; i < 200000; i++ {
		m["k"+strconv.Itoa(i)] = 1.0
	}
	env := &Env{Limits: noDeadline, Contexts: map[string]any{"github": map[string]any{"m": m}}}
	src := strings.Repeat("!github.m.*||", 400) + "1"
	refused(t, "star sort", func() error { _, err := Evaluate(src, env); return err })
}

func TestBypassStringComparisonsAreCharged(t *testing.T) {
	s := strings.Repeat("É", 4<<20)
	env := &Env{Limits: noDeadline, Contexts: map[string]any{"github": map[string]any{"s": s, "t": s + "x"}}}
	for name, src := range map[string]string{
		"contains":   strings.Repeat("contains(github.s, github.t)||", 200) + "1",
		"startsWith": strings.Repeat("startsWith(github.s, github.t)||", 200) + "1",
		"endsWith":   strings.Repeat("endsWith(github.s, github.t)||", 200) + "1",
		"less":       strings.Repeat("github.s < github.t&&", 200) + "1",
		"equal":      strings.Repeat("github.s != github.t&&", 200) + "1",
	} {
		refused(t, name, func() error { _, err := Evaluate(src, env); return err })
	}
}

func TestBypassTypedContextsAreCopiedOnce(t *testing.T) {
	// 256k strings: typed values are charged by their bytes, 16 each
	big := make([]string, 1<<18)
	env := &Env{Contexts: map[string]any{"github": map[string]any{"a": big}, "env": map[string][]string{"x": big}}}
	src := strings.Repeat("github.a[7]||env.x[3]||", 100) + "1"
	withMemLimit(t, func() {
		before := totalAlloc()
		if _, err := Evaluate(src, env); err != nil {
			t.Fatal(err)
		}
		if used := (totalAlloc() - before) >> 20; used > 100 {
			t.Errorf("200 index reads allocated %d MiB: the slice is copied again", used)
		}
	})
}

func TestBypassFromJSONIsCharged(t *testing.T) {
	j := "[" + strings.Repeat("1,", 9000) + "1]" // under the decoder's 10000 values
	env := &Env{Limits: noDeadline, Contexts: map[string]any{"github": map[string]any{"j": j}}}
	src := strings.Repeat("!fromJSON(github.j)||", 700) + "1"
	refused(t, "fromJSON", func() error { _, err := Evaluate(src, env); return err })
}

func TestBypassContainsIterationIsCharged(t *testing.T) {
	arr := make([]any, 1<<20)
	env := &Env{Limits: noDeadline, Contexts: map[string]any{"github": map[string]any{"a": arr}}}
	src := strings.Repeat("contains(github.a, 'x')||", 100) + "1"
	refused(t, "contains array", func() error { _, err := Evaluate(src, env); return err })
}

// Case folding is ASCII only, in == and in the text functions alike: GitHub
// folds Unicode, this evaluator documents that it does not.
func TestFoldingIsTheSameEverywhere(t *testing.T) {
	for src, want := range map[string]any{
		"'É' == 'é'":                         false,
		"contains('É', 'é')":                 false,
		"startsWith('É', 'é')":               false,
		"endsWith('É', 'é')":                 false,
		"'A' == 'a'":                         true,
		"contains('ABC', 'b')":               true,
		"contains(fromJSON('[\"A\"]'), 'a')": true,
	} {
		if got, err := Evaluate(src, nil); err != nil || got != want {
			t.Errorf("%s: %v %v", src, got, err)
		}
	}
}
