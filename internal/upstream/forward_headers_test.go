package upstream

import "testing"

func TestForwardHeaderAllowlistIncludesSessionCarriers(t *testing.T) {
	for _, name := range []string{"session-id", "thread-id", "session_id", "x-session-id", "x-conversation-id", "x-opencode-session"} {
		if !forwardHeaderAllowed(name) {
			t.Fatalf("%q should be forwarded", name)
		}
	}
	for _, name := range []string{"authorization", "x-api-key", "cookie", "x-arbitrary"} {
		if forwardHeaderAllowed(name) {
			t.Fatalf("%q must not be forwarded", name)
		}
	}
}
