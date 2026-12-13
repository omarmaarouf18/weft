package main

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestGoldenNotificationDocument: a notification document v1.0 stored in
// MongoDB decodes with every field, and encodes back to the same bytes.
// testdata/golden-v1 is never regenerated (see its README).
func TestGoldenNotificationDocument(t *testing.T) {
	b, err := os.ReadFile("testdata/golden-v1/notification.extjson")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(b))
	var n Notification
	if err := bson.UnmarshalExtJSON([]byte(want), true, &n); err != nil {
		t.Fatal(err)
	}
	expected := Notification{ID: "n-golden", UserID: "u-golden", Title: "Order shipped", Body: "Order o-golden is on its way.",
		Data: map[string]string{"order_id": "o-golden"}, Read: true, CreatedAt: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	decoded := n
	if decoded.CreatedAt.Equal(expected.CreatedAt) {
		decoded.CreatedAt = expected.CreatedAt // the same instant; the location may differ
	}
	if !reflect.DeepEqual(decoded, expected) {
		t.Errorf("decoded notification = %+v, want %+v", n, expected)
	}
	got, err := bson.MarshalExtJSON(n, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("notification document layout changed:\n got %s\nwant %s", got, want)
	}
}
