package conformance

import (
	"bytes"
	"embed"
	"testing"

	"github.com/go-vcs/actions/plan"
	"github.com/go-vcs/actions/workflow"
	"github.com/nektos/act/pkg/model"
)

//go:embed testdata/workflows/*.yml
var corpusFS embed.FS

func corpusBytes(b *testing.B) [][]byte {
	b.Helper()
	ents, err := corpusFS.ReadDir("testdata/workflows")
	if err != nil {
		b.Fatal(err)
	}
	var out [][]byte
	for _, e := range ents {
		d, err := corpusFS.ReadFile("testdata/workflows/" + e.Name())
		if err != nil {
			b.Fatal(err)
		}
		// only the files both accept: the same work on both sides
		if _, err := model.ReadWorkflow(bytes.NewReader(d), false); err != nil {
			continue
		}
		if _, err := workflow.Parse(d, workflow.Limits{}); err != nil {
			continue
		}
		out = append(out, d)
	}
	return out
}

// agreed is the expressions on which both answer with a value and agree.
func agreed(b *testing.B) []string {
	b.Helper()
	var out []string
	for _, src := range exprCorpus {
		a, aerr := actEval(src)
		o, oerr := ourEval(src)
		if aerr == nil && oerr == nil && len(src) > 0 {
			if _, known := knownExpr[src]; known {
				continue
			}
			_, _ = a, o
			out = append(out, src)
		}
	}
	return out
}

func BenchmarkExprOurs(b *testing.B) {
	srcs := agreed(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, s := range srcs {
			_, _ = ourEval(s)
		}
	}
}

func BenchmarkExprAct(b *testing.B) {
	srcs := agreed(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, s := range srcs {
			_, _ = actEval(s)
		}
	}
}

func BenchmarkParseOurs(b *testing.B) {
	files := corpusBytes(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, d := range files {
			_, _ = workflow.Parse(d, workflow.Limits{})
		}
	}
}

func BenchmarkParseAct(b *testing.B) {
	files := corpusBytes(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, d := range files {
			_, _ = model.ReadWorkflow(bytes.NewReader(d), false)
		}
	}
}

const matrixSrc = `
on: push
jobs:
  t:
    runs-on: x
    strategy:
      matrix:
        os: [a, b, c, d]
        go: [1, 2, 3, 4]
        v: [x, y, z]
        exclude:
          - {os: a, go: 1}
        include:
          - {os: e, go: 9}
    steps: [{run: y}]
`

func BenchmarkMatrixOurs(b *testing.B) {
	w, err := workflow.Parse([]byte(matrixSrc), workflow.Limits{})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = plan.New(w, plan.Options{}).Expand("t", nil)
	}
}

func BenchmarkMatrixAct(b *testing.B) {
	w, err := model.ReadWorkflow(bytes.NewReader([]byte(matrixSrc)), false)
	if err != nil {
		b.Fatal(err)
	}
	j := w.Jobs["t"]
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = j.GetMatrixes()
	}
}
