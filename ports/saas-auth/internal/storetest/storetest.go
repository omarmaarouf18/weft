// Package storetest opens a MongoDB-backed store for tests. Tests that need
// MongoDB skip, with a log line, when TEST_MONGO_URI is not set; CI sets it.
package storetest

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/kit/testutil"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/otpcrypto"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/store"
)

// TestKey is the OTP key tests encrypt with.
var TestKey = strings.Repeat("0123456789abcdef", 4)

// Open returns a store on a fresh database, dropped when the test ends. It
// skips the test when TEST_MONGO_URI is unset.
func Open(t testing.TB) *store.MongoDB {
	t.Helper()
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Skip("TEST_MONGO_URI unset: MongoDB is needed (CI runs this test)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, db, err := weftmongo.Connect(ctx, uri, testutil.ID("auth_test"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = db.Drop(c)
		_ = client.Disconnect(c)
	})
	cipher, err := otpcrypto.NewCipher(TestKey, "test")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	s, err := store.NewMongoDB(ctx, db, cipher)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	return s
}
