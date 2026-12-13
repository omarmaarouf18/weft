// Package threatmodel holds one test: it keeps docs/THREAT_MODEL.md honest. A row of the model names
// the test that proves its control, so a renamed or deleted test must fail here, not silently leave
// the page claiming a proof that no longer exists.
package threatmodel

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	testName  = regexp.MustCompile("`(Test[A-Za-z0-9_]*\\*?)`")
	declared  = regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]*)\(`)
	issueLink = regexp.MustCompile(`\[#(\d+)\]\(https://github\.com/omarmaarouf18/weft/issues/(\d+)\)`)
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.work")); err == nil {
			return d
		}
		if d == filepath.Dir(d) {
			t.Skip("not inside the weft repository (no go.work): the threat model check needs the whole tree")
		}
	}
}

func TestThreatModelProofsExist(t *testing.T) {
	root := repoRoot(t)
	page, err := os.ReadFile(filepath.Join(root, "docs", "THREAT_MODEL.md")) // #nosec G304 -- fixed path in the repository
	if err != nil {
		t.Fatal(err)
	}

	// Every test function in the repository.
	have := map[string]bool{}
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p) // #nosec G304 -- walking the repository
		if err != nil {
			return err
		}
		for _, m := range declared.FindAllStringSubmatch(string(b), -1) {
			have[m[1]] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	names := testName.FindAllStringSubmatch(string(page), -1)
	if len(names) < 40 {
		t.Fatalf("found %d test names on the page; the page or this pattern is broken", len(names))
	}
	for _, m := range names {
		name := m[1]
		if prefix, ok := strings.CutSuffix(name, "*"); ok { // TestRedactURI_* names a family
			found := false
			for h := range have {
				if strings.HasPrefix(h, prefix) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("docs/THREAT_MODEL.md names the tests %s, but none exists", name)
			}
			continue
		}
		if !have[name] {
			t.Errorf("docs/THREAT_MODEL.md names the test %s, but no such test exists (renamed or removed?)", name)
		}
	}

	// Every gap has an issue, and every issue link says the number it points to.
	for i, line := range strings.Split(string(page), "\n") {
		if strings.HasPrefix(line, "|") && strings.Contains(line, "**gap**") && !strings.Contains(line, "/issues/") {
			t.Errorf("THREAT_MODEL.md line %d is a gap with no issue link", i+1)
		}
	}
	for _, m := range issueLink.FindAllStringSubmatch(string(page), -1) {
		if m[1] != m[2] {
			t.Errorf("issue link %s points at issue %s", m[0], m[2])
		}
	}
}
