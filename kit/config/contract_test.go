package config

// The environment-variable contract (issue #16, docs/COMPATIBILITY.md
// section 2.2): every variable that the kit, a driver or a ready service
// reads must be listed in docs/configuration.md, in the section of whatever
// reads it, with the default the code uses; and every variable the page
// lists must still be read. The test parses the Go sources (no build, no
// network) and the Markdown tables, so adding env.String("NEW_VAR", "")
// anywhere in kit/, drivers/ or services/ without documenting it fails here.

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// envMethods are the config.Env methods whose first argument is a variable
// name, with the index of their default argument (-1: none; List takes the
// rest of its arguments).
var envMethods = map[string]int{
	"String": 1, "Required": -1, "RequiredInProd": -1, "Secret": -1,
	"OptionalSecret": -1, "Blob": -1, "OptionalBlob": -1, "Int": 1, "Bool": 1, "Duration": 1, "List": 1,
}

// scanned are the source trees under the contract, relative to the repo root.
var scanned = []string{"kit", "drivers", "services"}

// notConfig are directories whose reads are not deployment configuration.
var notConfig = map[string]string{
	"kit/testutil": "test helper: TEST_DB_SUFFIX names the database of one test run",
}

// dynamicReads are the reads whose name is built at run time, keyed by
// file and enclosing function, with the pattern configuration.md lists for
// them. A new one fails the test until it is documented and listed here.
var dynamicReads = map[string]string{
	"kit/service/service.go:Client":      "<SERVICE>_URL",
	"kit/service/service.go:Dial":        "<SERVICE>_GRPC",
	"kit/service/config.go:checkRemoved": "", // loops over the removed names, read literally below
}

// conventions are names the kit defines but leaves to the caller to read,
// with a file that must still mention them.
var conventions = map[string]string{
	"DOCUMENT_ENCRYPTION_KEY": "kit/storage/storage.go", // NewLocalStorage's encKey
	// Removed in v1 (ADR 0010): checkRemoved refuses them, so they stay listed.
	"JWT_SECRET":             "kit/service/config.go",
	"GATEWAY_SECRET":         "kit/service/config.go",
	"INTERNAL_SERVICE_TOKEN": "kit/service/config.go",
}

// sections maps a source directory to the configuration.md sections where
// its variables may be documented ("driver:<name>" is a row of the Drivers
// table whose Driver column is <name>).
func sectionsFor(dir string) []string {
	switch {
	case dir == "kit/config" || dir == "kit/service":
		return []string{"Every service", "Removed in v1"}
	case dir == "kit/auth/jwt":
		return []string{"Access tokens", "auth"}
	case strings.HasPrefix(dir, "drivers/"):
		return []string{"driver:" + strings.SplitN(strings.TrimPrefix(dir, "drivers/"), "/", 2)[0]}
	case strings.HasPrefix(dir, "services/"):
		return []string{strings.SplitN(strings.TrimPrefix(dir, "services/"), "/", 2)[0]}
	}
	return nil
}

type read struct {
	name, method, where, dir string
	def                      any // string, int64, bool, time.Duration, or nil when not a constant
}

type docRow struct {
	section string
	def     string
}

func TestEnvironmentContract(t *testing.T) {
	root := repoRoot(t)
	reads := scanReads(t, root)
	doc := parseDoc(t, filepath.Join(root, "docs", "configuration.md"))

	seen := map[string]bool{}
	for _, r := range reads {
		seen[r.name] = true
		rows, ok := doc[r.name]
		if !ok {
			t.Errorf("%s reads %s, which docs/configuration.md does not list (add a row in %v)", r.where, r.name, sectionsFor(r.dir))
			continue
		}
		allowed := sectionsFor(r.dir)
		var row *docRow
		for i := range rows {
			for _, s := range allowed {
				if rows[i].section == s {
					row = &rows[i]
				}
			}
		}
		if row == nil {
			t.Errorf("%s reads %s, but docs/configuration.md lists it only under %v, not under %v", r.where, r.name, sectionNames(rows), allowed)
			continue
		}
		if msg := compareDefault(r, row.def); msg != "" {
			t.Errorf("%s: %s: %s", r.where, r.name, msg)
		}
	}
	for name, file := range conventions {
		seen[name] = true
		b, err := os.ReadFile(filepath.Join(root, file))
		if err != nil || !strings.Contains(string(b), name) {
			t.Errorf("%s no longer mentions %s; update the conventions list and docs/configuration.md", file, name)
		}
	}
	for _, pattern := range dynamicReads {
		if pattern != "" {
			seen[pattern] = true
		}
	}
	var stale []string
	for name := range doc {
		if !seen[name] {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	for _, name := range stale {
		t.Errorf("docs/configuration.md lists %s under %v, but nothing in %v reads it", name, sectionNames(doc[name]), scanned)
	}
	if len(reads) < 40 {
		t.Fatalf("found only %d reads; the scan is broken", len(reads))
	}
}

func sectionNames(rows []docRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.section)
	}
	return out
}

