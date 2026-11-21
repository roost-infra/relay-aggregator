package session

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// autoSessionPrefix marks a session id derived from request content, so it
	// can never be confused with an id supplied explicitly by a client.
	autoSessionPrefix = "auto_"

	// maxExplicitSessionIDLen bounds a client-supplied session id. It is a
	// storage-key hygiene limit, not a protocol limit.
	maxExplicitSessionIDLen = 200

	sessionHashDomain = "roost-session-v1"
	storageHashDomain = "roost-session-storage-v1"
	apiKeyHashDomain  = "roost-apikey-v1"
)

// Key identifies one conversation. It is the map key of the memory store and
// the argument of every Store method.
//
// APIKeyHash must already be a hash of the caller's API key: a raw API key is
// never stored, logged or hashed at this layer. Use HashAPIKey to derive it.
//
// SessionID is either the explicit id supplied by the client (for example the
// x-roost-session header or metadata.session_id) or an "auto_"-prefixed SHA-256
// digest. Two tenants can legally choose the same explicit SessionID, so the
// durable backends scope the storage key with StorageKey rather than using
// SessionID alone as a primary key.
type Key struct {
	OrgID      string
	APIKeyHash string
	Model      string
	SessionID  string // explicit client id, or a content hash prefixed with "auto_"
}

// Valid reports whether the key can address a session. Only SessionID is
// required: deployments that do not authenticate a tenant may leave OrgID empty,
// and the model is not part of the identity of a client-supplied session.
func (k Key) Valid() bool { return k.SessionID != "" }

// StorageKey returns a tenant-scoped, fixed-length digest of the key. Backends
// use it as the value of the session_id column so that an explicit session id
// chosen by one tenant cannot collide with (or read) another tenant's session.
//
// The digest is stable across processes and releases; changing its inputs would
// orphan stored sessions, so it is versioned with storageHashDomain.
func (k Key) StorageKey() string {
	h := sha256.New()
	writeField(h, storageHashDomain)
	writeField(h, k.OrgID)
	writeField(h, k.APIKeyHash)
	writeField(h, k.Model)
	writeField(h, k.SessionID)
	return hex.EncodeToString(h.Sum(nil))
}

// ResolveKey derives the conversation key for one request.
//
// Precedence follows plan §6.1:
//  1. a usable explicit session id wins;
//  2. otherwise a stable SHA-256 digest of (org, API key hash, model, first
//     system prompt, first user message) is used;
//  3. an unusable explicit id (empty, too long, control characters) falls back
//     to the digest rather than failing the request.
//
// firstSystem may be empty (protocols without a system prompt); firstUser
// should be the first user-role message of the request as seen by the client.
// The raw API key is never an input: only its hash is mixed into the key.
func ResolveKey(explicit string, orgID, apiKeyHash, model string, firstSystem string, firstUser string) Key {
	k := Key{OrgID: orgID, APIKeyHash: apiKeyHash, Model: model}
	if id, ok := normalizeExplicitSessionID(explicit); ok {
		k.SessionID = id
		return k
	}
	h := sha256.New()
	writeField(h, sessionHashDomain)
	writeField(h, orgID)
	writeField(h, apiKeyHash)
	writeField(h, model)
	writeField(h, firstSystem)
	writeField(h, firstUser)
	k.SessionID = autoSessionPrefix + hex.EncodeToString(h.Sum(nil))
	return k
}

// HashAPIKey returns the lowercase hex SHA-256 digest of a raw API key. It is
// the only supported way to turn a credential into Key.APIKeyHash; callers must
// discard the raw value immediately.
func HashAPIKey(raw string) string {
	h := sha256.New()
	writeField(h, apiKeyHashDomain)
	writeField(h, raw)
	return hex.EncodeToString(h.Sum(nil))
}

// normalizeExplicitSessionID accepts a conservative subset of client-supplied
// ids: printable UTF-8, no control characters, bounded length. Invalid ids are
// reported as not usable so ResolveKey can fall back to the content digest.
func normalizeExplicitSessionID(explicit string) (string, bool) {
	id := strings.TrimSpace(explicit)
	if id == "" || len(id) > maxExplicitSessionIDLen || !utf8.ValidString(id) {
		return "", false
	}
	for _, r := range id {
		if unicode.IsControl(r) || !unicode.IsPrint(r) {
			return "", false
		}
	}
	return id, true
}

// writeField writes one length-prefixed field to h. Length prefixes make the
// digest unambiguous even when a field contains a separator byte.
func writeField(h hash.Hash, s string) {
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(s)))
	_, _ = h.Write(size[:])
	_, _ = io.WriteString(h, s)
}
