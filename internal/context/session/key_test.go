package session

import (
	"strings"
	"testing"
)

func TestResolveKeyExplicitWins(t *testing.T) {
	k := ResolveKey("  client-session-1  ", "org-1", "hash-1", "claude-3", "system", "hello")
	if k.SessionID != "client-session-1" {
		t.Fatalf("SessionID = %q, want trimmed explicit id", k.SessionID)
	}
	if k.OrgID != "org-1" || k.APIKeyHash != "hash-1" || k.Model != "claude-3" {
		t.Fatalf("key fields = %+v", k)
	}
	if !k.Valid() {
		t.Fatal("explicit key should be valid")
	}
}

func TestResolveKeyHashesOtherwise(t *testing.T) {
	args := []string{"", "org-1", "hash-1", "claude-3", "system prompt", "first user"}
	first := ResolveKey(args[0], args[1], args[2], args[3], args[4], args[5])
	second := ResolveKey(args[0], args[1], args[2], args[3], args[4], args[5])
	if first.SessionID != second.SessionID {
		t.Fatalf("auto session id is not stable: %q vs %q", first.SessionID, second.SessionID)
	}
	if !strings.HasPrefix(first.SessionID, autoSessionPrefix) {
		t.Fatalf("auto SessionID = %q, want %q prefix", first.SessionID, autoSessionPrefix)
	}
	if len(first.SessionID) != len(autoSessionPrefix)+64 {
		t.Fatalf("auto SessionID length = %d, want prefix + sha256 hex", len(first.SessionID))
	}
	if strings.Contains(first.SessionID, "first user") || strings.Contains(first.SessionID, "hash-1") {
		t.Fatalf("auto SessionID leaks an input: %q", first.SessionID)
	}
}

func TestResolveKeyChangesWithEveryInput(t *testing.T) {
	base := ResolveKey("", "org-1", "hash-1", "claude-3", "system", "hello")
	variants := []Key{
		ResolveKey("", "org-2", "hash-1", "claude-3", "system", "hello"),
		ResolveKey("", "org-1", "hash-2", "claude-3", "system", "hello"),
		ResolveKey("", "org-1", "hash-1", "gpt-4o", "system", "hello"),
		ResolveKey("", "org-1", "hash-1", "claude-3", "other system", "hello"),
		ResolveKey("", "org-1", "hash-1", "claude-3", "system", "other user"),
	}
	for i, v := range variants {
		if v.SessionID == base.SessionID {
			t.Fatalf("variant %d did not change the session id", i)
		}
	}
}

func TestResolveKeyRejectsUnusableExplicitIDs(t *testing.T) {
	cases := []string{
		"",
		"   ",
		"bad\x00id",
		"line\nbreak",
		strings.Repeat("x", maxExplicitSessionIDLen+1),
	}
	for _, explicit := range cases {
		k := ResolveKey(explicit, "org", "hash", "model", "system", "user")
		if !strings.HasPrefix(k.SessionID, autoSessionPrefix) {
			t.Fatalf("explicit %q produced %q, want auto fallback", explicit, k.SessionID)
		}
	}
	// A max-length printable id is still usable.
	maxID := strings.Repeat("é", maxExplicitSessionIDLen/2)
	// é is 2 bytes, so this is exactly maxExplicitSessionIDLen bytes.
	k := ResolveKey(maxID, "org", "hash", "model", "system", "user")
	if k.SessionID != maxID {
		t.Fatalf("max-length explicit id was rejected")
	}
}

func TestStorageKeyIsTenantScoped(t *testing.T) {
	a := ResolveKey("same-id", "org-a", "hash-a", "model", "", "")
	b := ResolveKey("same-id", "org-b", "hash-b", "model", "", "")
	if a.SessionID != b.SessionID {
		t.Fatal("test setup: explicit ids should be identical")
	}
	if a.StorageKey() == b.StorageKey() {
		t.Fatal("StorageKey collided across tenants")
	}
	if len(a.StorageKey()) != 64 {
		t.Fatalf("StorageKey length = %d, want 64 hex chars", len(a.StorageKey()))
	}
	if strings.Contains(a.StorageKey(), "same-id") {
		t.Fatal("StorageKey leaks the raw session id")
	}
	if a.StorageKey() != ResolveKey("same-id", "org-a", "hash-a", "model", "", "").StorageKey() {
		t.Fatal("StorageKey is not stable")
	}
}

func TestHashAPIKey(t *testing.T) {
	raw := "sk-live-very-secret"
	h := HashAPIKey(raw)
	if len(h) != 64 {
		t.Fatalf("hash length = %d, want 64", len(h))
	}
	if strings.Contains(h, raw) {
		t.Fatal("hash contains the raw key")
	}
	if h != HashAPIKey(raw) {
		t.Fatal("hash is not deterministic")
	}
	if h == HashAPIKey(raw+"x") {
		t.Fatal("hash collision on different input")
	}
	// The relay's documented property: the raw key never appears in resolved
	// keys either.
	k := ResolveKey("", "org", h, "model", "system", "user")
	if strings.Contains(k.SessionID, raw) || strings.Contains(k.StorageKey(), raw) {
		t.Fatal("resolved key leaks the raw API key")
	}
}

func TestKeyZeroValueInvalid(t *testing.T) {
	if (Key{}).Valid() {
		t.Fatal("zero Key should be invalid")
	}
	if !(Key{SessionID: "s"}).Valid() {
		t.Fatal("key with a session id should be valid")
	}
}
