// Command loadgen drives HTTP and SSE load against a stack and writes one JSON result per scenario.
//
// It exists so the same traffic can be replayed against the original saas-core services and the
// weft rewrite, and the numbers compared. It uses only the standard library on purpose: nothing to
// install, nothing that can drift between the two runs.
//
//	loadgen smoke   -fixtures f.json -scenario s.json            # every request once, must be 2xx
//	loadgen run     -fixtures f.json -scenario s.json -out dir   # the measurement
//	loadgen compare -base dirA -new dirB                         # markdown table of A against B
//
// Open-loop mode (rate > 0) sends at a fixed rate and measures from the time a request was due, so
// a slow server shows its queueing instead of hiding it (coordinated omission). Closed-loop mode
// (concurrency > 0, rate = 0) finds the throughput the stack can sustain.
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "smoke":
		err = cmdSmoke(os.Args[2:])
	case "run":
		err = cmdRun(os.Args[2:])
	case "compare":
		err = cmdCompare(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: loadgen smoke|run|compare [flags]")
	os.Exit(2)
}
