// Package trial is `weft trial`: it measures a service before and after it
// moves to weft, watches it in production, and writes one report.
//
//	weft trial smoke  -fixtures f.json -scenario s.json             every request once, must be 2xx
//	weft trial run    -fixtures f.json -scenario s.json -out dir    the measurement (-repeat n)
//	weft trial compare -base dirA -new dirB                         markdown table of A against B
//	weft trial watch  -process name -out watch.csv                  memory, files, restarts over days
//	weft trial report -base dirA -new dirB -watch watch.csv         the verdicts and the report
//
// It is for people outside this repository who try weft on their own servers
// (docs/OUTSIDE_TRIAL.md), and it is the load generator of bench/saas-core.
//
// It never sends anything to weft's maintainers or to any third party. It
// connects only to the addresses its user passes (the service under test) and
// writes local files; the report holds no address, path, token or host name,
// and its user decides whether to share it.
//
// Open-loop mode (rate > 0) sends at a fixed rate and measures from the time a
// request was due, so a slow server shows its queueing instead of hiding it
// (coordinated omission). Closed-loop mode (concurrency > 0, rate = 0) finds
// the throughput the service can sustain.
package trial

import (
	"context"
	"errors"
	"io"
)

// Usage is printed for a missing or unknown command.
const Usage = "usage: weft trial smoke|run|compare|watch|report [flags] (-h after a command lists its flags)"

// Run executes one trial command; args start with the command's name. ctx ends
// a watch early without losing what it recorded.
func Run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(Usage)
	}
	switch args[0] {
	case "smoke":
		return cmdSmoke(args[1:], out)
	case "run":
		return cmdRun(args[1:], out)
	case "compare":
		return cmdCompare(args[1:], out)
	case "watch":
		return cmdWatch(ctx, args[1:], out)
	case "report":
		return cmdReport(args[1:], out)
	}
	return errors.New(Usage)
}
