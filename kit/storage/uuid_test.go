package storage

import (
	"regexp"
	"testing"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// FuzzIsCanonicalUUID checks the hand-written validator against the pattern
// it replaced.
func FuzzIsCanonicalUUID(f *testing.F) {
	for _, s := range []string{
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", "A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11",
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a1", "a0eebc99x9c0b-4ef8-bb6d-6bb9bd380a11",
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11\n", "", "g0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if got, want := isCanonicalUUID(s), uuidPattern.MatchString(s); got != want {
			t.Fatalf("isCanonicalUUID(%q) = %v, pattern says %v", s, got, want)
		}
	})
}
