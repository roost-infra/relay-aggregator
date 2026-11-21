package acpstore

import (
	"errors"
	"strings"
	"testing"
)

func TestSessionKeyNormalizeAndValidate(t *testing.T) {
	t.Parallel()

	key, err := NewSessionKey("  org-1  ", " user-1 ", "\tsession-1\n")
	if err != nil {
		t.Fatalf("NewSessionKey: %v", err)
	}
	if key.OrgID != "org-1" || key.UserID != "user-1" || key.SessionID != "session-1" {
		t.Fatalf("normalized = %+v, want org-1/user-1/session-1", key)
	}
	// Case is part of the opaque identity.
	key, err = NewSessionKey("Org", "User", "Session")
	if err != nil || key.OrgID != "Org" || key.UserID != "User" || key.SessionID != "Session" {
		t.Fatalf("opaque case changed: %+v, err %v", key, err)
	}
	if key.IsLegacy() {
		t.Fatal("user-bound key reported as legacy")
	}

	invalid := []SessionKey{
		{},
		{OrgID: "org", UserID: "user", SessionID: "   "},
		{OrgID: "   ", UserID: "user", SessionID: "session"},
		{OrgID: strings.Repeat("o", MaxOrgIDLen+1), UserID: "user", SessionID: "session"},
		{OrgID: "org", UserID: strings.Repeat("u", MaxUserIDLen+1), SessionID: "session"},
		{OrgID: "org", UserID: "user", SessionID: strings.Repeat("s", MaxSessionIDLen+1)},
		{OrgID: "org\x00", UserID: "user", SessionID: "session"},
		{OrgID: "org", UserID: "user\x00", SessionID: "session"},
		{OrgID: "org", UserID: "user", SessionID: "session\x00"},
		{OrgID: "\xff", UserID: "user", SessionID: "session"},
		{OrgID: "org", UserID: "\xff", SessionID: "session"},
		{OrgID: "org", UserID: "user", SessionID: "\xff"},
	}
	for _, key := range invalid {
		if _, err := key.Normalize(); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("Normalize(%+v) error = %v, want ErrInvalidKey", key, err)
		}
	}

	// Exactly at the byte caps is valid.
	if _, err := NewSessionKey(strings.Repeat("o", MaxOrgIDLen), strings.Repeat("u", MaxUserIDLen), strings.Repeat("s", MaxSessionIDLen)); err != nil {
		t.Fatalf("max length key rejected: %v", err)
	}

	// NewSessionKey requires a user, but Normalize still accepts the empty
	// user so legacy rows remain addressable.
	if _, err := NewSessionKey("org", "   ", "session"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("blank user error = %v, want ErrInvalidKey", err)
	}
	legacy := SessionKey{OrgID: "org", SessionID: "session"}
	normalized, err := legacy.Normalize()
	if err != nil {
		t.Fatalf("legacy Normalize: %v", err)
	}
	if !normalized.IsLegacy() || normalized.UserID != "" {
		t.Fatalf("legacy key = %+v", normalized)
	}
}

func TestKeyFromHeader(t *testing.T) {
	t.Parallel()

	key, err := KeyFromHeader("org-1", "user-1", " session-1 ")
	if err != nil {
		t.Fatalf("KeyFromHeader: %v", err)
	}
	if key.OrgID != "org-1" || key.UserID != "user-1" || key.SessionID != "session-1" {
		t.Fatalf("key = %+v", key)
	}
	if _, err := KeyFromHeader("org-1", "", "session"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("blank user error = %v, want ErrInvalidKey", err)
	}
	if _, err := KeyFromHeader("org-1", "user-1", "  "); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("blank header error = %v, want ErrInvalidKey", err)
	}
	if _, err := KeyFromHeader("", "user-1", "session"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("blank org error = %v, want ErrInvalidKey", err)
	}
	if SessionHeader != "X-ACP-Session-Id" {
		t.Fatalf("SessionHeader = %q", SessionHeader)
	}
}

func TestKeyFromHeaderLegacy(t *testing.T) {
	t.Parallel()

	// A legacy rk- token has no user binding (empty introspect user_id), so the
	// caller must opt into the org-wide bucket explicitly.
	key, err := KeyFromHeaderLegacy("org-1", " session-1 ")
	if err != nil {
		t.Fatalf("KeyFromHeaderLegacy: %v", err)
	}
	if key.OrgID != "org-1" || key.UserID != "" || key.SessionID != "session-1" {
		t.Fatalf("legacy key = %+v", key)
	}
	if !key.IsLegacy() {
		t.Fatal("legacy key not reported as legacy")
	}
	if key.String() != "org-1//session-1" {
		t.Fatalf("legacy String = %q", key.String())
	}

	if _, err := KeyFromHeaderLegacy("org-1", "  "); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("blank header error = %v, want ErrInvalidKey", err)
	}
	if _, err := KeyFromHeaderLegacy("", "session"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("blank org error = %v, want ErrInvalidKey", err)
	}

	// New legacy keys are not a shortcut around user validation for new state.
	if _, err := NewSessionKey("org-1", "", "session-1"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("NewSessionKey with empty user error = %v, want ErrInvalidKey", err)
	}
	if _, err := KeyFromHeader("org-1", "", "session-1"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("KeyFromHeader with empty user error = %v, want ErrInvalidKey", err)
	}
	if _, err := NewLegacySessionKey("org-1", "session-1"); err != nil {
		t.Fatalf("NewLegacySessionKey: %v", err)
	}
}
