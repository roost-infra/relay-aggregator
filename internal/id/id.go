// Package id generates the identifiers used by relay-aggregator.
//
// Identifiers are RFC 9562 UUID version 7 strings (time ordered, random suffix).
// They are opaque: nothing in the service parses them, and they are never used
// as an upstream idempotency key.
package id

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

// NewUUIDv7 returns a new UUIDv7 string in canonical lowercase form.
//
// A failure of crypto/rand is unrecoverable for the caller: generating a
// colliding identifier would corrupt idempotency and billing. The function
// panics instead of returning an error with a predictable fallback.
func NewUUIDv7() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("id: crypto/rand failed: " + err.Error())
	}

	ms := uint64(time.Now().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)

	// version 7 (high nibble of byte 6) and variant 10 (high bits of byte 8).
	b[6] = (b[6] & 0x0f) | 0x70
	b[8] = (b[8] & 0x3f) | 0x80

	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
	return string(out[:])
}

// NewRequestID returns the identifier of one downstream request.
func NewRequestID() string { return NewUUIDv7() }

// NewAttemptID returns the identifier of one upstream attempt.
func NewAttemptID() string { return NewUUIDv7() }

// NewSettlementID returns the identifier of one downstream settlement record.
func NewSettlementID() string { return NewUUIDv7() }
