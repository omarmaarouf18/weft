package trial

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// Fixtures is what a seeding step (or a person) writes: where the stack is, who may call it, and the ids the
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

// id identifies the load: two results are comparable only when it is equal.
func (s *Scenario) id() string {
	b, err := json.Marshal(s)
	if err != nil {
		return "" // a struct of strings and numbers always marshals
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}

func loadJSON(path string, v any) error {
	b, err := os.ReadFile(path) // #nosec G304 -- the file the user names
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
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
	return req, nil
}

// share is the request's part of the mix; a weight below 1 counts as 1.
func (r Request) share() uint64 {
	return uint64(max(r.Weight, 1)) // #nosec G115 -- at least 1
}

// pick returns the request for sequence number n, honouring weights.
func pick(reqs []Request, n uint64) Request {
	var total uint64
	for _, r := range reqs {
		total += r.share()
	}
	i := n % total
	for _, r := range reqs {
		w := r.share()
		if i < w {
			return r
		}
		i -= w
	}
	return reqs[0]
}
