package trial

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func slowServer(t *testing.T, d time.Duration) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { time.Sleep(d) }))
	t.Cleanup(srv.Close)
	return srv.URL
}

// fakeProc writes a /proc with the given processes (pid to argv[0]).
func fakeProc(t *testing.T, procs map[int]string) string {
	t.Helper()
	root := t.TempDir()
	put := func(name, text string) {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("stat", "cpu 1 2 3\nbtime 1700000000\nprocesses 5\n")
	for pid, argv0 := range procs {
		d := fmt.Sprint(pid)
		put(d+"/cmdline", argv0+"\x00-flag\x00")
		put(d+"/status", "Name:\tx\nVmRSS:\t   2048 kB\nThreads:\t7\n")
		// The name holds a space and a parenthesis on purpose.
		put(d+"/stat", d+" (a) b) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 7 0 12300 0 0\n")
		put(d+"/fd/0", "")
		put(d+"/fd/1", "")
	}
	return root
}

func TestSampleReadsTheProcess(t *testing.T) {
	w := watcher{proc: fakeProc(t, map[int]string{10: "/srv/billing", 11: "/bin/other"}), name: "billing"}
	o, err := w.sample(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if o.rss != 2048*1024 || o.threads != 7 || o.openFiles != 2 || o.started != 1700000123 || o.ready != -1 {
		t.Fatalf("got %+v", o)
	}
	w.name = "gone"
	if o, err = w.sample(t.Context()); err != nil || o.rss != -1 || o.started != -1 {
		t.Fatalf("a stopped service is a sample without memory, got %+v %v", o, err)
	}
	w = watcher{proc: fakeProc(t, map[int]string{10: "/srv/billing", 11: "./billing"}), name: "billing"}
	if _, err = w.sample(t.Context()); err == nil {
		t.Fatal("two processes of one name must be an error, not a guess")
	}
}

func TestWatchFileRoundTripsAndContinues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.csv")
	at := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	want := []observation{{at, 100, 2048, 7, -1, 1}, {at.Add(time.Minute), -1, -1, -1, -1, 0}}
	for _, o := range want {
		if err := appendRow(path, o); err != nil {
			t.Fatal(err)
		}
	}
	got, err := readWatch(path)
	if err != nil || len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v %v", got, err)
	}
	if err := os.WriteFile(path, []byte("time,memory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readWatch(path); err == nil {
		t.Fatal("a file of another shape must be refused")
	}
}

func TestWatchOnceOnARealProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("watch reads /proc")
	}
	path := filepath.Join(t.TempDir(), "w.csv")
	args := []string{"watch", "-pid", fmt.Sprint(os.Getpid()), "-url", slowServer(t, 0), "-out", path, "-once"}
	if err := Run(context.Background(), args, new(bytes.Buffer)); err != nil {
		t.Fatal(err)
	}
	got, err := readWatch(path)
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v %v", got, err)
	}
	if o := got[0]; o.rss < 1<<20 || o.openFiles < 1 || o.ready != 1 || time.Since(time.Unix(o.started, 0)) > time.Hour {
		t.Fatalf("implausible sample %+v", o)
	}
}

func TestTLSTarget(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	sc := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(sc, []byte(`{"name":"s","requests":[{"path":"/x?token=hidden"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Run(t.Context(), []string{"smoke", "-url", srv.URL, "-scenario", sc}, &out); err == nil {
		t.Fatal("an unknown CA must be refused without -ca or -insecure")
	}
	if strings.Contains(out.String(), "hidden") {
		t.Fatalf("the query was printed:\n%s", out.String())
	}
	if _, err := (&target{cert: "a.pem"}).client(time.Second); err == nil {
		t.Fatal("-cert without -key must be an error")
	}
}

func TestWatchRefusesToStartOnAWrongReadinessURL(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("watch reads /proc")
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "w.csv")
	var out bytes.Buffer
	err := Run(t.Context(), []string{"watch", "-pid", fmt.Sprint(os.Getpid()), "-url", srv.URL, "-out", path}, &out)
	if err == nil || !strings.Contains(out.String(), "404") {
		t.Fatalf("a month of false downtime would follow: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("the failed start must not leave a sample behind")
	}
}

func TestReadWatchChecksValues(t *testing.T) {
	for values, ok := range map[string]bool{
		"1700000000,1024,7,3,1": true,
		"1700000000,1024,7,3,0": true,
		",,,,":                  true,
		"1700000000,1024,7,3,2": false,
		// 1<<32 is 0 when cut to 32 bits.
		"1700000000,1024,7,3,4294967296": false,
		"1700000000,-1024,7,3,1":         false,
		"1700000000,many,7,3,1":          false,
	} {
		path := filepath.Join(t.TempDir(), "watch.csv")
		text := strings.Join(watchHeader, ",") + "\n2026-01-01T00:00:00Z," + values + "\n"
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readWatch(path); (err == nil) != ok {
			t.Errorf("%q: error %v, want accepted %v", values, err, ok)
		}
	}
}
