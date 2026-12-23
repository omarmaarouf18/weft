package trial

import (
	"debug/buildinfo"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

// verdict is the answer to one measurable criterion. notProven is not a
// failure: the numbers cannot answer yet, and the reason says what is missing.
type verdict string

const (
	pass      verdict = "PASS"
	fail      verdict = "FAIL"
	notProven verdict = "NOT PROVEN"
)

// limits are the criteria of docs/OUTSIDE_TRIAL.md, as flags so that a trial
// can agree on others before it starts.
type limits struct {
	p99Pct   float64       // the weft version's p99 may be this much slower, in percent
	p99Slack time.Duration // or this much slower, whichever allows more
	errorPct float64       // rise in the share of failed requests, in percentage points
	memPct   float64       // memory growth within the longest uninterrupted run, in percent
	span     time.Duration // length of the production run
	run      time.Duration // shortest uninterrupted run that can show a leak
	coverage float64       // share of the span that has samples, in percent
}

// minRuns is how often each side is measured before its spread means anything.
const minRuns = 3

// spread is the lowest, middle and highest p99 of one side, in milliseconds.
type spread struct{ lo, mid, hi float64 }

func p99s(rs []Result) spread {
	v := make([]float64, 0, len(rs))
	for _, r := range rs {
		v = append(v, r.LatencyMS.P99)
	}
	sort.Float64s(v)
	return spread{v[0], median(v), v[len(v)-1]}
}

// median of sorted values.
func median(v []float64) float64 {
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2]) / 2
}

// judgeLatency compares two sets of runs. The runs of one side differ from
// each other on any real server, so a change smaller than that noise is not
// reported as one: a FAIL needs the slowest original run to be faster than
// the fastest weft run, and a PASS needs the noise to be smaller than the
// limit it is judged against.
func judgeLatency(p pair, l limits) (verdict, string) {
	if len(p.base) < minRuns || len(p.new) < minRuns {
		return notProven, fmt.Sprintf("measured %d and %d times; %d per side are needed (-repeat)", len(p.base), len(p.new), minRuns)
	}
	a, b := p99s(p.base), p99s(p.new)
	slack := float64(l.p99Slack) / float64(time.Millisecond)
	allowed := max(a.mid*l.p99Pct/100, slack)
	change := b.mid - a.mid
	noise := max(a.hi-a.lo, b.hi-b.lo)
	switch {
	case change > allowed && b.lo > a.hi:
		return fail, fmt.Sprintf("%.2f ms slower; %.2f ms allowed", change, allowed)
	case change > allowed:
		return notProven, fmt.Sprintf("%.2f ms slower with %.2f ms allowed, but identical runs differ by up to %.2f ms: measure longer on a quieter server", change, allowed, noise)
	case noise > allowed && b.hi > a.lo+allowed:
		return notProven, fmt.Sprintf("within the limit, but identical runs differ by up to %.2f ms and only %.2f ms are allowed: measure longer on a quieter server", noise, allowed)
	}
	return pass, fmt.Sprintf("%+.2f ms; %.2f ms allowed", change, allowed)
}

// errorShare is the failed part of all requests of all runs, in percent.
func errorShare(rs []Result) float64 {
	var n, ok int
	for _, r := range rs {
		n += r.Requests
		ok += r.OK
	}
	if n == 0 {
		return 100
	}
	return float64(n-ok) / float64(n) * 100
}

func judgeErrors(p pair, l limits) (verdict, string) {
	a, b := errorShare(p.base), errorShare(p.new)
	why := fmt.Sprintf("%.3f%% of requests failed before, %.3f%% with weft", a, b)
	if b-a > l.errorPct {
		return fail, why
	}
	return pass, why
}

// production is what the watch file says about the days in production.
type production struct {
	samples, down      int
	span, covered      time.Duration
	restarts           int
	longest            time.Duration
	first, last        float64 // median memory of the first and last third of the longest run, bytes
	filesFirst, filesN float64 // the same for open files; 0 when they were not readable
}

// warmUp is left out of a long run: caches and connection pools fill then.
const warmUp = 24 * time.Hour

