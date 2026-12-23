package trial

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// watchHeader is the watch file's format. Anything can write it (an export
// from an existing monitoring system, for example): one row per sample, times
// in RFC 3339, an unknown value left empty. started is the Unix time the
// process started, which is how a restart is seen; a row with an empty
// rss_bytes says the process was not running.
var watchHeader = []string{"time", "started", "rss_bytes", "threads", "open_files", "ready"}

// observation is one row of the watch file. A negative number is unknown.
type observation struct {
	at        time.Time
	started   int64
	rss       int64
	threads   int64
	openFiles int64
	ready     int // 1 ready, 0 not ready, -1 not probed
}

func (o observation) row() []string {
	n := func(v int64) string {
		if v < 0 {
			return ""
		}
		return strconv.FormatInt(v, 10)
	}
	return []string{o.at.UTC().Format(time.RFC3339), n(o.started), n(o.rss), n(o.threads), n(o.openFiles), n(int64(o.ready))}
}

func cmdWatch(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	var t target
	t.flags(fs)
	fs.Lookup("url").Usage = "readiness URL to probe with each sample, for example http://localhost:8080/readyz (optional)"
	name := fs.String("process", "", "name of the service's executable, as in ps (survives restarts)")
	pid := fs.Int("pid", 0, "process id instead of -process; the watch ends with the process")
	file := fs.String("out", "watch.csv", "file to append to; an interrupted watch continues in the same file")
	every := fs.Duration("interval", time.Minute, "time between samples")
	once := fs.Bool("once", false, "take one sample and exit, for cron or a systemd timer (survives reboots)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*name == "") == (*pid == 0) {
		return errors.New("pass -process or -pid")
	}
	if *every < time.Second {
		return errors.New("-interval must be at least 1s")
	}
	c, err := t.client(5 * time.Second)
	if err != nil {
		return err
	}
	w := watcher{proc: "/proc", name: *name, pid: *pid, url: t.url, client: c}
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		return fmt.Errorf("watch reads /proc, which this system does not have; write the same file from your monitoring instead: %s", strings.Join(watchHeader, ","))
	}
	o, err := w.sample(ctx)
	if err != nil {
		return err
	}
	if o.rss < 0 && !*once {
		return errors.New("no such process: start the service first, or check the name with ps -e -o pid,args")
	}
	// A wrong address or a missing certificate looks exactly like a service
	// that is down, for thirty days: say so while someone is looking.
	if o.ready == 0 {
		fmt.Fprintf(out, "warning: %s; recorded as not ready\n", w.why)
		if !*once {
			return errors.New("the readiness URL must answer 2xx when the watch starts (outside dev weft serves /readyz over mutual TLS: https, -ca, -cert, -key)")
		}
	}
	if err := appendRow(*file, o); err != nil {
		return err
	}
	if *once {
		return nil
	}
	fmt.Fprintf(out, "watching every %s, appending to %s; stop with Ctrl-C\n", *every, *file)
	tick := time.NewTicker(*every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		o, err := w.sample(ctx)
		if ctx.Err() != nil {
			return nil // stopped in the middle of a probe: not a sample
		}
		if err != nil {
			fmt.Fprintln(out, "sample skipped:", err) // two instances during a deploy: the next one is fine
			continue
		}
		if err := appendRow(*file, o); err != nil {
			return err
		}
		if *pid != 0 && o.rss < 0 {
			return fmt.Errorf("process %d ended", *pid)
		}
	}
}

func appendRow(path string, o observation) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600) // #nosec G304 -- the file the user names
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w := csv.NewWriter(f)
	if st.Size() == 0 {
		_ = w.Write(watchHeader) // kept by w and reported by w.Error
	}
	_ = w.Write(o.row())
	w.Flush()
	return errors.Join(w.Error(), f.Close())
}

type watcher struct {
	proc   string // "/proc"; tests use a directory
	name   string
	pid    int
	url    string
	client *http.Client
	why    string // why the last probe was not ready
}

func (w *watcher) sample(ctx context.Context) (observation, error) {
	o := observation{at: time.Now(), started: -1, rss: -1, threads: -1, openFiles: -1, ready: -1}
	pid := w.pid
	if w.name != "" {
		var err error
		if pid, err = w.find(); err != nil {
			return o, err
		}
	}
	if pid != 0 {
		w.read(pid, &o)
	}
	if w.url != "" {
		o.ready = 0
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.url, nil)
		if err != nil {
			return o, err
		}
		resp, err := w.client.Do(req)
		if err != nil {
			w.why = err.Error()
			return o, nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		w.why = "the readiness URL answered " + resp.Status
		if resp.StatusCode/100 == 2 {
			o.ready = 1
		}
	}
	return o, nil
}

