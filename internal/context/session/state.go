package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// CurrentSchemaVersion is the newest core.State JSON schema this build can
// read and write. EncodeState always stamps it; DecodeState rejects states from
// a newer build instead of silently misinterpreting fields it does not know.
//
// It is aliased to core.SchemaVersion so the wire (de)serializer and the
// in-memory kernel can never disagree about what "current" means. Schema v2 is
// additive: every field v2 introduced (Usage, SystemAnchors, CacheMarks,
// LastComposition/LastRanges, Transcript, Lineage, compaction bookkeeping,
// DeadRefs) carries a zero value that is valid for a v1 state, so decoding a v1
// blob is a plain json.Unmarshal followed by a version stamp. Schema v3 is the
// same shape: the trigger/economics fields on State.Nudge all carry omitempty
// and a zero value that is valid for a v2 state (and for a fresh session). No
// field was renamed or retyped; that is what keeps the upgrade lossless.
const CurrentSchemaVersion = core.SchemaVersion

// ErrUnsupportedSchemaVersion reports a state blob written by a newer build
// (or a corrupt negative version). Callers should treat it like a cache miss /
// fail-open condition: skip compression for the request, do not crash.
var ErrUnsupportedSchemaVersion = errors.New("session: unsupported state schema version")

// EncodeState marshals st to JSON and stamps the current schema version. The
// input is taken by value and is not modified.
//
// A state that already carries a version newer than this build is rejected:
// re-stamping it would silently drop fields the newer writer expected to
// persist. This mirrors DecodeState's forward-compatibility rule.
func EncodeState(st core.State) ([]byte, error) {
	if st.SchemaVersion < 0 || st.SchemaVersion > CurrentSchemaVersion {
		return nil, fmt.Errorf("%w: got %d, this build supports <= %d",
			ErrUnsupportedSchemaVersion, st.SchemaVersion, CurrentSchemaVersion)
	}
	st.SchemaVersion = CurrentSchemaVersion
	data, err := json.Marshal(st)
	if err != nil {
		return nil, fmt.Errorf("session: encode state: %w", err)
	}
	return data, nil
}

// DecodeState unmarshals a state blob and validates its schema version.
//
// A zero or missing version is accepted as the current schema (there is only one
// encoding so far) and normalised to CurrentSchemaVersion. A version greater
// than CurrentSchemaVersion, or a negative one, returns an error wrapping
// ErrUnsupportedSchemaVersion so callers can distinguish "newer build wrote
// this" from "the bytes are not JSON".
func DecodeState(data []byte) (core.State, error) {
	var st core.State
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return core.State{}, errors.New("session: decode state: empty state")
	}
	if err := json.Unmarshal(trimmed, &st); err != nil {
		return core.State{}, fmt.Errorf("session: decode state: %w", err)
	}
	if st.SchemaVersion < 0 || st.SchemaVersion > CurrentSchemaVersion {
		return core.State{}, fmt.Errorf("%w: got %d, this build supports <= %d",
			ErrUnsupportedSchemaVersion, st.SchemaVersion, CurrentSchemaVersion)
	}
	st.SchemaVersion = CurrentSchemaVersion
	return st, nil
}
