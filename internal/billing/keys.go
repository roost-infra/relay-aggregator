package billing

import "strconv"

// Idempotency key prefixes from docs/billing-state-machine.md. Every platform
// mutating call carries one of these keys; the platform is expected to return
// the first result for a repeated key.
const (
	keyPrefixReserve = "reserve:"
	keyPrefixSettle  = "settle:"
	keyPrefixRelease = "release:"
	keyPrefixAdjust  = "adjust:"
)

// IdempotencyKeyReserve returns the reservation key of one downstream request.
func IdempotencyKeyReserve(requestID string) string {
	return keyPrefixReserve + requestID
}

// IdempotencyKeySettle returns the settlement key of one downstream request.
func IdempotencyKeySettle(requestID string) string {
	return keyPrefixSettle + requestID
}

// IdempotencyKeyRelease returns the release key of one downstream request.
func IdempotencyKeyRelease(requestID string) string {
	return keyPrefixRelease + requestID
}

// IdempotencyKeyAdjust returns the key of the seq-th manual adjustment of one
// request. Adjustments are a data contract only: this package never issues
// them automatically, because a confirmed amount is never mutated in place.
func IdempotencyKeyAdjust(requestID string, seq int) string {
	return keyPrefixAdjust + requestID + ":" + strconv.Itoa(seq)
}
