package bus_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/omarmaarouf18/weft/kit/bus"
)

func Example() {
	type orderCreated struct {
		OrderID string `json:"order_id"`
		UserID  string `json:"user_id"`
	}

	b := bus.NewMemory()
	defer func() { _ = b.Close() }()

	ctx := context.Background()
	got := make(chan orderCreated, 1)

	err := bus.SubscribeJSON(ctx, b, "orders.created", "notifications",
		func(_ context.Context, ev orderCreated, _ bus.Message) error {
			got <- ev
			return nil
		})
	if err != nil {
		panic(err)
	}

	if _, err := bus.PublishJSON(ctx, b, "orders.created", orderCreated{
		OrderID: "ord-42",
		UserID:  "alice",
	}, bus.WithKey("ord-42")); err != nil {
		panic(err)
	}

	ev := <-got
	fmt.Println(ev.OrderID, ev.UserID)
	// Output:
	// ord-42 alice
}

func ExamplePermanent() {
	b := bus.NewMemory()
	ctx := context.Background()
	handled := make(chan struct{})

	err := b.Subscribe(ctx, "orders.created", "billing", func(_ context.Context, _ bus.Message) error {
		close(handled)
		return bus.Permanent(errors.New("unknown order"))
	})
	if err != nil {
		panic(err)
	}

	if _, err := b.Publish(ctx, "orders.created", []byte(`{"order_id":"bad"}`)); err != nil {
		panic(err)
	}

	<-handled
	if err := b.Close(); err != nil {
		panic(err)
	}

	dlq, err := b.DeadLetters(ctx, "orders.created", 10)
	if err != nil {
		panic(err)
	}
	fmt.Println(len(dlq), dlq[0].Group, dlq[0].Reason)
	// Output:
	// 1 billing unknown order
}
