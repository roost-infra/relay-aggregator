package gateway

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDeriveSessionIdentity(t *testing.T) {
	const uuid = "123e4567-e89b-12d3-a456-426614174000"
	cases := []struct {
		name    string
		header  map[string]string
		body    string
		want    string
		wantSrc string
	}{
		{name: "explicit roost header wins", header: map[string]string{"X-Roost-Session": "roost-1", "session-id": "codex-1"}, want: "roost-1", wantSrc: "header:X-Roost-Session"},
		{name: "codex session-id", header: map[string]string{"session-id": "codex-1"}, want: "codex-1", wantSrc: "header:Session-Id"},
		{name: "codex thread-id", header: map[string]string{"thread-id": "thread-1"}, want: "thread-1", wantSrc: "header:Thread-Id"},
		{name: "opencode session_id", header: map[string]string{"session_id": "oc-1"}, want: "oc-1", wantSrc: "header:Session_id"},
		{name: "body prompt_cache_key", body: `{"prompt_cache_key":"pck-1"}`, want: "pck-1", wantSrc: "body:prompt_cache_key"},
		{name: "body session_id", body: `{"session_id":"body-1"}`, want: "body-1", wantSrc: "body:session_id"},
		{name: "metadata session_id", body: `{"metadata":{"session_id":"md-1"}}`, want: "md-1", wantSrc: "metadata:session_id"},
		{name: "anthropic user_id session", body: `{"metadata":{"user_id":"user_abc_account_x_session_` + uuid + `"}}`, want: uuid, wantSrc: "metadata:user_id"},
		{name: "json user_id session", body: `{"metadata":{"user_id":"{\"session_id\":\"json-1\"}"}}`, want: "json-1", wantSrc: "metadata:user_id"},
		{name: "plain user_id is not a session", body: `{"metadata":{"user_id":"user_123"}}`, want: "", wantSrc: "none"},
		{name: "nothing", body: `{}`, want: "", wantSrc: "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(tc.body))
			for k, v := range tc.header {
				r.Header.Set(k, v)
			}
			got, src := deriveSessionIdentity(r, []byte(tc.body), "X-Roost-Session")
			if got != tc.want || src != tc.wantSrc {
				t.Fatalf("got (%q,%q), want (%q,%q)", got, src, tc.want, tc.wantSrc)
			}
		})
	}
}

func TestDeriveSessionIdentityClips(t *testing.T) {
	long := strings.Repeat("x", maxDerivedSessionLength+20)
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("session-id", long)
	got, _ := deriveSessionIdentity(r, nil, "X-Roost-Session")
	if len(got) != maxDerivedSessionLength {
		t.Fatalf("len=%d want %d", len(got), maxDerivedSessionLength)
	}
}
