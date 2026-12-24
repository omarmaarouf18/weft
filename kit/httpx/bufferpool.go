package httpx

import (
	"net/http/httputil"
	"sync"
)

// proxyBufferSize is what httputil.ReverseProxy allocates by itself.
const proxyBufferSize = 32 << 10

// NewBufferPool returns copy buffers for httputil.ReverseProxy.BufferPool.
// Without one, the proxy allocates 32 KiB for every response it relays, however
// small. One pool can serve any number of proxies.
func NewBufferPool() httputil.BufferPool {
	return &bufferPool{p: sync.Pool{New: func() any { return new([proxyBufferSize]byte) }}}
}

// bufferPool keeps pointers to arrays: putting a slice in a sync.Pool would
// allocate its header each time.
type bufferPool struct{ p sync.Pool }

func (b *bufferPool) Get() []byte { return b.p.Get().(*[proxyBufferSize]byte)[:] }

func (b *bufferPool) Put(buf []byte) {
	if len(buf) == proxyBufferSize {
		b.p.Put((*[proxyBufferSize]byte)(buf))
	}
}
