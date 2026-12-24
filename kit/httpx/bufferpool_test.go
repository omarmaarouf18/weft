package httpx_test

import (
	"testing"

	"github.com/omarmaarouf18/weft/kit/httpx"
)

func TestBufferPool(t *testing.T) {
	p := httpx.NewBufferPool()
	if b := p.Get(); len(b) != 32<<10 {
		t.Fatalf("buffer length = %d, want 32 KiB", len(b))
	}
	// A buffer of another size must not be handed out later.
	p.Put(make([]byte, 10))
	p.Put(nil)
	for range 10 {
		b := p.Get()
		if len(b) != 32<<10 {
			t.Fatalf("buffer length = %d after a foreign Put, want 32 KiB", len(b))
		}
		p.Put(b)
	}
}
