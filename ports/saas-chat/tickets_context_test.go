package main

import (
	"strings"
	"testing"
)

// #77: the saas-core app sends a ticket's subject and description as free
// text in context_id. The original identifier-only rule refused all of them.
func TestCleanContext(t *testing.T) {
	cases := []struct {
		name, in, want string
		ok             bool
	}{
		{"empty", "", "", true},
		{"identifier", "job:j1", "job:j1", true},
		{"app format with job", "Job #6a1f2c - Late delivery: the courier did not come", "Job #6a1f2c - Late delivery: the courier did not come", true},
		{"arabic", "تأخير: لم يصل المندوب", "تأخير: لم يصل المندوب", true},
		{"line breaks become spaces", " Payment: charged twice\nsecond line\r\nthird\tend ", "Payment: charged twice second line  third end", true},
		{"unicode line separator", "a b", "a b", true},
		{"exactly the limit", strings.Repeat("ب", maxContextRunes), strings.Repeat("ب", maxContextRunes), true},
		{"over the limit", strings.Repeat("a", maxContextRunes+1), "", false},
		{"nul", "job-123\x00xss", "", false},
		{"escape", "job\x1b[31m", "", false},
		{"invalid utf-8", "job\xff", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := cleanContext(c.in)
			if ok != c.ok || got != c.want {
				t.Fatalf("cleanContext(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
			}
		})
	}
}

// The app's request is accepted end to end and stored on one line.
func TestTicketFromApp(t *testing.T) {
	e := newEnv(t)
	cust := e.token("cust")
	body := map[string]string{"context_id": "Job #6a1f2c - Late delivery:\nthe courier did not come"}
	st, tk, _ := e.do("POST", "/chat/tickets", body, "Authorization", "Bearer "+cust)
	if st != 201 {
		t.Fatalf("create: %d %v", st, tk)
	}
	if got := tk["context_id"]; got != "Job #6a1f2c - Late delivery: the courier did not come" {
		t.Fatalf("context_id = %q", got)
	}
}