// compareDefault checks a constant default in code against the Default
// column. A required read must say "required"; an empty default is not
// compared (the doc may name the default applied later, such as mymaster).
func compareDefault(r read, cell string) string {
	cell = strings.TrimSpace(cell)
	if r.method == "Required" {
		if !strings.HasPrefix(strings.ToLower(cell), "required") {
			return fmt.Sprintf("the code requires it but the Default column says %q", cell)
		}
		return ""
	}
	if r.def == nil || r.def == "" {
		return ""
	}
	got := firstCode(cell)
	switch want := r.def.(type) {
	case string:
		if got != want {
			return fmt.Sprintf("default in code %q, in docs/configuration.md %q", want, got)
		}
	case int64:
		if n, err := strconv.ParseInt(got, 10, 64); err != nil || n != want {
			return fmt.Sprintf("default in code %d, in docs/configuration.md %q", want, got)
		}
	case bool:
		if b, err := strconv.ParseBool(got); err != nil || b != want {
			return fmt.Sprintf("default in code %t, in docs/configuration.md %q", want, got)
		}
	case time.Duration:
		if d, err := time.ParseDuration(got); err != nil || d != want {
			return fmt.Sprintf("default in code %s, in docs/configuration.md %q", want, got)
		}
	}
	return ""
}

// firstCode is the first `code span` of a table cell, or "".
func firstCode(cell string) string {
	if m := regexp.MustCompile("`([^`]*)`").FindStringSubmatch(cell); m != nil {
		return m[1]
	}
	return ""
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.work")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "docs", "configuration.md")); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Skip("not in the weft repository (module cache): the contract is checked in the repo")
		}
		dir = parent
	}
}

// scanReads parses every non-test Go file under scanned and returns each
// literal variable name passed to a config.Env method or to getenv /
// os.Getenv / os.LookupEnv. Calls are matched by method name; a name must
// look like an environment variable (upper case), which leaves out
// slog.String("key", ...) and the like.
func scanReads(t *testing.T, root string) []read {
	t.Helper()
	var out []read
	upper := regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	for _, top := range scanned {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if _, skip := notConfig[rel]; skip || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			consts := packageConsts(t, filepath.Dir(path))
			dir := filepath.ToSlash(filepath.Dir(rel))
			for _, decl := range f.Decls {
				fn, _ := decl.(*ast.FuncDecl)
				fnName := ""
				if fn != nil {
					fnName = fn.Name.Name
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok || len(call.Args) == 0 {
						return true
					}
					method, defIdx, envRecv := "", -1, false
					switch fun := call.Fun.(type) {
					case *ast.SelectorExpr:
						if x, ok := fun.X.(*ast.Ident); ok && x.Name == "os" && (fun.Sel.Name == "Getenv" || fun.Sel.Name == "LookupEnv") {
							method = "Getenv"
						} else if i, ok := envMethods[fun.Sel.Name]; ok {
							method, defIdx, envRecv = fun.Sel.Name, i, isEnvReceiver(fun.X)
						}
					case *ast.Ident:
						if fun.Name == "getenv" {
							method = "Getenv"
						}
					}
					if method == "" {
						return true
					}
					where := fmt.Sprintf("%s:%d", rel, fset.Position(call.Pos()).Line)
					name, ok := constString(call.Args[0], consts)
					if !ok {
						// A non-constant name passed to an Env method is a
						// dynamic read; anything else (slog.String(key, ...))
						// is not ours, and neither is the Env implementation.
						if envRecv && dir != "kit/config" {
							if _, known := dynamicReads[rel+":"+fnName]; !known {
								t.Errorf("%s reads a variable whose name is built at run time; document it and add it to dynamicReads", where)
							}
						}
						return true
					}
					if !upper.MatchString(name) {
						return true
					}
					r := read{name: name, method: method, where: where, dir: dir}
					if defIdx > 0 && len(call.Args) > defIdx {
						r.def = constDefault(method, call.Args[defIdx:], consts)
					}
					out = append(out, r)
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// isEnvReceiver: the receiver of an Env method call as the code base writes
// it, env.X(...) or s.Env.X(...). Literal upper-case names are matched on
// any receiver; this only decides which non-literal names count as dynamic
// reads (and keeps slog.String(a.Key, ...) or rand.Int(...) out).
func isEnvReceiver(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == "env"
	case *ast.SelectorExpr:
		return x.Sel.Name == "Env"
	}
	return false
}

// packageConsts collects the string constants of the package in dir.
func packageConsts(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			g, ok := decl.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, spec := range g.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i < len(vs.Values) {
						if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if s, err := strconv.Unquote(lit.Value); err == nil {
								out[n.Name] = s
							}
						}
					}
				}
			}
		}
	}
	return out
}

