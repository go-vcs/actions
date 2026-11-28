package conformance

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCollectCorpus refreshes testdata/workflows from the clones under
// COLLECT_ROOT (a directory of <org>-<repo> clones). It is skipped without it:
// the corpus is committed, this only renews it. One file per distinct content,
// at most 64 KiB each, at most 400 in all.
func TestCollectCorpus(t *testing.T) {
	root := os.Getenv("COLLECT_ROOT")
	if root == "" {
		t.Skip("COLLECT_ROOT not set: the committed corpus is used as it is")
	}
	files, err := filepath.Glob(filepath.Join(root, "go-*", ".github", "workflows", "*.y*ml")) // our orgs only
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	n := 0
	for _, f := range files {
		if n >= 400 {
			break
		}
		b, err := os.ReadFile(f)
		if err != nil || len(b) > 64<<10 {
			continue
		}
		sum := sha256.Sum256(b)
		key := hex.EncodeToString(sum[:])
		if seen[key] {
			continue
		}
		seen[key] = true
		repo := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(f))))
		name := strings.TrimSuffix(repo+"__"+filepath.Base(f), filepath.Ext(f)) + ".yml"
		if err := os.WriteFile(filepath.Join("testdata", "workflows", name), b, 0o644); err != nil {
			t.Fatal(err)
		}
		n++
	}
	t.Logf("collected %d workflows", n)
}
