package kv_test

import (
	"context"
	"fmt"
	"time"

	"github.com/omarmaarouf18/weft/kit/kv"
)

func Example() {
	ctx := context.Background()
	store := kv.NewMemory(kv.MemoryOptions{})

	if err := store.Set(ctx, "otp:alice", []byte("123456"), 5*time.Minute); err != nil {
		panic(err)
	}

	val, found, err := store.Get(ctx, "otp:alice")
	if err != nil {
		panic(err)
	}
	fmt.Println(string(val), found)

	// Take reads and deletes the key atomically (for one-time codes).
	val, found, err = store.Take(ctx, "otp:alice")
	if err != nil {
		panic(err)
	}
	fmt.Println(string(val), found)

	_, found, err = store.Take(ctx, "otp:alice")
	if err != nil {
		panic(err)
	}
	fmt.Println(found)
	// Output:
	// 123456 true
	// 123456 true
	// false
}

func ExampleSetNX() {
	ctx := context.Background()
	store := kv.NewMemory(kv.MemoryOptions{})

	first, err := kv.SetNX(ctx, store, "idem:ord-42", []byte("1"), time.Hour)
	if err != nil {
		panic(err)
	}
	second, err := kv.SetNX(ctx, store, "idem:ord-42", []byte("1"), time.Hour)
	if err != nil {
		panic(err)
	}
	fmt.Println(first, second)
	// Output:
	// true false
}