// find returns the one process whose executable is called w.name, 0 when
// there is none. argv[0] is used because it is readable for every process;
// /proc/<pid>/comm is cut at 15 characters.
func (w *watcher) find() (int, error) {
	dirs, err := os.ReadDir(w.proc)
	if err != nil {
		return 0, err
	}
	var found []int
	for _, d := range dirs {
		pid, err := strconv.Atoi(d.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(w.proc, d.Name(), "cmdline"))
		if err != nil {
			continue // ended meanwhile
		}
		argv0, _, _ := strings.Cut(string(b), "\x00")
		if argv0 != "" && filepath.Base(argv0) == w.name {
			found = append(found, pid)
		}
	}
	switch len(found) {
	case 0:
		return 0, nil
	case 1:
		return found[0], nil
	}
	return 0, fmt.Errorf("%d processes are called %s (%v): watch one with -pid", len(found), w.name, found)
}

// clockTick is USER_HZ, the unit of the start time in /proc/<pid>/stat: 100
// on every Linux architecture Go supports.
const clockTick = 100

func (w *watcher) read(pid int, o *observation) {
	dir := filepath.Join(w.proc, strconv.Itoa(pid))
	status, err := os.ReadFile(filepath.Join(dir, "status")) // #nosec G304 -- /proc
	if err != nil {
		return // not running
	}
	for line := range strings.Lines(string(status)) {
		k, v, _ := strings.Cut(line, ":")
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		switch k {
		case "VmRSS":
			if kb, err := strconv.ParseInt(f[0], 10, 64); err == nil {
				o.rss = kb * 1024
			}
		case "Threads":
			if n, err := strconv.ParseInt(f[0], 10, 64); err == nil {
				o.threads = n
			}
		}
	}
	if fds, err := os.ReadDir(filepath.Join(dir, "fd")); err == nil { // needs the same user or root
		o.openFiles = int64(len(fds))
	}
	o.started = w.startTime(dir)
}

// startTime is when the process started, in Unix seconds, or -1.
func (w *watcher) startTime(dir string) int64 {
	stat, err := os.ReadFile(filepath.Join(dir, "stat")) // #nosec G304 -- /proc
	if err != nil {
		return -1
	}
	// The second field is the name in parentheses and may hold spaces: count
	// from the last ")". starttime is field 22, the 20th after it.
	i := strings.LastIndexByte(string(stat), ')')
	f := strings.Fields(string(stat[i+1:]))
	if len(f) < 20 {
		return -1
	}
	ticks, err := strconv.ParseInt(f[19], 10, 64)
	if err != nil {
		return -1
	}
	sys, err := os.ReadFile(filepath.Join(w.proc, "stat")) // #nosec G304 -- /proc
	if err != nil {
		return -1
	}
	for line := range strings.Lines(string(sys)) {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			if boot, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return boot + ticks/clockTick
			}
		}
	}
	return -1
}

// readWatch parses a watch file, whoever wrote it.
func readWatch(path string) ([]observation, error) {
	f, err := os.Open(path) // #nosec G304 -- the file the user names
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = len(watchHeader)
	rows, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(rows) == 0 || strings.Join(rows[0], ",") != strings.Join(watchHeader, ",") {
		return nil, fmt.Errorf("%s: the first line must be %s", path, strings.Join(watchHeader, ","))
	}
	obs := make([]observation, 0, len(rows)-1)
	for i, row := range rows[1:] {
		at, err := time.Parse(time.RFC3339, row[0])
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", path, i+2, err)
		}
		var n [5]int64
		for j, v := range row[1:] {
			n[j] = -1
			if v == "" {
				continue
			}
			if n[j], err = strconv.ParseInt(v, 10, 64); err != nil {
				return nil, fmt.Errorf("%s line %d, %s: %w", path, i+2, watchHeader[j+1], err)
			}
			if n[j] < 0 {
				return nil, fmt.Errorf("%s line %d, %s: %s is negative; leave an unknown value empty", path, i+2, watchHeader[j+1], v)
			}
		}
		o := observation{at: at, started: n[0], rss: n[1], threads: n[2], openFiles: n[3], ready: -1}
		switch n[4] {
		case -1:
		case 0:
			o.ready = 0
		case 1:
			o.ready = 1
		default:
			return nil, fmt.Errorf("%s line %d, ready: %d is not 0 or 1", path, i+2, n[4])
		}
		obs = append(obs, o)
	}
	return obs, nil
}
