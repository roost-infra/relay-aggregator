package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// EnvContextStoreKey is the environment variable holding the base64 AES-256 key.
// The value is a secret: it must never be logged, and the store never includes
// key material in error messages.
const EnvContextStoreKey = "CONTEXT_STORE_KEY"

const (
	// aesKeyLen is the AES-256 key size.
	aesKeyLen = 32
	// nonceLen is the standard GCM nonce size.
	nonceLen = 12
	// cipherVersion prefixes every envelope so the format can be rotated later.
	cipherVersion byte = 1
)

var (
	// ErrMissingKey reports that encryption was requested but no key was
	// configured (CONTEXT_STORE_KEY unset/blank).
	ErrMissingKey = errors.New("store: CONTEXT_STORE_KEY is not set")
	// ErrInvalidKey reports a malformed key (wrong length, bad base64).
	ErrInvalidKey = errors.New("store: invalid AES-256 key")
	// ErrCiphertext reports a blob that is not a valid envelope for this key.
	// The wrapped cause is intentionally not detailed, to avoid an oracle.
	ErrCiphertext = errors.New("store: cannot decrypt ciphertext")
)

// Cipher encrypts and decrypts message content at rest.
//
// Encrypt must be safe for concurrent use and must produce a fresh nonce per
// call; Decrypt must return an error (never partial plaintext) for a tampered or
// foreign blob. Implementations are allowed to return a copy of the input for
// tests (NoopCipher).
type Cipher interface {
	Encrypt(plaintext []byte) ([]byte, error)
	Decrypt(ciphertext []byte) ([]byte, error)
}

// NoopCipher stores content unencrypted. It exists for tests and local
// development only; a production store must never be configured with it.
type NoopCipher struct{}

// Encrypt returns a copy of plaintext.
func (NoopCipher) Encrypt(plaintext []byte) ([]byte, error) {
	out := make([]byte, len(plaintext))
	copy(out, plaintext)
	return out, nil
}

// Decrypt returns a copy of ciphertext.
func (NoopCipher) Decrypt(ciphertext []byte) ([]byte, error) {
	out := make([]byte, len(ciphertext))
	copy(out, ciphertext)
	return out, nil
}

var _ Cipher = NoopCipher{}

// AESCipher is AES-256-GCM content encryption.
//
// Envelope layout: version(1) || nonce(12) || ciphertext || tag(16). A fresh
// random nonce is generated for every Encrypt call. No associated data is used;
// the row identity (session_id, ref) is a primary key and is not needed to
// prevent cross-row substitution because each row is decrypted independently
// and the content is only read back for its own ref.
type AESCipher struct {
	aead cipher.AEAD
}

var _ Cipher = (*AESCipher)(nil)

// NewAESCipher creates an AES-256-GCM cipher from a raw 32-byte key. The key is
// copied; the caller may zero its slice afterwards.
func NewAESCipher(key []byte) (*AESCipher, error) {
	if len(key) != aesKeyLen {
		return nil, fmt.Errorf("%w: want %d bytes, got %d", ErrInvalidKey, aesKeyLen, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidKey, err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("store: create GCM: %w", err)
	}
	return &AESCipher{aead: aead}, nil
}

// NewAESCipherFromBase64 decodes a standard base64 key (as stored in
// CONTEXT_STORE_KEY) and creates the cipher.
func NewAESCipherFromBase64(encoded string) (*AESCipher, error) {
	raw, err := decodeKey(encoded)
	if err != nil {
		return nil, err
	}
	return NewAESCipher(raw)
}

// Encrypt seals plaintext into a versioned nonce-prefixed envelope.
func (c *AESCipher) Encrypt(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, nonceLen)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("store: read nonce: %w", err)
	}
	out := make([]byte, 0, 1+nonceLen+len(plaintext)+c.aead.Overhead())
	out = append(out, cipherVersion)
	out = append(out, nonce...)
	out = c.aead.Seal(out, nonce, plaintext, nil)
	return out, nil
}

// Decrypt opens an envelope produced by Encrypt with the same key.
func (c *AESCipher) Decrypt(ciphertext []byte) ([]byte, error) {
	if len(ciphertext) < 1+nonceLen+c.aead.Overhead() {
		return nil, fmt.Errorf("%w: envelope too short", ErrCiphertext)
	}
	if ciphertext[0] != cipherVersion {
		return nil, fmt.Errorf("%w: unsupported envelope version %d", ErrCiphertext, ciphertext[0])
	}
	nonce := ciphertext[1 : 1+nonceLen]
	sealed := ciphertext[1+nonceLen:]
	plaintext, err := c.aead.Open(nil, nonce, sealed, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: authentication failed", ErrCiphertext)
	}
	return plaintext, nil
}

// NewCipherFromEnv reads CONTEXT_STORE_KEY and returns the AES cipher. A missing
// or malformed key is an error: a production store must fail closed rather than
// write plaintext.
func NewCipherFromEnv() (Cipher, error) {
	return cipherFromEnv(os.Getenv)
}

func cipherFromEnv(getenv func(string) string) (Cipher, error) {
	value := strings.TrimSpace(getenv(EnvContextStoreKey))
	if value == "" {
		return nil, ErrMissingKey
	}
	return NewAESCipherFromBase64(value)
}

func decodeKey(encoded string) ([]byte, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil, fmt.Errorf("%w: empty", ErrInvalidKey)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: not valid base64", ErrInvalidKey)
	}
	if len(raw) != aesKeyLen {
		return nil, fmt.Errorf("%w: want %d decoded bytes, got %d", ErrInvalidKey, aesKeyLen, len(raw))
	}
	return raw, nil
}
