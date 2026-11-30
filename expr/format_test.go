package expr

import (
	"math"
	"strconv"
	"strings"
	"testing"
)

func hclQuote(s string) string { return strconv.Quote(s) }

func TestCanonical(t *testing.T) {
	cases := []struct{ src, want string }{
		{`a==b`, `(a == b)`},
		{`( a == b )`, `(a == b)`},
		{`a && b && c`, `(a && b && c)`},
		{`a && (b && c)`, `(a && b && c)`},
		{`(a && b) && c`, `(a && b && c)`},
		{`a || (b || c)`, `(a || b || c)`},
		{`a && (b || c)`, `(a && (b || c))`},
		{`a || b && c`, `(a || (b && c))`},
		{`!a`, `!(a)`},
		{`!!a`, `!(!(a))`},
		{`'it''s'`, `'it''s'`},
		{`x[ 'k' ].y.*.z`, `x['k'].y.*.z`},
		{`FromJSON(a)[0]`, `fromjson(a)[0]`}, // the parser folds a function name's case
		{`format('{0}', 1.50)`, `format('{0}', 1.5)`},
		{`0x10`, `16`},
		{`-3`, `-3`},
		{`1e21`, `1e+21`},
		{`0.0000001`, `1e-07`},
		{`NaN`, `NaN`},
		{`Infinity`, `Infinity`},
		{`-Infinity`, `-Infinity`},
		{`null`, `null`},
		{`true`, `true`},
	}
	for _, c := range cases {
		t.Run(c.src, func(t *testing.T) {
			n, err := Parse(c.src, Limits{})
			if err != nil {
				t.Fatal(err)
			}
			got := Canonical(n)
			if got != c.want {
				t.Fatalf("Canonical = %q, want %q", got, c.want)
			}
			m, err := Parse(got, Limits{})
			if err != nil {
				t.Fatalf("Parse(%q): %v", got, err)
			}
			if again := Canonical(m); again != got {
				t.Fatalf("not idempotent: %q then %q", got, again)
			}
		})
	}
}

func TestFormatHCL(t *testing.T) {
	cases := []struct{ src, want string }{
		{`a == 'x'`, `(a == "x")`},
		{`contains(github.ref, 'it''s')`, `contains(github.ref, "it's")`},
		{`!cancelled() && a.b[0].*.c`, `(!(cancelled()) && a.b[0].*.c)`},
		{`-2.5`, `-2.5`},
	}
	for _, c := range cases {
		n, err := Parse(c.src, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := FormatHCL(n, hclQuote)
		if err != nil || got != c.want {
			t.Fatalf("%s: %q, %v; want %q", c.src, got, err, c.want)
		}
	}
	// in HCL, NaN and Infinity are variables: they are not written
	for _, src := range []string{"NaN", "Infinity", "-Infinity", "a == NaN", "contains(Infinity, a)"} {
		n, err := Parse(src, Limits{})
		if err != nil {
			t.Fatal(src, err)
		}
		if got, err := FormatHCL(n, hclQuote); err == nil {
			t.Fatalf("%s was written in HCL as %q", src, got)
		}
		if got, err := FormatHCL(n, hclQuote); got != "" || !strings.Contains(err.Error(), "cannot be written in HCL") {
			t.Fatalf("%s: %q, %v", src, got, err)
		}
	}
}

func TestFormatNumbers(t *testing.T) {
	for v, want := range map[float64]string{
		0: "0", 1: "1", -1: "-1", 0.5: "0.5", 123456789: "123456789",
		1e20: "100000000000000000000", 1e21: "1e+21", 1e-6: "0.000001", 1e-7: "1e-07",
		math.Copysign(0, -1): "-0",
	} {
		f := &formatter{quote: quoteExpr}
		f.number(v)
		if got := f.sb.String(); got != want {
			t.Fatalf("%v printed %q, want %q", v, got, want)
		}
	}
}

func TestTemplateCanonicalAndEach(t *testing.T) {
	tpl, err := ParseTemplate("a ${{ x==1 }} b ${{ y }}", Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := tpl.Canonical(), "a ${{ (x == 1) }} b ${{ y }}"; got != want {
		t.Fatalf("Canonical = %q, want %q", got, want)
	}
	var lits, nodes int
	tpl.Each(func(lit string, n Node) {
		if n == nil {
			lits++
		} else {
			nodes++
		}
	})
	if lits != 2 || nodes != 2 {
		t.Fatalf("Each saw %d literals and %d expressions", lits, nodes)
	}
}

func TestIsLiteral(t *testing.T) {
	for src, want := range map[string]bool{`'a'`: true, `1`: true, `null`: true, `true`: true, `a`: false, `a == b`: false, `success()`: false} {
		n, err := Parse(src, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		if IsLiteral(n) != want {
			t.Fatalf("IsLiteral(%s) = %v", src, !want)
		}
	}
}

// FuzzCanonical: whatever parses prints, and the print parses back to the same
// print (the property the converter's round trip leans on).
func FuzzCanonical(f *testing.F) {
	for _, s := range []string{`a && b || c`, `!(a == 'x')`, `f(a)[0].*.b`, `'it''s'`, `-1.5e3`, `a && (b && c)`, `0x1F`, `NaN`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		n, err := Parse(src, Limits{})
		if err != nil {
			return
		}
		c := Canonical(n)
		m, err := Parse(c, Limits{})
		if err != nil {
			t.Fatalf("Canonical(%q) = %q, which does not parse: %v", src, c, err)
		}
		if again := Canonical(m); again != c {
			t.Fatalf("Canonical(%q) = %q, then %q", src, c, again)
		}
		// the HCL form never panics, whatever the tree
		_, _ = FormatHCL(n, hclQuote)
	})
}
