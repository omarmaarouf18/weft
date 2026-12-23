// Command weft is the weft command line: it scaffolds new services.
//
//	weft new service <name> [--module <path>] [--weft-version <vX.Y.Z>]
//	                          outside the weft repository: create ./<name>, a module of its own
//	                          that requires released kit and driver versions; inside it (the
//	                          directory with go.work): create services/<name> and wire it into
//	                          compose and the gateway
//	weft keys [kid]           print a new Ed25519 token key: JWT_SIGNING_KEYS (auth) and JWT_PUBLIC_KEYS
//	weft secret               print a random 32-byte secret (OTP_KEY, other secrets, ...)
//	weft version              print this weft's version and the kit and driver versions it generates against
//	weft dlq list <topic>     print a topic's dead letters (Redis bus; REDIS_URI as the services use it)
//	weft dlq replay <topic> (--id <id>... | --all)
//	                          publish dead letters to the topic again and remove them from the dead letters
//	weft trial smoke|run|compare|watch|report
//	                          measure a service before and after it moves to weft (docs/OUTSIDE_TRIAL.md);
//	                          local files only, nothing is sent anywhere
//
// Install a release with
//
//	go install github.com/omarmaarouf18/weft/tools/weft@vX.Y.Z
//
// kit, the drivers and weft are tagged together, so a weft built from tag
// vX.Y.Z generates services that require kit and drivers at vX.Y.Z.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"text/template"
	"time"

	"github.com/omarmaarouf18/weft/tools/weft/internal/trial"
)

//go:embed templates/*.tmpl
var templates embed.FS

// repoModule is the module path prefix of kit and the drivers.
const repoModule = "github.com/omarmaarouf18/weft"

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}[a-z0-9]$`)

// versionRe accepts a release (v1.2.3), a pre-release (v1.0.0-rc.1) and a
// pseudo-version (v0.0.0-20261213110000-abcdef123456).
var versionRe = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// moduleRe is a conservative module path: letters, digits and ._~-/, no "..".
var moduleRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]*(/[A-Za-z0-9._~-]+)*$`)

// reserved names collide with the base services or with Go tooling.
var reserved = map[string]bool{"gateway": true, "auth": true, "notification": true, "internal": true, "vendor": true, "testdata": true}

func main() {
	if err := run(os.Args[1:], ".", os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "weft:", err)
		os.Exit(1)
	}
}

// buildVersion is the module version this binary was built from: the tag
// for `go install ...@vX.Y.Z`, "(devel)" for go run or go build in a
// checkout.
func buildVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}

const usage = "usage: weft new service <name> [--module <path>] [--weft-version <vX.Y.Z>] | weft keys [kid] | weft secret | weft version | weft dlq list|replay <topic> ... | weft trial smoke|run|compare|watch|report ..."

func run(args []string, root string, out io.Writer) error {
	return runWith(args, root, out, buildVersion())
}

// runWith is run with the build version passed in (tests).
func runWith(args []string, root string, out io.Writer, version string) error {
	switch {
	case len(args) >= 3 && args[0] == "new" && args[1] == "service":
		opts, err := parseNewFlags(args[3:])
		if err != nil {
			return err
		}
		return newService(root, args[2], opts, version, out)
	case len(args) >= 1 && len(args) <= 2 && args[0] == "keys":
		kid := "k" + time.Now().UTC().Format("20060102")
		if len(args) == 2 {
			kid = args[1]
		}
		return printKeys(kid, out)
	case len(args) == 1 && args[0] == "secret":
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, hex.EncodeToString(b))
		return err
	case len(args) == 1 && (args[0] == "version" || args[0] == "--version" || args[0] == "-version"):
		return printVersion(version, out)
	case len(args) >= 1 && args[0] == "dlq":
		return runDLQ(context.Background(), args[1:], os.Getenv, out)
	case len(args) >= 1 && args[0] == "trial":
		// A watch runs for weeks: stop it cleanly on Ctrl-C and on shutdown.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err := trial.Run(ctx, args[1:], out)
		if errors.Is(err, flag.ErrHelp) {
			return nil // -h printed the flags
		}
		return err
	}
	return errors.New(usage)
}

// printVersion prints the weft version and what weft new service requires.
func printVersion(version string, out io.Writer) error {
	gen := version
	if !versionRe.MatchString(version) {
		gen = "none (development build: pass --weft-version to weft new service)"
	}
	_, err := fmt.Fprintf(out, "weft %s\ngenerates services against: kit %s, drivers/mongo %s, drivers/redis %s\nbuilt with %s\n",
		version, gen, gen, gen, runtime.Version())
	return err
}

