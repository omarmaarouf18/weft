package service

import (
	"bufio"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/bus"
)

// TestMetricsMatchDocs pins the Prometheus metric names and label keys
// exposed by a service (HTTP + bus) against the table in docs/OPERATIONS.md,
// and verifies that every row of the table is covered either here or by the
// explicit driver-owned list (checked by drivers/redis and drivers/grpc).
func TestMetricsMatchDocs(t *testing.T) {
	doc := parseMetricsDoc(t, filepath.Join("..", "..", "docs", "OPERATIONS.md"))

	driverOwned := map[string]string{
		"bus_consumer_pending":         "drivers/redis",
		"bus_consumer_lag":             "drivers/redis",
		"bus_stream_length":            "drivers/redis",
		"bus_dead_letters":             "drivers/redis",
		"grpc_server_handled_total":    "drivers/grpc",
		"grpc_server_handling_seconds": "drivers/grpc",
	}
	for _, name := range sortedMapKeys(driverOwned) {
		if _, ok := doc[name]; !ok {
			t.Errorf("metric %q is listed as owned by %s but missing from docs/OPERATIONS.md", name, driverOwned[name])
		}
	}

	s := newTestService(t, nil)
	s.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handled := make(chan struct{}, 1)
	if err := s.Subscribe("orders.created", func(context.Context, bus.Message) error {
		select {
		case handled <- struct{}{}:
		default:
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Shutdown(context.Background()) }()

	base := "http://" + local(s.Addr())
	if resp, _ := get(t, base+"/orders/1"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /orders/1: status %d", resp.StatusCode)
	}
	if _, err := s.Publish(context.Background(), "orders.created", map[string]string{"id": "1"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("bus message was not handled")
	}

	// bus.Instrument increments bus_handled_total immediately after the
	// handler returns, so poll briefly until the sample appears.
	var body string
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, b := get(t, base+"/metrics")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /metrics: status %d", resp.StatusCode)
		}
		body = b
		if strings.Contains(body, "bus_handled_total{") {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	got := parsePrometheus(t, body)

	for _, name := range sortedMapKeys(got) {
		if _, ok := doc[name]; !ok {
			t.Errorf("metric %q is emitted by code (/metrics) but missing from docs/OPERATIONS.md", name)
		}
	}

	for _, name := range sortedMapKeys(doc) {
		if _, ownedByDriver := driverOwned[name]; ownedByDriver {
			continue
		}
		dm := doc[name]
		gm, ok := got[name]
		if !ok {
			t.Errorf("metric %q is documented in docs/OPERATIONS.md but missing from code (/metrics) output", name)
			continue
		}
		if !gm.hasSample {
			t.Errorf("metric %q is documented in docs/OPERATIONS.md but emitted no samples in code (/metrics) output", name)
			continue
		}
		if dm.gauge && gm.typ != "gauge" {
			t.Errorf("metric %q is documented as gauge in docs/OPERATIONS.md but code (/metrics) emitted type %q", name, gm.typ)
		}
		for _, label := range sortedMapKeys(gm.labels) {
			if !dm.labels[label] {
				t.Errorf("metric %q: label %q is emitted by code (/metrics) but missing from docs/OPERATIONS.md", name, label)
			}
		}
		for _, label := range sortedMapKeys(dm.labels) {
			if !gm.labels[label] {
				t.Errorf("metric %q: label %q is documented in docs/OPERATIONS.md but missing from code (/metrics) output", name, label)
			}
		}
	}
}

type docMetric struct {
	gauge  bool
	labels map[string]bool
}

type scrapedMetric struct {
	typ       string
	hasSample bool
	labels    map[string]bool
}

func parseMetricsDoc(t *testing.T, path string) map[string]docMetric {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- fixed repo doc path
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]docMetric{}
	inSection := false
	inTable := false
	sawHeader := false
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !inSection {
			if line == "## Metrics (Prometheus text format)" {
				inSection = true
			}
			continue
		}
		if strings.HasPrefix(line, "## ") {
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
			t.Fatalf("malformed metrics table row %q in %s", line, path)
		}
		col0 := strings.TrimSpace(cells[0])
		col1 := strings.TrimSpace(cells[1])
		if !sawHeader {
			sawHeader = true
			continue
		}
		if strings.HasPrefix(col0, "---") || strings.HasPrefix(col0, ":-") {
			continue
		}
		if !strings.HasPrefix(col0, "`") {
			t.Fatalf("expected backtick-quoted metric name in %q (%s)", col0, path)
		}
		end := strings.Index(col0[1:], "`")
		if end < 0 {
			t.Fatalf("unterminated backtick in %q (%s)", col0, path)
		}
		name := col0[1 : 1+end]
		rest := strings.TrimSpace(col0[2+end:])
		gauge := false
		switch rest {
		case "":
		case "(gauge)":
			gauge = true
		default:
			t.Fatalf("unexpected suffix %q for metric %q in %s", rest, name, path)
		}
		if _, dup := out[name]; dup {
			t.Fatalf("duplicate metric %q in %s", name, path)
		}
		labels := map[string]bool{}
		for _, part := range strings.Split(stripParens(col1), ",") {
			if k := strings.Trim(strings.TrimSpace(part), "`"); k != "" {
				labels[k] = true
			}
		}
		out[name] = docMetric{gauge: gauge, labels: labels}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatalf("found no metrics table under \"## Metrics (Prometheus text format)\" in %s", path)
	}
	return out
}

func stripParens(s string) string {
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

func parsePrometheus(t *testing.T, text string) map[string]*scrapedMetric {
	t.Helper()
	out := map[string]*scrapedMetric{}
	getMetric := func(name string) *scrapedMetric {
		m := out[name]
		if m == nil {
			m = &scrapedMetric{labels: map[string]bool{}}
			out[name] = m
		}
		return m
	}

	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if rest, ok := strings.CutPrefix(line, "# TYPE "); ok {
				fields := strings.Fields(rest)
				if len(fields) >= 2 {
					getMetric(fields[0]).typ = fields[1]
				}
			}
			continue
		}

		sampleName, labelStr := parseSampleHead(t, line)
		familyName := sampleName
		for _, suffix := range []string{"_bucket", "_sum", "_count"} {
			if base, ok := strings.CutSuffix(sampleName, suffix); ok {
				if f, exists := out[base]; exists && f.typ == "histogram" {
					familyName = base
					break
				}
			}
		}
		m := getMetric(familyName)
		m.hasSample = true
		for _, k := range parseLabelKeys(t, labelStr) {
			if m.typ == "histogram" && k == "le" {
				continue
			}
			m.labels[k] = true
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func parseSampleHead(t *testing.T, line string) (name, labels string) {
	t.Helper()
	i := strings.IndexAny(line, "{ \t")
	if i < 0 {
		t.Fatalf("malformed Prometheus sample line: %q", line)
	}
	name = line[:i]
	if line[i] != '{' {
		return name, ""
	}
	inQuote := false
	escaped := false
	for j := i + 1; j < len(line); j++ {
		c := line[j]
		if inQuote {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inQuote = false
			}
			continue
		}
		if c == '"' {
			inQuote = true
		} else if c == '}' {
			return name, line[i+1 : j]
		}
	}
	t.Fatalf("unterminated label set in Prometheus sample line: %q", line)
	return "", ""
}

func parseLabelKeys(t *testing.T, s string) []string {
	t.Helper()
	var keys []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ',' || s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			t.Fatalf("malformed label pair in %q", s)
		}
		key := strings.TrimSpace(s[i : i+eq])
		keys = append(keys, key)
		i += eq + 1
		if i >= len(s) || s[i] != '"' {
			t.Fatalf("expected quoted label value for %q in %q", key, s)
		}
		i++
		escaped := false
		closed := false
		for i < len(s) {
			c := s[i]
			i++
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				closed = true
				break
			}
		}
		if !closed {
			t.Fatalf("unterminated label value for %q in %q", key, s)
		}
	}
	return keys
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