func summarize(obs []observation) production {
	var p production
	if len(obs) == 0 {
		return p
	}
	sort.SliceStable(obs, func(i, j int) bool { return obs[i].at.Before(obs[j].at) })
	p.samples = len(obs)
	p.span = obs[len(obs)-1].at.Sub(obs[0].at)

	// A gap longer than a few usual intervals means nobody was watching.
	gaps := make([]float64, 0, len(obs))
	for i := 1; i < len(obs); i++ {
		gaps = append(gaps, float64(obs[i].at.Sub(obs[i-1].at)))
	}
	if len(gaps) > 0 {
		s := append([]float64(nil), gaps...)
		sort.Float64s(s)
		usual := median(s)
		for _, g := range gaps {
			p.covered += time.Duration(min(g, max(5*usual, float64(time.Second))))
		}
	}

	var run, best []observation
	started := int64(-1)
	for _, o := range obs {
		if o.rss < 0 || o.ready == 0 {
			p.down++
		}
		if o.rss < 0 || o.started < 0 {
			continue
		}
		// The start time is computed from the boot time, which the kernel
		// shifts by a second when the clock is adjusted.
		if started >= 0 && abs(o.started-started) > 2 {
			p.restarts++
			run = nil
		}
		started = o.started
		run = append(run, o)
		if len(best) == 0 || length(run) > length(best) {
			best = run
		}
	}
	p.longest = length(best)
	if p.longest > 2*warmUp {
		from := best[0].at.Add(warmUp)
		for len(best) > 0 && best[0].at.Before(from) {
			best = best[1:]
		}
	}
	if len(best) >= 3 {
		third := len(best) / 3
		a, b := best[:third], best[len(best)-third:]
		rss := func(o observation) int64 { return o.rss }
		files := func(o observation) int64 { return o.openFiles }
		p.first, p.last = medianOf(a, rss), medianOf(b, rss)
		p.filesFirst, p.filesN = medianOf(a, files), medianOf(b, files)
	}
	return p
}

func abs(n int64) int64 { return max(n, -n) }

func length(run []observation) time.Duration {
	if len(run) == 0 {
		return 0
	}
	return run[len(run)-1].at.Sub(run[0].at)
}

func medianOf(run []observation, get func(observation) int64) float64 {
	v := make([]float64, 0, len(run))
	for _, o := range run {
		if n := get(o); n >= 0 {
			v = append(v, float64(n))
		}
	}
	if len(v) == 0 {
		return 0
	}
	sort.Float64s(v)
	return median(v)
}

func (p production) judgeSpan(l limits) (verdict, string) {
	share := 0.0
	if p.span > 0 {
		share = float64(p.covered) / float64(p.span) * 100
	}
	why := fmt.Sprintf("%s watched, %.0f%% of it with samples", days(p.span), share)
	if p.span < l.span {
		return notProven, why + "; " + days(l.span) + " are needed"
	}
	if share < l.coverage {
		return notProven, why + fmt.Sprintf("; %.0f%% is needed", l.coverage)
	}
	return pass, why
}

func (p production) judgeMemory(l limits) (verdict, string) {
	if p.longest < l.run || p.first == 0 {
		return notProven, fmt.Sprintf("the longest run without a restart is %s; %s are needed to see a leak", days(p.longest), days(l.run))
	}
	growth := (p.last - p.first) / p.first * 100
	why := fmt.Sprintf("%.1f MiB, then %.1f MiB (%+.0f%%) within %s without a restart; %.0f%% allowed", p.first/(1<<20), p.last/(1<<20), growth, days(p.longest), l.memPct)
	if growth > l.memPct {
		return fail, why
	}
	return pass, why
}

func days(d time.Duration) string { return fmt.Sprintf("%.1f days", d.Hours()/24) }

