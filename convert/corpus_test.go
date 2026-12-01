package convert

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestRealWorkflows converts the 400 workflows of the conformance corpus and
// the seeds. Each one converts, or is refused by workflow.Parse (the YAML front
// end does not accept it either) or by the converter with a reason; none is
// converted into a different workflow (Convert itself refuses that), and none
// panics. The tally is logged: a reason that grows is a feature to add.
func TestRealWorkflows(t *testing.T) {
	var files []string
	for _, g := range []string{"../conformance/testdata/workflows/*.yml", "../workflow/testdata/seeds/*.yml"} {
		m, err := filepath.Glob(g)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	if len(files) < 100 {
		t.Fatalf("only %d workflows found", len(files))
	}
	converted, refused := 0, map[string]int{}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Convert(src); err != nil {
			refused[reason(err)]++
			continue
		}
		converted++
	}
	var lines []string
	for r, n := range refused {
		lines = append(lines, r+": "+itoa(n))
	}
	sort.Strings(lines)
	t.Logf("%d of %d converted; refused:\n  %s", converted, len(files), strings.Join(lines, "\n  "))
	// the HCL side refuses nothing the YAML side accepts: every refusal is
	// workflow.Parse's own
	for r := range refused {
		if !strings.HasPrefix(r, "workflow: ") {
			t.Errorf("a real workflow refused by the HCL side: %s", r)
		}
	}
	if converted*100 < len(files)*floorPercent {
		t.Fatalf("only %d of %d converted, below %d%%", converted, len(files), floorPercent)
	}
}

const floorPercent = 99

func itoa(n int) string {
	var b [20]byte
	i := len(b)
	for {
		i--
		b[i] = byte('0' + n%10)
		if n /= 10; n == 0 {
			break
		}
	}
	return string(b[i:])
}

// reason strips the position, so equal refusals count together.
func reason(err error) string {
	s := err.Error()
	if i := strings.Index(s, ": "); i >= 0 && strings.HasPrefix(s, "line ") {
		s = s[i+2:]
	}
	if len(s) > 90 {
		s = s[:90]
	}
	return s
}