// newOptions are the flags of weft new service.
type newOptions struct {
	module  string // module path of a standalone service (default: its name)
	version string // kit and driver version to require (default: this weft's)
}

func parseNewFlags(args []string) (newOptions, error) {
	var o newOptions
	for i := 0; i < len(args); i++ {
		name, val, hasVal := strings.Cut(strings.TrimLeft(args[i], "-"), "=")
		if !strings.HasPrefix(args[i], "-") {
			return o, errors.New(usage)
		}
		if !hasVal {
			if i+1 >= len(args) {
				return o, fmt.Errorf("--%s needs a value", name)
			}
			i++
			val = args[i]
		}
		switch name {
		case "module":
			o.module = val
		case "weft-version":
			o.version = val
		default:
			return o, fmt.Errorf("unknown flag --%s; %s", name, usage)
		}
	}
	return o, nil
}

// Data feeds the templates.
type Data struct {
	Name   string // orders-api
	Ident  string // ordersApi
	Title  string // OrdersApi
	Topic  string // orders-api.events
	Module string
}

// inWeftRepo reports whether root is the weft repository itself (go.work
// next to the kit module), where new services join the workspace.
func inWeftRepo(dir *os.Root) bool {
	if _, err := dir.Stat("go.work"); err != nil {
		return false
	}
	b, err := dir.ReadFile(filepath.Join("kit", "go.mod"))
	return err == nil && strings.HasPrefix(string(b), "module "+repoModule+"/kit\n")
}

func newService(root, name string, opts newOptions, version string, out io.Writer) error {
	if !nameRe.MatchString(name) || strings.Contains(name, "--") {
		return fmt.Errorf("invalid name %q: use 3-32 lowercase letters, digits and single dashes, starting with a letter", name)
	}
	if reserved[name] {
		return fmt.Errorf("%q is reserved", name)
	}
	// All file access goes through an os.Root opened on the working
	// directory, so nothing can be read or written outside it whatever a
	// name or a symlink inside says.
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	if inWeftRepo(dir) {
		if opts.module != "" || opts.version != "" {
			return errors.New("--module and --weft-version are for a service outside the weft repository; here the service joins the workspace")
		}
		return newRepoService(dir, name, out)
	}
	return newStandaloneService(dir, name, opts, version, out)
}

// render executes the templates for d and gofmt-s the result.
func render(d Data) (map[string][]byte, error) {
	files := map[string]string{"main.go": "main.go.tmpl", "main_test.go": "main_test.go.tmpl"}
	rendered := map[string][]byte{}
	for dst, src := range files {
		t, err := template.ParseFS(templates, "templates/"+src)
		if err != nil {
			return nil, err
		}
		var b bytes.Buffer
		if err := t.Execute(&b, d); err != nil {
			return nil, err
		}
		formatted, err := format.Source(b.Bytes())
		if err != nil {
			return nil, fmt.Errorf("generated %s is not valid Go: %w", dst, err)
		}
		rendered[dst] = formatted
	}
	return rendered, nil
}

func writeAll(dir *os.Root, rel string, files map[string][]byte) error {
	if err := dir.MkdirAll(rel, 0o750); err != nil {
		return err
	}
	for dst, b := range files {
		// Source files are meant to be read by other tools and users.
		if err := dir.WriteFile(filepath.Join(rel, dst), b, 0o644); err != nil { // #nosec G306 -- Go source the user asked for
			return err
		}
	}
	return nil
}

// newStandaloneService creates ./<name> as a module of its own that
// requires kit and the two drivers the template uses at one released
// version: no replace directive and no path back into a weft checkout.
func newStandaloneService(dir *os.Root, name string, opts newOptions, version string, out io.Writer) error {
	v := opts.version
	if v == "" {
		v = version
	}
	if !versionRe.MatchString(v) {
		return fmt.Errorf("this weft is a development build (%s), so it does not know which kit version to require: pass --weft-version vX.Y.Z, or install a release with go install %s/tools/weft@vX.Y.Z", version, repoModule)
	}
	module := opts.module
	if module == "" {
		module = name
	}
	if !moduleRe.MatchString(module) || strings.Contains(module, "..") {
		return fmt.Errorf("invalid module path %q", module)
	}
	if _, err := dir.Stat(name); err == nil {
		return fmt.Errorf("%s already exists", name)
	}
	d := Data{Name: name, Ident: ident(name, false), Title: ident(name, true), Topic: name + ".events", Module: module}
	files, err := render(d)
	if err != nil {
		return err
	}
	files["go.mod"] = []byte(goMod(module, v))
	if err := writeAll(dir, name, files); err != nil {
		return err
	}
	fmt.Fprintf(out, "created %s/go.mod, main.go and main_test.go (kit and drivers %s)\n", name, v)
	fmt.Fprintf(out, "\nnext:\n  cd %s\n  go mod tidy\n  go test ./...\n", name)
	return nil
}