func cmdReport(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	base, next := fs.String("base", "", "results directory of the original"), fs.String("new", "", "results directory of the weft version")
	watch := fs.String("watch", "", "watch file of the production run (leave out before it starts)")
	binary := fs.String("binary", "", "the service's executable: lists the weft modules and the Go version it was built with")
	file := fs.String("out", "", "write the report here instead of printing it")
	l := limits{}
	fs.Float64Var(&l.p99Pct, "p99-limit", 10, "allowed rise of p99 latency, percent")
	fs.DurationVar(&l.p99Slack, "p99-slack", time.Millisecond, "rise of p99 that is always allowed: a fast handler doubles over nothing")
	fs.Float64Var(&l.errorPct, "error-limit", 0.1, "allowed rise of the failed share of requests, percentage points")
	fs.Float64Var(&l.memPct, "memory-limit", 10, "allowed memory growth in the longest run without a restart, percent")
	fs.Float64Var(&l.coverage, "coverage", 95, "share of the production run that needs samples, percent")
	span := fs.Float64("days", 30, "days in production")
	run := fs.Float64("run-days", 7, "days without a restart needed to judge memory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	l.span, l.run = time.Duration(*span*float64(24*time.Hour)), time.Duration(*run*float64(24*time.Hour))
	ps, err := loadPairs(*base, *next)
	if err != nil {
		return err
	}
	var obs []observation
	if *watch != "" {
		if obs, err = readWatch(*watch); err != nil {
			return err
		}
		if len(obs) == 0 {
			return errors.New("the watch file has no samples")
		}
	}
	var built *debug.BuildInfo
	if *binary != "" {
		if built, err = buildinfo.ReadFile(*binary); err != nil {
			return err
		}
	}
	text := render(ps, obs, built, l)
	if *file == "" {
		_, err = io.WriteString(out, text)
		return err
	}
	if err := os.WriteFile(*file, []byte(text), 0o600); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s written; read it, fill in the empty parts, and decide whether to share it\n", *file)
	return err
}

// render writes the report. It holds numbers, versions and scenario names,
// and nothing that says whose service or which server it was.
func render(ps []pair, obs []observation, built *debug.BuildInfo, l limits) string {
	var b strings.Builder
	line := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	line("# weft outside trial report\n")
	line("Generated by `weft trial report`. Nothing was sent anywhere: sharing this file is up to you.")
	line("The criteria are explained in docs/OUTSIDE_TRIAL.md of the weft repository.\n")

	line("## Measured\n")
	line("| Criterion | Verdict | Numbers |\n|---|---|---|")
	for _, p := range ps {
		v, why := judgeLatency(p, l)
		line("| p99 latency, %s | **%s** | %s |", p.name, v, why)
		v, why = judgeErrors(p, l)
		line("| Failed requests, %s | **%s** | %s |", p.name, v, why)
	}
	var prod production
	if obs == nil {
		line("| Time in production | **%s** | no watch file yet |", notProven)
		line("| Memory | **%s** | no watch file yet |", notProven)
	} else {
		prod = summarize(obs)
		v, why := prod.judgeSpan(l)
		line("| Time in production | **%s** | %s |", v, why)
		v, why = prod.judgeMemory(l)
		line("| Memory | **%s** | %s |", v, why)
	}

	line("\n## Load tests\n")
	line("| Scenario | Side | Runs | Load | ok/s | p50 ms | p95 ms | p99 ms (lowest to highest) |\n|---|---|---:|---|---:|---:|---:|---:|")
	for _, p := range ps {
		for _, side := range []struct {
			name string
			rs   []Result
		}{{"original", p.base}, {"weft", p.new}} {
			r, s := medianRun(side.rs), p99s(side.rs)
			load := r.Mode + " loop"
			if r.Rate > 0 {
				load = fmt.Sprintf("%.0f/s", r.Rate)
			}
			line("| %s | %s | %d | %s for %.0f s | %.0f | %.2f | %.2f | %.2f (%.2f to %.2f) |", p.name, side.name, len(side.rs), load, r.DurationS,
				r.Throughput, r.LatencyMS.P50, r.LatencyMS.P95, s.mid, s.lo, s.hi)
		}
	}
	machines := map[string]bool{}
	for _, p := range ps {
		for _, r := range append(append([]Result{}, p.base...), p.new...) {
			machines[fmt.Sprintf("%s, %d CPUs, %s", r.Platform, r.CPUs, r.GoVersion)] = true
		}
	}
	names := make([]string, 0, len(machines))
	for m := range machines {
		names = append(names, m)
	}
	sort.Strings(names)
	line("\nLoad came from: %s.", strings.Join(names, "; "))
	if len(names) > 1 {
		line("\n**The two sides were not measured from the same machine, so the latency verdicts above do not count.**")
	}

	if obs != nil {
		line("\n## Production\n")
		line("| | |\n|---|---|")
		line("| Samples | %d |", prod.samples)
		line("| Samples where the service was not running or not ready | %d |", prod.down)
		line("| Restarts (explain each one below; a deploy is one) | %d |", prod.restarts)
		if prod.filesFirst > 0 {
			line("| Open files, start and end of the longest run | %.0f, %.0f |", prod.filesFirst, prod.filesN)
		}
	}

	line("\n## Built with\n")
	if built == nil {
		line("_(run the report with `-binary <your service>` to fill this in)_")
	} else {
		line("- %s", built.GoVersion)
		for _, d := range built.Deps {
			if strings.HasPrefix(d.Path, "github.com/omarmaarouf18/weft/") {
				v := d.Version
				if d.Replace != nil {
					v += " (replaced: this is not the released code)"
				}
				line("- %s %s", strings.TrimPrefix(d.Path, "github.com/omarmaarouf18/weft/"), v)
			}
		}
	}

	b.WriteString(`
## To fill in by hand

**Environment** (no names or addresses needed)
- Hosting (provider type, VM, container or Kubernetes), CPU type and memory:
- Linux distribution and kernel:
- Database, cache and broker, with versions and who runs them:

**weft packages your code imports**, the output of
` + "`go list -f '{{join .Imports \"\\n\"}}' ./... | grep weft | sort -u`" + `:

**Steps**

| Step | Done, by whom, how long | Anything the docs did not say |
|---|---|---|
| Installed from the docs, with no help and no change by weft's maintainers | | |
| Upgraded to the next version in production | | |
| Rolled back, with no data lost | | |

**Findings**: link each issue, with the class it got (weft, docs, environment, own code):

**Would you keep it?** Yes or no, and why:
`)
	return b.String()
}
