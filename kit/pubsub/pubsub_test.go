package pubsub_test

import (
	"context"
	"errors"
	"testing"

	"github.com/omarmaarouf18/weft/kit/pubsub"
	"github.com/omarmaarouf18/weft/kit/pubsub/pubsubtest"
)

func TestMemoryConformance(t *testing.T) {
	pubsubtest.Run(t, func(t *testing.T) (pubsub.PubSub, pubsub.PubSub) {
		m := pubsub.NewMemory(pubsub.MemoryOptions{})
		return m, m // one process: both "instances" share the broker
	})
}

func TestMemorySkipOwnConformance(t *testing.T) {
	pubsubtest.RunSkipOwn(t, func(t *testing.T) (pubsub.PubSub, pubsub.PubSub) {
		m := pubsub.NewMemory(pubsub.MemoryOptions{})
		return m, m.NewInstance() // two instances on one broker
	})
}

func TestMemorySameValueSkipsItself(t *testing.T) {
	m := pubsub.NewMemory(pubsub.MemoryOptions{})
	got := make(chan string, 4)
	sub, err := pubsub.SubscribeSkipOwn(context.Background(), m, func(_ string, msg []byte) { got <- string(msg) }, "c")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	_ = m.Publish(context.Background(), "c", []byte("own"))
	_ = m.NewInstance().Publish(context.Background(), "c", []byte("other"))
	if msg := <-got; msg != "other" {
		t.Fatalf("got %q, want other", msg)
	}
}

// plain is a PubSub without SubscribeSkipOwn.
type plain struct{ pubsub.PubSub }

func TestSubscribeSkipOwnUnsupported(t *testing.T) {
	ps := plain{pubsub.NewMemory(pubsub.MemoryOptions{})}
	if _, err := pubsub.SubscribeSkipOwn(context.Background(), ps, func(string, []byte) {}, "c"); !errors.Is(err, pubsub.ErrSkipOwnUnsupported) {
		t.Fatalf("err = %v, want ErrSkipOwnUnsupported", err)
	}
}

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		p, ch string
		want  bool
	}{
		{"a", "a", true}, {"a", "ab", false}, {"a*", "ab", true}, {"a*", "a", true},
		{"*", "anything", true}, {"ws:*", "w", false},
	} {
		if got := pubsub.Match(c.p, c.ch); got != c.want {
			t.Errorf("Match(%q, %q) = %v", c.p, c.ch, got)
		}
	}
}
