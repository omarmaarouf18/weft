package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func loadDir(dir string) (map[string]Result, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	m := map[string]Result{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var r Result
		if json.Unmarshal(b, &r) == nil && r.Scenario != "" {
			m[r.Scenario] = r
		}
	}
	return m, nil
}

func delta(a, b float64) string {
	if a == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%+.0f%%", (b-a)/a*100)
}

func cmdCompare(args []string) error {
	fs := flag.NewFlagSet("compare", flag.ExitOnError)
	base, next := fs.String("base", "", "results directory of the original"), fs.String("new", "", "results directory of the rewrite")
	_ = fs.Parse(args)
	a, err := loadDir(*base)
	if err != nil {
		return err
	}
	b, err := loadDir(*next)
	if err != nil {
		return err
	}
	var names []string
	for n := range a {
		if _, ok := b[n]; ok {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return fmt.Errorf("no scenario appears in both %s and %s", *base, *next)
	}
	var sb strings.Builder
	sb.WriteString("| scenario | metric | original | rewrite | change |\n|---|---|---:|---:|---:|\n")
	row := func(n, m string, x, y float64, f string, lowerBetter bool) {
		note := delta(x, y)
		_ = lowerBetter
		fmt.Fprintf(&sb, "| %s | %s | "+f+" | "+f+" | %s |\n", n, m, x, y, note)
	}
	for _, n := range names {
		x, y := a[n], b[n]
		if x.Mode == "sse" {
			row(n, "connected", float64(x.Connected), float64(y.Connected), "%.0f", false)
			row(n, "connect p95 (ms)", x.LatencyMS.P95, y.LatencyMS.P95, "%.1f", true)
			continue
		}
		row(n, "ok/s", x.Throughput, y.Throughput, "%.0f", false)
		row(n, "p50 (ms)", x.LatencyMS.P50, y.LatencyMS.P50, "%.2f", true)
		row(n, "p95 (ms)", x.LatencyMS.P95, y.LatencyMS.P95, "%.2f", true)
		row(n, "p99 (ms)", x.LatencyMS.P99, y.LatencyMS.P99, "%.2f", true)
		row(n, "errors", float64(x.Requests-x.OK), float64(y.Requests-y.OK), "%.0f", true)
	}
	fmt.Print(sb.String())
	return nil
}
