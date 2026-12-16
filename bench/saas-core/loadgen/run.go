package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Result is the JSON file written for one scenario.
type Result struct {
	Scenario   string         `json:"scenario"`
	Label      string         `json:"label"`
	StartedAt  time.Time      `json:"started_at"`
	DurationS  float64        `json:"duration_s"`
	Mode       string         `json:"mode"`
	Rate       float64        `json:"target_rate,omitempty"`
	Requests   int            `json:"requests"`
	OK         int            `json:"ok"`
	Statuses   map[string]int `json:"statuses"` // "200", "429", "transport_error", ...
	Throughput float64        `json:"ok_per_second"`
	LatencyMS  Latency        `json:"latency_ms"`
	Connected  int            `json:"connected,omitempty"` // sse
	GoVersion  string         `json:"loadgen_go"`
	CPUs       int            `json:"loadgen_cpus"`
}

// Latency holds exact percentiles over successful and failed requests alike.
type Latency struct {
	Mean, P50, P90, P95, P99, P999, Max float64
}

func percentiles(us []int64) Latency {
	if len(us) == 0 {
		return Latency{}
	}
	sort.Slice(us, func(i, j int) bool { return us[i] < us[j] })
	at := func(p float64) float64 {
		i := int(p*float64(len(us))+0.5) - 1
		i = min(max(i, 0), len(us)-1)
		return float64(us[i]) / 1000
	}
	var sum int64
	for _, v := range us {
		sum += v
	}
	return Latency{
		Mean: float64(sum) / float64(len(us)) / 1000,
		P50:  at(.50), P90: at(.90), P95: at(.95), P99: at(.99), P999: at(.999),
		Max: float64(us[len(us)-1]) / 1000,
	}
}

func newClient(insecure bool) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns, tr.MaxIdleConnsPerHost, tr.MaxConnsPerHost = 4096, 4096, 0
	if insecure {
		// Staging uses a private CA; the flag is explicit so it is never silent.
		tr.TLSClientConfig = insecureTLS()
	}
	return &http.Client{Transport: tr, Timeout: 30 * time.Second}
}

func cmdSmoke(args []string) error {
	fs := flag.NewFlagSet("smoke", flag.ExitOnError)
	fx, sc, insecure := fs.String("fixtures", "", "fixtures json"), fs.String("scenario", "", "scenario json"), fs.Bool("insecure", false, "skip TLS verification")
	_ = fs.Parse(args)
	var f Fixtures
	var s Scenario
	if err := loadJSON(*fx, &f); err != nil {
		return err
	}
	if err := loadJSON(*sc, &s); err != nil {
		return err
	}
	c := newClient(*insecure)
	bad := 0
	for i, r := range s.Requests {
		req, err := f.build(r, uint64(i))
		if err != nil {
			return err
		}
		// A stream never ends on its own: read the status line and headers, then hang up.
		cancel := func() {}
		if s.Kind == "sse" {
			var ctx context.Context
			ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
			req = req.WithContext(ctx)
			req.Header.Set("Accept", "text/event-stream")
		}
		resp, err := c.Do(req)
		if err != nil {
			cancel()
			fmt.Printf("FAIL %-6s %-50s %v\n", req.Method, shown(r.Path), err)
			bad++
			continue
		}
		if s.Kind != "sse" {
			_, _ = io.Copy(io.Discard, resp.Body)
		}
		resp.Body.Close()
		cancel()
		verdict := "ok  "
		if resp.StatusCode/100 != 2 {
			verdict = "FAIL"
			bad++
		}
		fmt.Printf("%s %-6s %-50s %d\n", verdict, req.Method, shown(r.Path), resp.StatusCode)
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d requests were not 2xx: fix the scenario or the fixtures before measuring", bad, len(s.Requests))
	}
	return nil
}

// shown is a request path safe to print: the token placeholder is never expanded here, and a query
// string is cut off so a path that carries a credential cannot reach a log.
func shown(path string) string {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		return path[:i] + "?..."
	}
	return path
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	fx, sc := fs.String("fixtures", "", "fixtures json"), fs.String("scenario", "", "scenario json")
	out, label := fs.String("out", ".", "directory for the result json"), fs.String("label", "", "run label, for example baseline or weft")
	insecure := fs.Bool("insecure", false, "skip TLS verification")
	_ = fs.Parse(args)
	var f Fixtures
	var s Scenario
	if err := loadJSON(*fx, &f); err != nil {
		return err
	}
	if err := loadJSON(*sc, &s); err != nil {
		return err
	}
	dur, warm, err := s.duration()
	if err != nil {
		return err
	}
	if len(s.Requests) == 0 {
		return fmt.Errorf("scenario %s has no requests", s.Name)
	}
	c := newClient(*insecure)
	var res Result
	if s.Kind == "sse" {
		res, err = runSSE(c, &f, &s, dur)
	} else {
		res, err = runHTTP(c, &f, &s, dur, warm)
	}
	if err != nil {
		return err
	}
	res.Scenario, res.Label, res.GoVersion, res.CPUs = s.Name, *label, runtime.Version(), runtime.NumCPU()
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	path := filepath.Join(*out, s.Name+".json")
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("%s: %d requests, %d ok, %.0f ok/s, p50 %.1f ms, p95 %.1f ms, p99 %.1f ms -> %s\n",
		s.Name, res.Requests, res.OK, res.Throughput, res.LatencyMS.P50, res.LatencyMS.P95, res.LatencyMS.P99, path)
	return nil
}