// goMod is the go.mod of a standalone service. go mod tidy adds the
// indirect requirements and go.sum; the go line is the language version of
// the toolchain that built weft (at least the kit's floor).
func goMod(module, version string) string {
	goLine := strings.TrimPrefix(runtime.Version(), "go")
	if parts := strings.SplitN(goLine, ".", 3); len(parts) >= 2 {
		goLine = parts[0] + "." + strings.TrimRightFunc(parts[1], func(r rune) bool { return r < '0' || r > '9' }) + ".0"
	}
	return fmt.Sprintf("module %s\n\ngo %s\n\nrequire (\n\t%s/drivers/mongo %s\n\t%s/drivers/redis %s\n\t%s/kit %s\n)\n",
		module, goLine, repoModule, version, repoModule, version, repoModule, version)
}

// newRepoService creates services/<name> inside the weft repository and
// wires it into compose and the gateway.
func newRepoService(repo *os.Root, name string, out io.Writer) error {
	rel := filepath.Join("services", name)
	if _, err := repo.Stat(rel); err == nil {
		return fmt.Errorf("%s already exists", rel)
	}
	d := Data{Name: name, Ident: ident(name, false), Title: ident(name, true), Topic: name + ".events", Module: repoModule + "/services"}
	rendered, err := render(d)
	if err != nil {
		return err
	}
	if err := writeAll(repo, rel, rendered); err != nil {
		return err
	}
	fmt.Fprintf(out, "created %s/main.go and main_test.go\n", rel)

	if err := wireCompose(repo, filepath.Join("deploy", "docker-compose.yml"), d); err != nil {
		fmt.Fprintf(out, "compose not updated (%v); add the service by hand\n", err)
	} else {
		fmt.Fprintf(out, "added %s to deploy/docker-compose.yml and the gateway route /%s/\n", name, name)
	}
	fmt.Fprintf(out, "\nnext:\n  go test ./services/%s/...\n  docker compose -f deploy/docker-compose.yml --env-file deploy/.env up --build %s\n", name, name)
	return nil
}

// wireCompose inserts the service block at the "# weft:services" marker
// and appends a gateway route.
func wireCompose(repo *os.Root, path string, d Data) error {
	b, err := repo.ReadFile(path)
	if err != nil {
		return err
	}
	s := string(b)
	const marker = "  # weft:services"
	if !strings.Contains(s, marker) {
		return errors.New("marker '# weft:services' not found")
	}
	if strings.Contains(s, "\n  "+d.Name+":\n") {
		return errors.New("service already in compose")
	}
	block := fmt.Sprintf("  %s:\n    <<: *service\n    build: { context: .., args: { PKG: services/%s } }\n\n%s", d.Name, d.Name, marker)
	s = strings.Replace(s, marker, block, 1)
	routeRe := regexp.MustCompile(`(?m)^(\s+ROUTES:\s*)(.*)$`)
	if routeRe.MatchString(s) {
		s = routeRe.ReplaceAllString(s, fmt.Sprintf("${1}${2},/%s/=http://%s:8080", d.Name, d.Name))
	}
	return repo.WriteFile(path, []byte(s), 0o644) // #nosec G306 -- compose file in the repository
}

func ident(name string, upper bool) string {
	parts := strings.Split(name, "-")
	for i, p := range parts {
		if i == 0 && !upper {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, "")
}

var kidRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// printKeys prints a new Ed25519 key in the formats jwt.ParseSigningKeys and
// jwt.ParsePublicKeys read.
func printKeys(kid string, out io.Writer) error {
	if !kidRe.MatchString(kid) {
		return fmt.Errorf("invalid key id %q: 1-64 letters, digits, . _ -", kid)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, `# auth only (secret). To rotate, put the new key first and keep the old
# one after it until the longest token has expired, then drop it.
JWT_SIGNING_KEYS=%s:%s

# services that verify tokens without fetching auth's JWKS (public):
JWT_PUBLIC_KEYS=%s:%s
`, kid, base64.StdEncoding.EncodeToString(priv.Seed()), kid, base64.StdEncoding.EncodeToString(pub))
	return err
}
