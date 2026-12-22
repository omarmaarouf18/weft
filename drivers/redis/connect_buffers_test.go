package redis

import (
	"testing"

	goredis "github.com/redis/go-redis/v9"
)

func TestSizeBuffers(t *testing.T) {
	o, err := goredis.ParseURL("redis://localhost:6379/0")
	if err != nil {
		t.Fatal(err)
	}
	sizeBuffers(o)
	if o.ReadBufferSize != connBufferSize || o.WriteBufferSize != connBufferSize ||
		o.PipelineReadBufferSize != pipelineBufferSize || o.PipelineWriteBufferSize != pipelineBufferSize {
		t.Fatalf("kit buffer sizes not applied: %+v", o)
	}
	o, err = goredis.ParseURL("redis://localhost:6379/0?read_buffer_size=65536&write_buffer_size=32768")
	if err != nil {
		t.Fatal(err)
	}
	sizeBuffers(o)
	if o.ReadBufferSize != 65536 || o.WriteBufferSize != 32768 {
		t.Fatalf("sizes set in the URI were overridden: read %d write %d", o.ReadBufferSize, o.WriteBufferSize)
	}
}
