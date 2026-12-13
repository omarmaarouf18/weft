// Package openapi reads the operations of a service's openapi.yaml for contract
// tests, without a YAML library: it understands only the layout the weft
// specs use. Under a top-level "paths:", a path is a line indented by two
// spaces and ending in ":", a method is indented by four, "responses:" by six
// and each status code by eight, quoted or not. Everything else is ignored, so
// descriptions and schemas can be written freely.
package openapi

import (
	"bufio"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Operation is one method on one path with the status codes it documents.
type Operation struct {
	Method   string   // upper case: GET, POST, ...
	Path     string   // as written, with {param} placeholders
	Statuses []string // as written, sorted, for example "200"
}

// Key is "METHOD path", the form the contract tests print.
func (o Operation) Key() string { return o.Method + " " + o.Path }

var methods = map[string]bool{"get": true, "post": true, "put": true, "patch": true, "delete": true, "head": true, "options": true}

// Operations parses the spec in file.
func Operations(file string) ([]Operation, error) {
	// #nosec G304 -- contract tests pass a fixed path to their own openapi.yaml
	f, err := os.Open(file) //nolint:gosec // see above
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var (
		ops      []Operation
		inPaths  bool
		path     string
		cur      *Operation
		inResp   bool
		lineNo   int
		sc       = bufio.NewScanner(f)
		flushCur = func() {
			if cur != nil {
				sort.Strings(cur.Statuses)
				ops = append(ops, *cur)
				cur = nil
			}
		}
	)
	for sc.Scan() {
		lineNo++
		line := strings.TrimRight(sc.Text(), " \t")
		trimmed := strings.TrimLeft(line, " ")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(trimmed)
		if indent == 0 {
			flushCur()
			inPaths = trimmed == "paths:"
			continue
		}
		if !inPaths {
			continue
		}
		switch {
		case indent == 2 && strings.HasSuffix(trimmed, ":"):
			flushCur()
			path = strings.Trim(strings.TrimSuffix(trimmed, ":"), `'"`)
			if !strings.HasPrefix(path, "/") {
				return nil, fmt.Errorf("%s:%d: path %q does not start with /", file, lineNo, path)
			}
			inResp = false
		case indent == 4 && strings.HasSuffix(trimmed, ":") && methods[strings.TrimSuffix(trimmed, ":")]:
			flushCur()
			cur = &Operation{Method: strings.ToUpper(strings.TrimSuffix(trimmed, ":")), Path: path}
			inResp = false
		case indent == 6 && cur != nil:
			inResp = trimmed == "responses:"
		case indent == 8 && inResp && cur != nil && strings.HasSuffix(trimmed, ":"):
			cur.Statuses = append(cur.Statuses, strings.Trim(strings.TrimSuffix(trimmed, ":"), `'"`))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	flushCur()
	if len(ops) == 0 {
		return nil, fmt.Errorf("%s: no operations found under paths:", file)
	}
	return ops, nil
}
