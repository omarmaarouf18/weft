package openapi

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestOperations(t *testing.T) {
	spec := `openapi: 3.0.3
info:
  title: x
paths:
  # comment
  /a:
    get:
      summary: list
      responses:
        '401':
          description: no
        '200':
          description: ok
    post:
      responses:
        "201":
          description: made
  /a/{id}:
    delete:
      description: |
        responses:
          '999':
      responses:
        204:
          description: gone
components:
  schemas:
    S:
      type: object
`
	file := filepath.Join(t.TempDir(), "openapi.yaml")
	if err := os.WriteFile(file, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	ops, err := Operations(file)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range ops {
		got = append(got, o.Key())
	}
	want := []string{"GET /a", "POST /a", "DELETE /a/{id}"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("operations = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(ops[0].Statuses, []string{"200", "401"}) {
		t.Fatalf("statuses of GET /a = %v", ops[0].Statuses)
	}
	if !reflect.DeepEqual(ops[2].Statuses, []string{"204"}) {
		t.Fatalf("statuses of DELETE /a/{id} = %v (a nested 'responses:' in a description must not count)", ops[2].Statuses)
	}
}

func TestNoOperationsIsAnError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "openapi.yaml")
	_ = os.WriteFile(file, []byte("openapi: 3.0.3\npaths:\n"), 0o600)
	if _, err := Operations(file); err == nil {
		t.Fatal("a spec without operations must be an error")
	}
}