type sample struct {
	us     int64
	status string
}

func runHTTP(c *http.Client, f *Fixtures, s *Scenario, dur, warm time.Duration) (Result, error) {
	var seq atomic.Uint64
	var mu sync.Mutex
	var samples []sample
	measureFrom := time.Now().Add(warm)
	end := measureFrom.Add(dur)

	do := func(due time.Time) {
		n := seq.Add(1) - 1
		req, err := f.build(pick(s.Requests, n), n)
		var st string
		if err != nil {
			st = "build_error"
		} else if resp, err := c.Do(req); err != nil {
			st = "transport_error"
		} else {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			st = strconv.Itoa(resp.StatusCode)
		}
		done := time.Now()
		if due.Before(measureFrom) {
			return // warm-up
		}
		mu.Lock()
		samples = append(samples, sample{done.Sub(due).Microseconds(), st})
		mu.Unlock()
	}

	conc := s.Concurrency
	var wg sync.WaitGroup
	mode := "closed"
	if s.Rate > 0 {
		mode = "open"
		conc = max(conc, 1024) // cap on requests in flight; latency still counts the wait
		sem := make(chan struct{}, conc)
		interval := time.Duration(float64(time.Second) / s.Rate)
		start := time.Now()
		for i := 0; ; i++ {
			due := start.Add(time.Duration(i) * interval)
			if due.After(end) {
				break
			}
			time.Sleep(time.Until(due))
			sem <- struct{}{}
			wg.Add(1)
			go func() { defer wg.Done(); defer func() { <-sem }(); do(due) }()
		}
	} else {
		conc = max(conc, 1)
		for w := 0; w < conc; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					now := time.Now()
					if now.After(end) {
						return
					}
					do(now)
				}
			}()
		}
	}
	wg.Wait()

	r := Result{StartedAt: measureFrom, DurationS: dur.Seconds(), Mode: mode, Rate: s.Rate, Statuses: map[string]int{}}
	us := make([]int64, 0, len(samples))
	for _, sm := range samples {
		r.Statuses[sm.status]++
		if len(sm.status) == 3 && sm.status[0] == '2' {
			r.OK++
		}
		us = append(us, sm.us)
	}
	r.Requests = len(samples)
	r.Throughput = float64(r.OK) / dur.Seconds()
	r.LatencyMS = percentiles(us)
	return r, nil
}

// runSSE opens s.Connections streams and holds them for dur. The point is the memory and CPU the
// server spends per idle connection, which the collector samples from outside; here we record how
// many connected and how long the handshake took.
func runSSE(c *http.Client, f *Fixtures, s *Scenario, dur time.Duration) (Result, error) {
	n := max(s.Connections, 1)
	ctx, cancel := context.WithTimeout(context.Background(), dur)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var connect []int64
	statuses := map[string]int{}
	connected := 0
	started := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req, err := f.build(s.Requests[0], uint64(i))
			if err != nil {
				return
			}
			req = req.WithContext(ctx)
			req.Header.Set("Accept", "text/event-stream")
			t0 := time.Now()
			resp, err := c.Do(req)
			mu.Lock()
			if err != nil {
				statuses["transport_error"]++
				mu.Unlock()
				return
			}
			statuses[strconv.Itoa(resp.StatusCode)]++
			if resp.StatusCode/100 == 2 {
				connected++
				connect = append(connect, time.Since(t0).Microseconds())
			}
			mu.Unlock()
			_, _ = io.Copy(io.Discard, resp.Body) // held until ctx ends
			resp.Body.Close()
		}(i)
		time.Sleep(2 * time.Millisecond) // ramp, so the handshake numbers are not a thundering herd
	}
	wg.Wait()
	return Result{StartedAt: started, DurationS: dur.Seconds(), Mode: "sse", Requests: n, OK: connected,
		Connected: connected, Statuses: statuses, LatencyMS: percentiles(connect)}, nil
}
