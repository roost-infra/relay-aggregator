package id

import (
	"regexp"
	"testing"
)

var uuidV7Pattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestNewUUIDv7Shape(t *testing.T) {
	t.Parallel()
	seen := make(map[string]struct{}, 1000)
	for i := 0; i < 1000; i++ {
		got := NewUUIDv7()
		if !uuidV7Pattern.MatchString(got) {
			t.Fatalf("NewUUIDv7() = %q, want canonical UUIDv7", got)
		}
		if _, dup := seen[got]; dup {
			t.Fatalf("NewUUIDv7() returned a duplicate: %q", got)
		}
		seen[got] = struct{}{}
	}
}

func TestIdentifierHelpers(t *testing.T) {
	t.Parallel()
	for name, fn := range map[string]func() string{
		"request":    NewRequestID,
		"attempt":    NewAttemptID,
		"settlement": NewSettlementID,
	} {
		if got := fn(); !uuidV7Pattern.MatchString(got) {
			t.Fatalf("%s id = %q, want canonical UUIDv7", name, got)
		}
	}
}
