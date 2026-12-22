package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewService(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.26.0\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "kit"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "kit", "go.mod"), []byte("module github.com/omarmaarouf18/weft/kit\n\ngo 1.26.0\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "deploy"), 0o755)
	compose := "services:\n  gateway:\n    environment:\n      ROUTES: /auth/=http://auth:8080\n\n  # weft:services\n\nvolumes:\n"
	_ = os.WriteFile(filepath.Join(root, "deploy", "docker-compose.yml"), []byte(compose), 0o644)

	var out bytes.Buffer
	if err := run([]string{"new", "service", "billing-api"}, root, &out); err != nil {
		t.Fatal(err)
	}
	main, _ := os.ReadFile(filepath.Join(root, "services", "billing-api", "main.go"))
	if !strings.Contains(string(main), `service.Main("billing-api"`) || !strings.Contains(string(main), `"billing-api.events"`) {
		t.Fatalf("main.go:\n%s", main)
	}
	c, _ := os.ReadFile(filepath.Join(root, "deploy", "docker-compose.yml"))
	if !strings.Contains(string(c), "  billing-api:\n") || !strings.Contains(string(c), "/billing-api/=http://billing-api:8080") || !strings.Contains(string(c), "# weft:services") {
		t.Fatalf("compose:\n%s", c)
	}
	if err := run([]string{"new", "service", "billing-api"}, root, &out); err == nil {
		t.Fatal("existing service must be refused")
	}
	for _, bad := range []string{"Billing", "a", "auth", "x--y", "1abc", "bad_name"} {
		if err := run([]string{"new", "service", bad}, root, &out); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	// Inside the repository the service joins the workspace, so the flags
	// for a standalone module make no sense there.
	if err := run([]string{"new", "service", "other-api", "--weft-version", "v1.0.0"}, root, &out); err == nil {
		t.Fatal("--weft-version inside the repository must be refused")
	}
}

func TestNewStandaloneService(t *testing.T) {
	root := t.TempDir()
	var out bytes.Buffer
	if err := runWith([]string{"new", "service", "billing-api", "--module", "example.com/acme/billing-api"}, root, &out, "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "billing-api")
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"module example.com/acme/billing-api\n",
		"\tgithub.com/omarmaarouf18/weft/kit v1.2.3\n",
		"\tgithub.com/omarmaarouf18/weft/drivers/mongo v1.2.3\n",
		"\tgithub.com/omarmaarouf18/weft/drivers/redis v1.2.3\n",
	} {
		if !strings.Contains(string(mod), want) {
			t.Errorf("go.mod lacks %q:\n%s", want, mod)
		}
	}
	if strings.Contains(string(mod), "replace") {
		t.Errorf("a standalone service must not point back into a checkout:\n%s", mod)
	}
	main, _ := os.ReadFile(filepath.Join(dir, "main.go"))
	if !strings.Contains(string(main), `service.Main("billing-api"`) {
		t.Fatalf("main.go:\n%s", main)
	}
	if _, err := os.Stat(filepath.Join(dir, "main_test.go")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "deploy")); err == nil {
		t.Error("a standalone service must not touch compose")
	}
	if !strings.Contains(out.String(), "go mod tidy") {
		t.Errorf("output does not say what to run next:\n%s", out.String())
	}

	// Without --module the module path is the name.
	if err := runWith([]string{"new", "service", "ledger"}, root, &out, "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	if mod, _ := os.ReadFile(filepath.Join(root, "ledger", "go.mod")); !strings.HasPrefix(string(mod), "module ledger\n") {
		t.Fatalf("go.mod:\n%s", mod)
	}
	// --weft-version wins over the build version, also as --flag=value.
	if err := runWith([]string{"new", "service", "pinned", "--weft-version=v1.0.0-rc.1"}, root, &out, "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	if mod, _ := os.ReadFile(filepath.Join(root, "pinned", "go.mod")); !strings.Contains(string(mod), "/kit v1.0.0-rc.1\n") {
		t.Fatalf("go.mod:\n%s", mod)
	}

	for name, args := range map[string][]string{
		"existing directory":   {"new", "service", "billing-api"},
		"bad version":          {"new", "service", "x-api", "--weft-version", "latest"},
		"bad module":           {"new", "service", "y-api", "--module", "../escape"},
		"unknown flag":         {"new", "service", "z-api", "--force"},
		"flag without a value": {"new", "service", "w-api", "--module"},
	} {
		if err := runWith(args, root, &out, "v1.2.3"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "escape")); err == nil {
		t.Error("a bad module path created something")
	}
}

func TestDevelBuildNeedsAVersion(t *testing.T) {
	root := t.TempDir()
	var out bytes.Buffer
	err := runWith([]string{"new", "service", "billing-api"}, root, &out, "(devel)")
	if err == nil || !strings.Contains(err.Error(), "--weft-version") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "billing-api")); err == nil {
		t.Fatal("a development build without --weft-version wrote files")
	}
	if err := runWith([]string{"new", "service", "billing-api", "--weft-version", "v1.0.0"}, root, &out, "(devel)"); err != nil {
		t.Fatal(err)
	}
}

func TestVersion(t *testing.T) {
	for _, arg := range []string{"version", "--version", "-version"} {
		var out bytes.Buffer
		if err := runWith([]string{arg}, ".", &out, "v1.2.3"); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out.String(), "weft v1.2.3\n") || !strings.Contains(out.String(), "kit v1.2.3") {
			t.Fatalf("%s:\n%s", arg, out.String())
		}
	}
	var out bytes.Buffer
	_ = runWith([]string{"version"}, ".", &out, "(devel)")
	if !strings.Contains(out.String(), "--weft-version") {
		t.Fatalf("a development build must say how to pick a version:\n%s", out.String())
	}
}

func TestKeysAndSecret(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"keys", "k1"}, ".", &out); err != nil {
		t.Fatal(err)
	}
	var seedB64, pubB64 string
	for _, line := range strings.Split(out.String(), "\n") {
		if v, ok := strings.CutPrefix(line, "JWT_SIGNING_KEYS=k1:"); ok {
			seedB64 = v
		}
		if v, ok := strings.CutPrefix(line, "JWT_PUBLIC_KEYS=k1:"); ok {
			pubB64 = v
		}
	}
	seed, err1 := base64.StdEncoding.DecodeString(seedB64)
	pub, err2 := base64.StdEncoding.DecodeString(pubB64)
	if err1 != nil || err2 != nil || len(seed) != ed25519.SeedSize {
		t.Fatalf("output:\n%s", out.String())
	}
	if !bytes.Equal(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey), pub) {
		t.Fatal("the public key does not match the signing key")
	}
	if err := run([]string{"keys", "bad id"}, ".", &out); err == nil {
		t.Fatal("invalid kid accepted")
	}
	out.Reset()
	if err := run([]string{"secret"}, ".", &out); err != nil || len(strings.TrimSpace(out.String())) != 64 {
		t.Fatalf("secret = %q, %v", out.String(), err)
	}
}
