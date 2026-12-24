package config

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// FuzzEnvParsers: a value that does not parse gives the default and exactly
// one error, which names the variable and never repeats the value (it may be
// a secret pasted into the wrong variable).
func FuzzEnvParsers(f *testing.F) {
	for _, s := range []string{
		"", " ", "0", "-1", " 42 ", "9223372036854775808", "0x10", "1_000", "true", "T", "yes",
		"30s", "5m", "-1h", "1h2m3.5s", "30", "9999999h", ".s", "a,b", " a , ,b,", ",", ",,", "a\nb", "a\x00b", "\xff",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, value string) {
		trimmed := strings.TrimSpace(value)
		check := func(kind string, parses bool, isDefault bool, e *Env) {
			t.Helper()
			err := e.Err()
			if parses {
				if err != nil {
					t.Fatalf("%s(%q): %v", kind, value, err)
				}
				return
			}
			if err == nil || !isDefault {
				t.Fatalf("%s(%q): error %v, default returned: %v", kind, value, err, isDefault)
			}
			if want := "config: NAME must be " + kind; err.Error() != want {
				t.Fatalf("%s(%q): error %q, want %q", kind, value, err, want)
			}
		}
		env := func() *Env { return FromMap(map[string]string{"NAME": value}) }

		e := env()
		n := e.Int("NAME", 7)
		wantN, err := strconv.Atoi(trimmed)
		check("an integer", err == nil || trimmed == "", n == 7, e)
		if err == nil && n != wantN {
			t.Fatalf("Int(%q) = %d, want %d", value, n, wantN)
		}

		e = env()
		b := e.Bool("NAME", true)
		wantB, err := strconv.ParseBool(trimmed)
		check("a boolean", err == nil || trimmed == "", b, e)
		if err == nil && b != wantB {
			t.Fatalf("Bool(%q) = %v, want %v", value, b, wantB)
		}

		e = env()
		d := e.Duration("NAME", 7*time.Second)
		wantD, err := time.ParseDuration(trimmed)
		check("a duration such as 30s or 5m", err == nil || trimmed == "", d == 7*time.Second, e)
		if err == nil && d != wantD {
			t.Fatalf("Duration(%q) = %v, want %v", value, d, wantD)
		}
	})
}

// FuzzEnvList: items are never empty, never padded and never hold the
// separator, so a list written back and read again is the same list.
func FuzzEnvList(f *testing.F) {
	for _, s := range []string{"", " ", ",", "a", "a,b", " a , ,b,", "a b,c", "\u00a0a\u00a0,b", "a\n,b", "\xff,\xfe"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, value string) {
		list := func(v string) []string {
			e := FromMap(map[string]string{"NAME": v})
			l := e.List("NAME", "default")
			if err := e.Err(); err != nil {
				t.Fatalf("List(%q): %v", v, err)
			}
			return l
		}
		got := list(value)
		if strings.TrimSpace(value) == "" {
			if !slices.Equal(got, []string{"default"}) {
				t.Fatalf("List(%q) = %q, want the default", value, got)
			}
			return
		}
		for _, item := range got {
			if item == "" || item != strings.TrimSpace(item) || strings.Contains(item, ",") {
				t.Fatalf("List(%q) has the item %q", value, item)
			}
		}
		if len(got) == 0 {
			return // separators only: an explicitly empty list
		}
		if again := list(strings.Join(got, ",")); !slices.Equal(again, got) {
			t.Fatalf("List(%q) = %q, read back as %q", value, got, again)
		}
	})
}
