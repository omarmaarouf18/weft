package trial

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var defaults = limits{p99Pct: 10, p99Slack: time.Millisecond, errorPct: 0.1, memPct: 10, coverage: 95, span: 30 * 24 * time.Hour, run: 7 * 24 * time.Hour}

func runs(p99 ...float64) []Result {
	rs := make([]Result, 0, len(p99))
	for _, v := range p99 {
		rs = append(rs, Result{Requests: 1000, OK: 1000, LatencyMS: Latency{P99: v}})
	}
	return rs
}

func TestJudgeLatency(t *testing.T) {
	for _, c := range []struct {
		name      string
		base, new []Result
		want      verdict
	}{
		{"same", runs(50, 51, 52), runs(50, 51, 52), pass},
		{"within 10%", runs(50, 50, 51), runs(53, 54, 54), pass},
		{"slower, every run", runs(50, 51, 52), runs(60, 61, 62), fail},
		{"slower, but the runs overlap", runs(40, 50, 70), runs(45, 60, 80), notProven},
		{"within the limit, but too noisy to say", runs(30, 50, 70), runs(35, 51, 69), notProven},
		{"faster", runs(50, 51, 52), runs(20, 21, 40), pass},
		{"a fast handler may lose under a millisecond", runs(0.3, 0.3, 0.31), runs(0.6, 0.61, 0.62), pass},
		{"a fast handler that loses more", runs(0.3, 0.3, 0.31), runs(2, 2.1, 2.2), fail},
		{"too few runs", runs(50, 51), runs(50, 51, 52), notProven},
	} {
		if got, why := judgeLatency(pair{base: c.base, new: c.new}, defaults); got != c.want {
			t.Errorf("%s: %s (%s), want %s", c.name, got, why, c.want)
		}
	}
}

func TestJudgeErrors(t *testing.T) {
	bad := runs(1, 1, 1)
	bad[1].OK = 990 // 10 of 3000: 0.33%
	if v, why := judgeErrors(pair{base: runs(1, 1, 1), new: bad}, defaults); v != fail {
		t.Fatalf("new failures: %s (%s), want FAIL", v, why)
	}
	if v, why := judgeErrors(pair{base: bad, new: bad}, defaults); v != pass {
		t.Fatalf("the same failures as before: %s (%s), want PASS", v, why)
	}
	if v, _ := judgeErrors(pair{base: runs(1), new: []Result{{}}}, defaults); v != fail {
		t.Fatal("a side with no requests at all must not pass")
	}
}

// watched builds hourly samples; rss gives the memory at each hour in MiB,
// started the process start time.
func watched(hours int, rss func(h int) float64, started func(h int) int64) []observation {
	t0 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	obs := make([]observation, 0, hours)
	for h := range hours {
		obs = append(obs, observation{at: t0.Add(time.Duration(h) * time.Hour), started: started(h), rss: int64(rss(h) * (1 << 20)), threads: 9, openFiles: 12, ready: 1})
	}
	return obs
}

func TestProductionVerdicts(t *testing.T) {
	const month = 30*24 + 1
	once := func(int) int64 { return 1000 }
	flat := func(int) float64 { return 40 }
	for _, c := range []struct {
		name      string
		obs       []observation
		span, mem verdict
	}{
		{"flat for a month", watched(month, flat, once), pass, pass},
		{"grows while caches fill, then flat", watched(month, func(h int) float64 { return min(20+float64(h), 40) }, once), pass, pass},
		{"leaks", watched(month, func(h int) float64 { return 40 + float64(h)*0.05 }, once), pass, fail},
		{"a leak is not hidden by the restart at the end", watched(month, func(h int) float64 {
			if h > 600 {
				return 40
			}
			return 40 + float64(h)*0.05
		}, func(h int) int64 {
			if h > 600 {
				return 9000
			}
			return 1000
		}), pass, fail},
		{"restarts every day", watched(month, flat, func(h int) int64 { return int64(h/24) * 86400 }), pass, notProven},
		{"ten days", watched(240, flat, once), notProven, pass},
	} {
		p := summarize(c.obs)
		if v, why := p.judgeSpan(defaults); v != c.span {
			t.Errorf("%s: time in production %s (%s), want %s", c.name, v, why, c.span)
		}
		if v, why := p.judgeMemory(defaults); v != c.mem {
			t.Errorf("%s: memory %s (%s), want %s", c.name, v, why, c.mem)
		}
	}
}

func TestProductionCountsGapsRestartsAndDowntime(t *testing.T) {
	obs := watched(30*24+1, func(int) float64 { return 40 }, func(h int) int64 {
		if h >= 400 {
			return 5000
		}
		return 1000 + int64(h%2) // the clock was adjusted: not a restart
	})
	obs[100].rss, obs[100].started = -1, -1
	obs[101].ready = 0
	p := summarize(obs)
	if p.restarts != 1 || p.down != 2 {
		t.Fatalf("restarts %d, down %d; want 1 and 2", p.restarts, p.down)
	}
	if v, _ := p.judgeSpan(defaults); v != pass {
		t.Fatal("the run is fully sampled")
	}
	p = summarize(append(append([]observation{}, obs[:200]...), obs[400:]...))
	if v, why := p.judgeSpan(defaults); v != notProven || !strings.Contains(why, "95% is needed") {
		t.Fatalf("eight days without samples: %s (%s), want NOT PROVEN", v, why)
	}
}

func writeResults(t *testing.T, dir, id string) string {
	t.Helper()
	srv := slowServer(t, 0)
	sc := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(sc, []byte(`{"name":"reads","rate":200,"duration":"50ms","requests":[{"path":"/customers/`+id+`?token={token}","role":"user"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fx := filepath.Join(t.TempDir(), "f.json")
	if err := os.WriteFile(fx, []byte(`{"tokens":{"user":["very-secret-token"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), dir)
	if err := cmdRun([]string{"-fixtures", fx, "-url", srv, "-scenario", sc, "-out", out, "-repeat", "3", "-pause", "0s", "-label", "acme-billing"}, new(bytes.Buffer)); err != nil {
		t.Fatal(err)
	}
	return out
}

// The report is meant to be shared: nothing in it may identify the service.
func TestReportHoldsNothingThatIdentifiesTheService(t *testing.T) {
	a, b := writeResults(t, "a", "42"), writeResults(t, "b", "42")
	watch := filepath.Join(t.TempDir(), "watch.csv")
	for _, o := range watched(100, func(int) float64 { return 40 }, func(int) int64 { return 1000 }) {
		if err := appendRow(watch, o); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := cmdReport([]string{"-base", a, "-new", b, "-watch", watch, "-binary", self}, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{"| p99 latency, reads |", "**NOT PROVEN** | 4.1 days watched", "## To fill in by hand", "- go1."} {
		if !strings.Contains(text, want) {
			t.Errorf("the report lacks %q", want)
		}
	}
	host, _ := os.Hostname()
	for _, secret := range []string{"127.0.0.1", "very-secret-token", "customers", "acme-billing", a, watch, self, host} {
		if secret != "" && strings.Contains(text, secret) {
			t.Errorf("the report contains %q", secret)
		}
	}
	if t.Failed() {
		t.Log(text)
	}
}

func TestReportRefusesDifferentLoads(t *testing.T) {
	a, b := writeResults(t, "a", "1"), writeResults(t, "b", "2")
	err := cmdReport([]string{"-base", a, "-new", b}, new(bytes.Buffer))
	if err == nil || !strings.Contains(err.Error(), "different scenario files") {
		t.Fatalf("got %v", err)
	}
}
