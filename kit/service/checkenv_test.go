package service

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/kv"
)

// TestReportCheckEnv pins the -check-env output documented in
// docs/configuration.md: "check-env: ok" on stdout and exit 0, or one
// "check-env: <problem>" line per problem on stderr and exit 1.
func TestReportCheckEnv(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := reportCheckEnv(&out, &errOut, nil); code != 0 || out.String() != "check-env: ok\n" || errOut.Len() != 0 {
		t.Fatalf("ok: code %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
	out.Reset()
	err := errors.Join(errors.New("config: A is required"), errors.Join(errors.New("config: B must be an integer"), errors.New("redis: C")))
	code := reportCheckEnv(&out, &errOut, err)
	want := "check-env: config: A is required\ncheck-env: config: B must be an integer\ncheck-env: redis: C\n"
	if code != 1 || out.Len() != 0 || errOut.String() != want {
		t.Fatalf("invalid: code %d, stdout %q, stderr %q, want stderr %q", code, out.String(), errOut.String(), want)
	}
}

// TestCheckEnvExitCodes runs Main with -check-env in a child process (Main
// exits) and checks the documented exit codes and that every problem in a
// bad environment is listed, not only the first.
func TestCheckEnvExitCodes(t *testing.T) {
	if os.Getenv("WEFT_CHECK_ENV_CODES_CHILD") == "1" {
		var events []string
		drivers := []Driver{
			&fakeDriver{name: "db", required: true, events: &events, caps: Capabilities{KV: kv.NewMemory(kv.MemoryOptions{})}},
			&fakeDriver{name: "events", events: &events, caps: Capabilities{Bus: bus.NewMemory()}},
		}
		os.Args = append([]string{"orders"}, strings.Fields(os.Getenv("WEFT_CHECK_ENV_ARGS"))...)
		Main("orders", nil, With(drivers...))
		return
	}
	run := func(env map[string]string, args string) (stdout, stderr string, code int) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCheckEnvExitCodes$")
		cmd.Env = []string{"WEFT_CHECK_ENV_CODES_CHILD=1", "WEFT_CHECK_ENV_ARGS=" + args, "PATH=" + os.Getenv("PATH")}
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		var o, e bytes.Buffer
		cmd.Stdout, cmd.Stderr = &o, &e
		err := cmd.Run()
		var exit *exec.ExitError
		switch {
		case err == nil:
			return o.String(), e.String(), 0
		case errors.As(err, &exit):
			return o.String(), e.String(), exit.ExitCode()
		default:
			t.Fatal(err)
			return "", "", -1
		}
	}
	good := prodEnv(t)
	good["FAKE_DB_URL"] = "x"

	t.Run("0 and check-env: ok when valid", func(t *testing.T) {
		stdout, stderr, code := run(good, "-check-env")
		if code != 0 || !strings.HasSuffix(stdout, "check-env: ok\n") {
			t.Fatalf("code %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	})
	t.Run("1 and every problem listed when invalid", func(t *testing.T) {
		env := map[string]string{}
		for k, v := range good {
			env[k] = v
		}
		delete(env, "FAKE_DB_URL")
		env["HTTP_READ_TIMEOUT"] = "soon"
		env["SHUTDOWN_TIMEOUT"] = "later"
		env["JWT_SECRET"] = "0123456789abcdef0123456789abcdef"
		stdout, stderr, code := run(env, "-check-env")
		if code != 1 || strings.Contains(stdout, "check-env:") {
			t.Fatalf("code %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		var lines []string
		for _, l := range strings.Split(stderr, "\n") {
			if strings.HasPrefix(l, "check-env: ") {
				lines = append(lines, l)
			}
		}
		for _, want := range []string{"HTTP_READ_TIMEOUT", "SHUTDOWN_TIMEOUT", "JWT_SECRET"} {
			found := false
			for _, l := range lines {
				found = found || strings.Contains(l, want)
			}
			if !found {
				t.Errorf("no check-env line names %s; stderr:\n%s", want, stderr)
			}
		}
		if strings.Contains(stderr, "0123456789abcdef") {
			t.Error("a secret value reached the output")
		}
	})
	t.Run("2 on a bad command line", func(t *testing.T) {
		_, stderr, code := run(good, "-check-env -no-such-flag")
		if code != 2 {
			t.Fatalf("code %d, want 2; stderr %q", code, stderr)
		}
	})
}
