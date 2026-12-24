package mongo_test

import (
	"context"
	"os"
	"strings"
	"testing"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func newService(env map[string]string, d *weftmongo.Driver) (*service.Service, error) {
	m := map[string]string{"APP_ENV": "test", "PORT": "0", "GRPC_PORT": "0"}
	for k, v := range env {
		m[k] = v
	}
	return service.New("order-service", service.WithGetenv(envOf(m)), service.WithRegistry(obs.NewRegistry()), service.With(d))
}

func TestRequiredOutsideDev(t *testing.T) {
	_, err := service.New("orders", service.WithGetenv(envOf(map[string]string{"APP_ENV": "production"})),
		service.WithRegistry(obs.NewRegistry()), service.With(weftmongo.New(weftmongo.Required())))
	if err == nil || !strings.Contains(err.Error(), "MONGO_URI is required outside dev") {
		t.Fatalf("err = %v", err)
	}
}

func TestUnconfiguredOptionalDriverIsIdle(t *testing.T) {
	d := weftmongo.New()
	s, err := newService(nil, d)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	if d.Database() != nil {
		t.Fatal("Database must be nil when MongoDB is not configured")
	}
}

func TestConnectErrorsHideTheURI(t *testing.T) {
	_, _, err := weftmongo.Connect(context.Background(), "mongodb://user:s3cret@127.0.0.1:1/?serverSelectionTimeoutMS=200&connectTimeoutMS=200", "db")
	if err == nil {
		t.Fatal("expected a connection error")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("error leaks the password: %v", err)
	}
}

// TestConnectsToRealMongo runs when TEST_MONGO_URI points at a server (CI).
func TestConnectsToRealMongo(t *testing.T) {
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Skip("TEST_MONGO_URI not set")
	}
	d := weftmongo.New(weftmongo.Required())
	s, err := newService(map[string]string{"MONGO_URI": uri}, d)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	if d.Database() == nil || d.Database().Name() != "order_service" {
		t.Fatalf("database = %v, want order_service", d.Database())
	}
	if got := s.Health.Run(context.Background())["mongo"]; got != "ok" {
		t.Fatalf("readiness check = %q", got)
	}
}

func TestPlaintextIsRefusedOutsideDev(t *testing.T) {
	for name, c := range map[string]struct {
		env     map[string]string
		refused bool
	}{
		"plain":              {map[string]string{"MONGO_URI": "mongodb://app:s3cret@db:27017/app"}, true},
		"tls=false":          {map[string]string{"MONGO_URI": "mongodb://db:27017/?tls=false"}, true},
		"srv, tls off":       {map[string]string{"MONGO_URI": "mongodb+srv://app:s3cret@db.example.com/?tls=false"}, true},
		"tls=true":           {map[string]string{"MONGO_URI": "mongodb://app:s3cret@db:27017/?replicaSet=rs0&tls=true"}, false},
		"ssl=true":           {map[string]string{"MONGO_URI": "mongodb://db:27017/?ssl=true"}, false},
		"srv":                {map[string]string{"MONGO_URI": "mongodb+srv://app:s3cret@db.example.com/app"}, false},
		"allowed explicitly": {map[string]string{"MONGO_URI": "mongodb://db:27017", "MONGO_ALLOW_PLAINTEXT": "true"}, false},
		"not configured":     {nil, false},
	} {
		m := map[string]string{"APP_ENV": "production"}
		for k, v := range c.env {
			m[k] = v
		}
		// Never nil: the TLS files are missing too.
		_, err := service.New("orders", service.WithGetenv(envOf(m)), service.WithRegistry(obs.NewRegistry()), service.With(weftmongo.New()))
		if err == nil {
			t.Fatalf("%s: started", name)
		}
		if got := strings.Contains(err.Error(), "MONGO_URI must use TLS"); got != c.refused || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: refused = %v, want %v: %v", name, got, c.refused, err)
		}
	}
}

// The driver's own errors repeat parts of a URI it cannot parse.
func TestInvalidURIErrorsHideThePassword(t *testing.T) {
	for _, uri := range []string{
		"mongodb://user:s3cret@db:notaport/app", "mongodb://user:s3cret%zz@db/app", "mongo//user:s3cret@db:27017",
		"mongodb://user:s3cret@@db:27017/app", "mongodb://user:s3cret/x@db:27017",
	} {
		_, _, err := weftmongo.Connect(context.Background(), uri, "db")
		if err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: err = %v", uri, err)
		}
	}
}
