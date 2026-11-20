package acp

// Ports src/external-summary-marker.ts: the display-only marker that tags
// compression blocks whose summaries were written by the configured external
// summary chain. The marker is never parsed by the kernel.

import "strings"

// ExternalSummaryCallIDPrefix mirrors EXTERNAL_SUMMARY_CALL_ID_PREFIX.
const ExternalSummaryCallIDPrefix = "external-summary-"

// NewExternalCallID mirrors newExternalCallId (randomUUID semantics; the exact
// v4 layout is preserved).
func NewExternalCallID() string {
	return ExternalSummaryCallIDPrefix + randomUUIDv4()
}

// IsExternalSummaryBlock mirrors isExternalSummaryBlock (display-only).
func IsExternalSummaryBlock(compressCallID *string) bool {
	if compressCallID == nil {
		return false
	}
	return strings.HasPrefix(*compressCallID, ExternalSummaryCallIDPrefix)
}
