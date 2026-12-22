package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// Fixtures is what the seeding step produces: where the stack is, who may call it, and the ids the
// scenarios refer to.
type Fixtures struct {
	BaseURL string              `json:"base_url"`
	Tokens  map[string][]string `json:"tokens"` // role -> bearer tokens, used round-robin
	Vars    map[string]string   `json:"vars"`   // substituted into {name} in paths and bodies
}

// Request is one entry in a scenario's request mix.
type Request struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Role   string `json:"role"` // key into Fixtures.Tokens; empty sends no Authorization header
	Body   string `json:"body,omitempty"`
	Weight int    `json:"weight,omitempty"` // default 1
}

// Scenario describes one measurement.
type Scenario struct {
	Name        string    `json:"name"`
	Kind        string    `json:"kind"`                  // "http" (default) or "sse"
	Rate        float64   `json:"rate,omitempty"`        // requests/second; > 0 selects open loop
	Concurrency int       `json:"concurrency,omitempty"` // workers (closed loop) or max in flight (open loop)
	Duration    string    `json:"duration"`
	Warmup      string    `json:"warmup,omitempty"`
	Requests    []Request `json:"requests"`
	Connections int       `json:"connections,omitempty"` // sse: connections to hold open
}

func (s *Scenario) duration() (d, warm time.Duration, err error) {
	if d, err = time.ParseDuration(s.Duration); err != nil {
		return 0, 0, fmt.Errorf("scenario %s: duration: %w", s.Name, err)
	}
	if s.Warmup != "" {
		if warm, err = time.ParseDuration(s.Warmup); err != nil {
			return 0, 0, fmt.Errorf("scenario %s: warmup: %w", s.Name, err)
		}
	}
	return d, warm, nil
}

func loadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (f *Fixtures) expand(s string) string {
	for k, v := range f.Vars {
		s = strings.ReplaceAll(s, "{"+k+"}", v)
	}
	return s
}

// build makes the nth request of the mix. The token is chosen by n so load spreads over every
// seeded user instead of hammering one cache entry.
func (f *Fixtures) build(r Request, n uint64) (*http.Request, error) {
	var body *strings.Reader
	if r.Body != "" {
		body = strings.NewReader(f.expand(r.Body))
	} else {
		body = strings.NewReader("")
	}
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}
	token := ""
	if r.Role != "" {
		toks := f.Tokens[r.Role]
		if len(toks) == 0 {
			return nil, fmt.Errorf("no tokens for role %q in the fixtures", r.Role)
		}
		token = toks[n%uint64(len(toks))]
	}
	// {token} puts the role's token in the path, for endpoints that read it from the query string
	// (the notification stream: EventSource cannot set an Authorization header).
	path := strings.ReplaceAll(f.expand(r.Path), "{token}", token)
	req, err := http.NewRequest(method, strings.TrimRight(f.BaseURL, "/")+path, body)
	if err != nil {
		return nil, err
	}
	if r.Body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("X-Forwarded-For", clientIP(n))
	return req, nil
}

// requestsPerClient is how many requests one simulated client address sends. The gateway allows 300
// a minute per address, so a single address would measure how fast the stack answers 429.
const requestsPerClient = 20

// clientBase moves the addresses on every process start, so a repeat does not inherit the counters
// the run before it left behind.
var clientBase = uint64(time.Now().UnixNano())

// clientIP is the address the nth request claims to come from, in 198.18.0.0/15 (RFC 2544, reserved
// for benchmarks). Only an edge that trusts the load generator honours it; run.sh sets that up.
func clientIP(n uint64) string {
	h := (clientBase + n/requestsPerClient) % (1 << 17)
	return fmt.Sprintf("198.%d.%d.%d", 18+h>>16, h>>8&0xff, h&0xff)
}

// pick returns the request for sequence number n, honouring weights.
func pick(reqs []Request, n uint64) Request {
	total := 0
	for _, r := range reqs {
		total += max(r.Weight, 1)
	}
	i := int(n % uint64(total))
	for _, r := range reqs {
		w := max(r.Weight, 1)
		if i < w {
			return r
		}
		i -= w
	}
	return reqs[0]
}
