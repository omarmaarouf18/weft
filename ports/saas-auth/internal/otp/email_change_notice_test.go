package otp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResendDispatcher_NotifyEmailChange(t *testing.T) {
	var got resendRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		_, _ = w.Write([]byte(`{"id":"m1"}`))
	}))
	defer srv.Close()
	d := NewResendDispatcher("key", "from@example.com", nil).WithEndpoint(srv.URL, srv.Client())

	for stage, want := range map[EmailChangeStage]string{EmailChangeRequested: "reset your password now", EmailChangeDone: "contact support"} {
		if err := d.NotifyEmailChange("old@example.com", "new.owner@evil.test", stage); err != nil {
			t.Fatal(err)
		}
		if len(got.To) != 1 || got.To[0] != "old@example.com" || got.From != "from@example.com" || !strings.Contains(got.Text, want) {
			t.Errorf("stage %d: %+v", stage, got)
		}
		if strings.Contains(got.Text+got.HTML, "new.owner@") || !strings.Contains(got.Text, "n***@evil.test") {
			t.Errorf("stage %d: new address not masked: %s", stage, got.Text)
		}
	}
	if err := d.NotifyEmailChange("", "a@b.test", EmailChangeDone); err == nil {
		t.Error("an empty destination was accepted")
	}
}
