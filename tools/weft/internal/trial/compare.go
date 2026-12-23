package trial

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// loadDir reads every result in dir, grouped by scenario. A scenario measured
// with -repeat has several.
func loadDir(dir string) (map[string][]Result, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	m := map[string][]Result{}
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- result files in the directory the user names
		if err != nil {
			return nil, err
		}
		var r Result
		if json.Unmarshal(b, &r) == nil && r.Scenario != "" {
			m[r.Scenario] = append(m[r.Scenario], r)
		}
	}
	return m, nil
}

// pair is one scenario measured on both sides.
type pair struct {
	name      string
	base, new []Result
}

// loadPairs matches the scenarios of two result directories. Different loads
// under one name are an error: comparing them would produce a number that
// means nothing.
func loadPairs(base, next string) ([]pair, error) {
	if base == "" || next == "" {
		return nil, errors.New("-base and -new are required")
	}
	a, err := loadDir(base)
	if err != nil {
		return nil, err
	}
	b, err := loadDir(next)
	if err != nil {
		return nil, err
	}
	var ps []pair
	for n := range a {
		if len(b[n]) > 0 {
			ps = append(ps, pair{n, a[n], b[n]})
		}
	}
	if len(ps) == 0 {
		return nil, fmt.Errorf("no scenario appears in both %s and %s", base, next)
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].name < ps[j].name })
	for _, p := range ps {
		id := ""
		for _, r := range append(append([]Result{}, p.base...), p.new...) {
			if r.ScenarioID == "" { // written before results carried an id
				continue
			}
			if id != "" && r.ScenarioID != id {
				return nil, fmt.Errorf("scenario %s: the results come from different scenario files; measure both sides with the same one", p.name)
			}
			id = r.ScenarioID
		}
	}
	return ps, nil
}

// medianRun is the run with the median p95, as bench/saas-core picks it.
func medianRun(rs []Result) Result {
	s := append([]Result(nil), rs...)
	sort.Slice(s, func(i, j int) bool { return s[i].LatencyMS.P95 < s[j].LatencyMS.P95 })
	return s[len(s)/2]
}

func delta(a, b float64) string {
	if a == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%+.0f%%", (b-a)/a*100)
}

func cmdCompare(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	base, next := fs.String("base", "", "results directory of the original"), fs.String("new", "", "results directory of the weft version")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ps, err := loadPairs(*base, *next)
	if err != nil {
		return err
	}
	var sb strings.Builder
	sb.WriteString("| scenario | metric | original | rewrite | change |\n|---|---|---:|---:|---:|\n")
	row := func(n, m string, x, y float64, f string) {
		fmt.Fprintf(&sb, "| %s | %s | "+f+" | "+f+" | %s |\n", n, m, x, y, delta(x, y))
	}
	for _, p := range ps {
		n, x, y := p.name, medianRun(p.base), medianRun(p.new)
		if x.Mode == "sse" {
			row(n, "connected", float64(x.Connected), float64(y.Connected), "%.0f")
			row(n, "connect p95 (ms)", x.LatencyMS.P95, y.LatencyMS.P95, "%.1f")
			continue
		}
		row(n, "ok/s", x.Throughput, y.Throughput, "%.0f")
		row(n, "p50 (ms)", x.LatencyMS.P50, y.LatencyMS.P50, "%.2f")
		row(n, "p95 (ms)", x.LatencyMS.P95, y.LatencyMS.P95, "%.2f")
		row(n, "p99 (ms)", x.LatencyMS.P99, y.LatencyMS.P99, "%.2f")
		row(n, "errors", float64(x.Requests-x.OK), float64(y.Requests-y.OK), "%.0f")
	}
	_, err = io.WriteString(out, sb.String())
	return err
}
