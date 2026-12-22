package main

import (
	"reflect"
	"testing"
)

// TestResponsesDoNotRevealWhetherAnAccountExists: requesting a code, and
// sending a wrong one, answer the same for an address with an account and an
// address without one, so the API cannot be used to list who has signed up.
func TestResponsesDoNotRevealWhetherAnAccountExists(t *testing.T) {
	h := newHarness(t)
	h.login("email", "member@example.com")

	type answer struct {
		Status int
		Body   map[string]any
	}
	ask := func(dest string) (request, wrongCode answer) {
		t.Helper()
		st, out := h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": dest})
		request = answer{st, out}
		h.cap.code(t, dest)
		st, out = h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": "email", "destination": dest, "code": "000000"})
		wrongCode = answer{st, out}
		return request, wrongCode
	}
	memberReq, memberWrong := ask("member@example.com")
	strangerReq, strangerWrong := ask("stranger@example.com")

	if memberReq.Status != 202 || !reflect.DeepEqual(memberReq, strangerReq) {
		t.Errorf("code request: member %+v, stranger %+v; want the same 202 answer", memberReq, strangerReq)
	}
	if memberWrong.Status != 401 || !reflect.DeepEqual(memberWrong, strangerWrong) {
		t.Errorf("wrong code: member %+v, stranger %+v; want the same 401 answer", memberWrong, strangerWrong)
	}
}
