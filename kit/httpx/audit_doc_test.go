package httpx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestAuditLogFieldsMatchDocs pins the JSON log keys written by Auditor.Emit
// against the "Security event log fields" table in docs/OPERATIONS.md.
func TestAuditLogFieldsMatchDocs(t *testing.T) {
	docFields := parseSecurityEventFieldsDoc(t, filepath.Join("..", "..", "docs", "OPERATIONS.md"))

	var out bytes.Buffer
	a := NewAuditor("auth", WithAuditOutput(&out))
	a.Emit(context.Background(), "login_success", "u1", "t1", "email", "203.0.113.7")

	var line map[string]any
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatalf("not one JSON line: %q (%v)", out.String(), err)
	}
	if line["msg"] != "security_event" {
		t.Errorf("security event log field %q = %v, want %q", "msg", line["msg"], "security_event")
	}

	for _, key := range sortedAuditKeys(line) {
		if !docFields[key] {
			t.Errorf("security event log field %q is emitted by code (kit/httpx) but missing from docs/OPERATIONS.md", key)
		}
	}
	for _, field := range sortedAuditKeys(docFields) {
		if _, ok := line[field]; !ok {
			t.Errorf("security event log field %q is documented in docs/OPERATIONS.md but missing from code (kit/httpx) output", field)
		}
	}
}

func parseSecurityEventFieldsDoc(t *testing.T, path string) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- fixed repo doc path
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	inSection := false
	inTable := false
	sawHeader := false
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !inSection {
			if line == "### Security event log fields" {
				inSection = true
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			break
		}
		if !strings.HasPrefix(line, "|") {
			if inTable {
				break
			}
			continue
		}
		inTable = true
		cells := strings.Split(strings.TrimSuffix(strings.TrimPrefix(line, "|"), "|"), "|")
		if len(cells) < 2 {
			t.Fatalf("malformed security event fields row %q in %s", line, path)
		}
		col0 := strings.TrimSpace(cells[0])
		if !sawHeader {
			sawHeader = true
			continue
		}
		if strings.HasPrefix(col0, "---") || strings.HasPrefix(col0, ":-") {
			continue
		}
		if !strings.HasPrefix(col0, "`") {
			t.Fatalf("expected backtick-quoted field name in %q (%s)", col0, path)
		}
		end := strings.Index(col0[1:], "`")
		if end < 0 {
			t.Fatalf("unterminated backtick in %q (%s)", col0, path)
		}
		field := col0[1 : 1+end]
		if out[field] {
			t.Fatalf("duplicate security event field %q in %s", field, path)
		}
		out[field] = true
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatalf("found no security event fields table under \"### Security event log fields\" in %s", path)
	}
	return out
}

func sortedAuditKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
