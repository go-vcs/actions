package expr

import (
	"math"
	"strings"
	"testing"
)

// Env.Work makes one budget out of several evaluations.
func TestEnvWorkAccumulatesAcrossEvaluations(t *testing.T) {
	used := 0
	env := &Env{Work: &used}
	for i := 0; i < 3; i++ {
		if _, err := Evaluate("format('{0}', 'a') == 'a'", env); err != nil {
			t.Fatal(err)
		}
	}
	if used < 3 {
		t.Fatalf("work after three evaluations: %d", used)
	}
	one := 0
	if _, err := Evaluate("format('{0}', 'a') == 'a'", &Env{Work: &one}); err != nil {
		t.Fatal(err)
	}
	if used != 3*one {
		t.Errorf("three evaluations spent %d, one spends %d", used, one)
	}
	// a template, and a refused evaluation, are reported too
	tw := 0
	tpl, err := ParseTemplate("a ${{ 1 }} b ${{ 2 }}", Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tpl.Eval(&Env{Work: &tw}); err != nil || tw == 0 {
		t.Errorf("template work %d, %v", tw, err)
	}
	rw := 0
	_, err = Evaluate("format('{0}{0}{0}{0}', format('{0}{0}{0}{0}', 'abcdefgh'))", &Env{Work: &rw, Limits: Limits{MaxWork: 10}})
	if err == nil || !strings.Contains(err.Error(), "work budget") || rw <= 10 {
		t.Errorf("refused evaluation: work %d, %v", rw, err)
	}
	// it saturates
	big := math.MaxInt - 1
	if _, err := Evaluate("format('{0}', 'a')", &Env{Work: &big}); err != nil || big != math.MaxInt {
		t.Errorf("%d %v", big, err)
	}
	var none *Env = &Env{}
	none.spent(5) // no counter: nothing to do
}

// Reads sees a context name used as one, and not inside a string.
func TestTemplateReads(t *testing.T) {
	cases := []struct {
		src  string
		want bool
	}{
		{"${{ needs.a.outputs.x }}", true},
		{"${{ fromJSON(NEEDS.a.outputs.m) }}", true},
		{"${{ !needs.a }}", true},
		{"${{ 1 == needs.a || false }}", true},
		{"${{ matrix.x[needs.a.outputs.i] }}", true},
		{"${{ needs.a.* }}", true},
		{"${{ format('{0}', needs) }}", true},
		{"${{ 'needs' }}", false},
		{"needs ${{ matrix.os }}", false},
		{"${{ github.needs }}", false},
		{"plain", false},
	}
	for _, c := range cases {
		tpl, err := ParseTemplate(c.src, Limits{})
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got := tpl.Reads("needs"); got != c.want {
			t.Errorf("%s: Reads(needs) = %v", c.src, got)
		}
	}
}