func constString(e ast.Expr, consts map[string]string) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			s, err := strconv.Unquote(x.Value)
			return s, err == nil
		}
	case *ast.Ident:
		s, ok := consts[x.Name]
		return s, ok
	}
	return "", false
}

// constDefault evaluates a default argument when it is a constant: a string
// (or string constant), an integer, true/false, a product of integers and
// time units, or List's variadic strings joined with commas. Anything else
// is nil and not compared.
func constDefault(method string, args []ast.Expr, consts map[string]string) any {
	switch method {
	case "List":
		var parts []string
		for _, a := range args {
			s, ok := constString(a, consts)
			if !ok {
				return nil
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, ",")
	case "Duration":
		if d, ok := durationOf(args[0]); ok {
			return d
		}
		return nil
	case "Int":
		if lit, ok := args[0].(*ast.BasicLit); ok && lit.Kind == token.INT {
			n, err := strconv.ParseInt(lit.Value, 0, 64)
			if err == nil {
				return n
			}
		}
		return nil
	case "Bool":
		if id, ok := args[0].(*ast.Ident); ok && (id.Name == "true" || id.Name == "false") {
			return id.Name == "true"
		}
		return nil
	}
	if s, ok := constString(args[0], consts); ok {
		return s
	}
	return nil
}

func durationOf(e ast.Expr) (time.Duration, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind == token.INT {
			n, err := strconv.ParseInt(x.Value, 0, 64)
			return time.Duration(n), err == nil
		}
	case *ast.SelectorExpr:
		units := map[string]time.Duration{"Nanosecond": time.Nanosecond, "Microsecond": time.Microsecond,
			"Millisecond": time.Millisecond, "Second": time.Second, "Minute": time.Minute, "Hour": time.Hour}
		if id, ok := x.X.(*ast.Ident); ok && id.Name == "time" {
			d, ok := units[x.Sel.Name]
			return d, ok
		}
	case *ast.BinaryExpr:
		if x.Op == token.MUL {
			a, ok1 := durationOf(x.X)
			b, ok2 := durationOf(x.Y)
			return a * b, ok1 && ok2
		}
	case *ast.ParenExpr:
		return durationOf(x.X)
	}
	return 0, false
}

// parseDoc reads the tables of configuration.md: for each row, the
// variables named in its Variable column (every `NAME` code span), the
// section (the nearest heading, or "driver:<name>" in the Drivers table)
// and the Default column ("" when the table has none).
func parseDoc(t *testing.T, path string) map[string][]docRow {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string][]docRow{}
	nameRe := regexp.MustCompile("`([A-Z<][A-Z0-9_<>]*)`")
	var section string
	var header []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(line, "#"):
			section = strings.TrimSpace(strings.TrimLeft(line, "#"))
			section = strings.Trim(section, "`")
			header = nil
		case strings.HasPrefix(line, "|"):
			cells := splitRow(line)
			if header == nil {
				header = cells
				continue
			}
			if strings.HasPrefix(cells[0], "---") || strings.HasPrefix(cells[0], ":-") {
				continue
			}
			col := func(name string) string {
				for i, h := range header {
					if strings.EqualFold(h, name) && i < len(cells) {
						return cells[i]
					}
				}
				return ""
			}
			sec := section
			if d := col("Driver"); d != "" {
				sec = "driver:" + d
			}
			for _, m := range nameRe.FindAllStringSubmatch(col("Variable"), -1) {
				out[m[1]] = append(out[m[1]], docRow{section: sec, def: col("Default")})
			}
		default:
			header = nil
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// splitRow splits a Markdown table row on unescaped pipes.
func splitRow(line string) []string {
	line = strings.TrimSuffix(strings.TrimPrefix(line, "|"), "|")
	var cells []string
	var cur strings.Builder
	for i := 0; i < len(line); i++ {
		if line[i] == '\\' && i+1 < len(line) && line[i+1] == '|' {
			cur.WriteByte('|')
			i++
			continue
		}
		if line[i] == '|' {
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(line[i])
	}
	return append(cells, strings.TrimSpace(cur.String()))
}
