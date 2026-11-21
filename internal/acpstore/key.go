package acpstore

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
)

// Session addresses are deliberately opaque: the store never parses an org,
// user or session id, never lower-cases it and never derives it from request
// content. The only normalization is trimming surrounding whitespace, because
// an HTTP header value routinely carries it. Two ids that differ after trimming
// are different sessions.
const (
	// MaxOrgIDLen is the maximum accepted OrgID length in bytes.
	MaxOrgIDLen = 128
	// MaxUserIDLen is the maximum accepted UserID length in bytes.
	MaxUserIDLen = 128
	// MaxSessionIDLen is the maximum accepted SessionID length in bytes.
	MaxSessionIDLen = 256
	// SessionHeader is the conventional explicit header carrying the session
	// id. It aliases acp.RelaySessionHeader so the adapter and the store cannot
	// drift. KeyFromHeader is header-name agnostic: the caller supplies the
	// value it resolved from its own header map.
	SessionHeader = acp.RelaySessionHeader
)

// ErrInvalidKey reports a session key that cannot address a stored state.
var ErrInvalidKey = errors.New("acpstore: invalid session key")

// SessionKey is the multi-tenant address of one persisted acp state.
//
// OrgID comes from the caller's authenticated tenant context and UserID from
// the identity that authenticated the request (the console user bound to the
// relay API key), never from the request body. SessionID comes from an explicit
// client header (or another authenticated host identifier); the adapter must
// not fall back to a content fingerprint, otherwise two unrelated
// conversations could share state.
//
// UserID is required for new state. It is empty only for legacy rows written
// before acp_sessions keyed by user (and for API keys issued before
// console-side user binding, whose introspect response has an empty user_id).
// An empty UserID keeps addressing the legacy org-wide bucket, so old sessions
// remain readable; new sessions must use NewSessionKey with a non-empty user.
//
// The zero value is invalid. Use NewSessionKey (or NewLegacySessionKey for a
// legacy key) and Normalize before calling a Store.
type SessionKey struct {
	OrgID     string
	UserID    string
	SessionID string
}

// NewSessionKey validates and normalizes a user-bound key. It is the canonical
// constructor for every new session: an empty user is rejected instead of
// silently collapsing two users of one org into one state bucket.
func NewSessionKey(orgID, userID, sessionID string) (SessionKey, error) {
	if strings.TrimSpace(userID) == "" {
		return SessionKey{}, fmt.Errorf("%w: empty user id (use NewLegacySessionKey only for pre-user state)", ErrInvalidKey)
	}
	return SessionKey{OrgID: orgID, UserID: userID, SessionID: sessionID}.Normalize()
}

// NewLegacySessionKey builds an org-scoped key with an empty UserID. It exists
// only to address state written before user binding (or an introspect response
// that carries no user_id); new state must not be written under it.
func NewLegacySessionKey(orgID, sessionID string) (SessionKey, error) {
	return SessionKey{OrgID: orgID, SessionID: sessionID}.Normalize()
}

// KeyFromHeader builds a key from the authenticated org id, the authenticated
// user id and the explicit session header value:
//
//	key, err := KeyFromHeader(orgID, userID, headerValue)
//
// A blank user is an error: new sessions must be user-bound. For a legacy token
// (empty user_id) the caller must use KeyFromHeaderLegacy explicitly, so the
// fallback is visible in code review instead of being an accidental default. A
// blank header is always an error rather than a synthesized session: silent
// fallback is how cross-tenant state leaks start.
func KeyFromHeader(orgID, userID, headerValue string) (SessionKey, error) {
	if strings.TrimSpace(headerValue) == "" {
		return SessionKey{}, fmt.Errorf("%w: empty session header %s", ErrInvalidKey, SessionHeader)
	}
	return NewSessionKey(orgID, userID, headerValue)
}

// KeyFromHeaderLegacy builds an org-scoped key from only the authenticated org
// and the session header. Use it only when the caller genuinely has no user
// identity (an rk- token issued before console user binding); it addresses the
// pre-user bucket and must not be used to create new user sessions.
func KeyFromHeaderLegacy(orgID, headerValue string) (SessionKey, error) {
	if strings.TrimSpace(headerValue) == "" {
		return SessionKey{}, fmt.Errorf("%w: empty session header %s", ErrInvalidKey, SessionHeader)
	}
	return NewLegacySessionKey(orgID, headerValue)
}

// IsLegacy reports whether the key addresses the org-wide legacy bucket. A
// legacy key has no user id and must only be read, never used for new state.
func (key SessionKey) IsLegacy() bool {
	return key.UserID == ""
}

// Normalize returns the canonical form of the key. OrgID, UserID and SessionID
// are trimmed but otherwise preserved byte-for-byte (opaque, case-sensitive).
// An empty UserID is preserved: it is the legacy bucket.
func (key SessionKey) Normalize() (SessionKey, error) {
	normalized := SessionKey{
		OrgID:     strings.TrimSpace(key.OrgID),
		UserID:    strings.TrimSpace(key.UserID),
		SessionID: strings.TrimSpace(key.SessionID),
	}
	if err := normalized.Validate(); err != nil {
		return SessionKey{}, err
	}
	return normalized, nil
}

// Validate checks the already-trimmed value. It is intentionally stricter than
// "non-empty": the byte caps keep a single tenant from creating unbounded index
// keys, and NUL is rejected because it truncates C-string consumers and makes
// log lines ambiguous. UserID may be empty (legacy); when present it follows the
// same opaque rules as the other ids.
func (key SessionKey) Validate() error {
	switch {
	case key.OrgID == "":
		return fmt.Errorf("%w: empty org id", ErrInvalidKey)
	case key.SessionID == "":
		return fmt.Errorf("%w: empty session id", ErrInvalidKey)
	case !utf8.ValidString(key.OrgID) || !utf8.ValidString(key.UserID) || !utf8.ValidString(key.SessionID):
		return fmt.Errorf("%w: id is not valid UTF-8", ErrInvalidKey)
	case strings.ContainsRune(key.OrgID, '\x00') || strings.ContainsRune(key.UserID, '\x00') || strings.ContainsRune(key.SessionID, '\x00'):
		return fmt.Errorf("%w: id contains NUL", ErrInvalidKey)
	case len(key.OrgID) > MaxOrgIDLen:
		return fmt.Errorf("%w: org id is %d bytes, max %d", ErrInvalidKey, len(key.OrgID), MaxOrgIDLen)
	case len(key.UserID) > MaxUserIDLen:
		return fmt.Errorf("%w: user id is %d bytes, max %d", ErrInvalidKey, len(key.UserID), MaxUserIDLen)
	case len(key.SessionID) > MaxSessionIDLen:
		return fmt.Errorf("%w: session id is %d bytes, max %d", ErrInvalidKey, len(key.SessionID), MaxSessionIDLen)
	}
	return nil
}

// String renders the key for logs only. It is not a storage encoding: callers
// must not parse it back or use it as a database key. The legacy bucket renders
// with an empty user segment (org//session).
func (key SessionKey) String() string {
	return key.OrgID + "/" + key.UserID + "/" + key.SessionID
}
