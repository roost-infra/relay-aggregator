package core

// The server-side canonical transcript (billion-context's unified transcript,
// read by src/server/snapshot-render.ts).
//
// The transcript is the snapshot-render authority: once a row exists, the
// outbound bytes for it never change, and the ids the kernel assigned at fold
// time survive a client's identity re-mint. Rows are bounded by a byte/message
// budget; rows covered by an active block are never trimmed, because exactly
// those rows are the fold's substrate and reconciliation's matching evidence.

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

// MetaMessageIndex is the core message's source wire-message index. It mirrors
// wire.MetaMsgIndex ("msg_index"); the core cannot import the wire package, so
// the literal is repeated here and the snapshot render rewrites it into a
// transcript-unique composite so rows from different requests can never be
// grouped into one outbound wire message.
const MetaMessageIndex = "msg_index"

// transcriptEpochStride spaces the composite index of each append batch, so a
// row's (batch, index) pair is recoverable and cannot collide with the live
// request's small indices.
const transcriptEpochStride = 1_000_000

// Transcript window defaults. They bound the persisted state size; covered rows
// are exempt from trimming, so a fold's substrate always survives.
const (
	DefaultTranscriptMaxMessages = 4096
	DefaultTranscriptMaxBytes    = 2 << 20
)

// transcriptBudgets resolves the configured window, falling back to defaults.
func transcriptBudgets(cfg Config) (maxMessages int, maxBytes int64) {
	maxMessages = cfg.TranscriptMaxMessages
	if maxMessages <= 0 {
		maxMessages = DefaultTranscriptMaxMessages
	}
	maxBytes = cfg.TranscriptMaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultTranscriptMaxBytes
	}
	return maxMessages, maxBytes
}

// transcriptRowKey is the durable identity a row is addressed by.
func transcriptRowKey(m Message) string { return messageKey(m) }

// transcriptCoveredKeys is the set of real-history ids covered by active
// blocks. These rows are pinned in the window.
func transcriptCoveredKeys(state State) map[string]bool {
	ids := CoveredRealHistoryIDs(state)
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

// AppendTranscript ports the unified-transcript ingest: every message the client
// sent this turn becomes a row (same key ⇒ the row's bytes are replaced in
// place, so one logical message never balloons into a duplicate family), then
// the window is trimmed from the head, never dropping a covered row.
//
// It is pure: state is cloned, never mutated.
func AppendTranscript(state State, messages []Message, cfg Config) State {
	return appendTranscript(state, messages, cfg, false)
}

// AppendTranscriptRefresh is AppendTranscript with row-update permission: rows
// whose bytes changed are re-anchored to the client's newest version. The engine
// uses it only after a render degraded because the client changed content the
// server already held (a genuine edit, not formatting churn), so the snapshot
// lane heals on the next turn instead of degrading forever.
func AppendTranscriptRefresh(state State, messages []Message, cfg Config) State {
	return appendTranscript(state, messages, cfg, true)
}

func appendTranscript(state State, messages []Message, cfg Config, refresh bool) State {
	state = cloneState(state)
	ensureState(&state)
	if len(messages) == 0 {
		return state
	}
	transcript := state.Transcript
	if transcript == nil {
		transcript = &Transcript{}
	}
	rows := transcript.Messages

	index := make(map[string]int, len(rows)+len(messages))
	normIndex := make(map[string]int, len(rows)+len(messages))
	for i := range rows {
		key := transcriptRowKey(rows[i])
		if _, exists := index[key]; exists {
			continue
		}
		index[key] = i
		if norm := NormalizedIdentity(rows[i]); norm != "" {
			if _, exists := normIndex[norm]; !exists {
				normIndex[norm] = i
			}
		}
	}
	coveredNow := transcriptCoveredKeys(state)
	epoch := transcript.Epoch + 1
	added := false
	for _, message := range messages {
		if IsSummaryMessageID(transcriptRowKey(message)) {
			continue
		}
		if message.Role == "" {
			continue
		}
		key := transcriptRowKey(message)
		row := message
		// Rows are the client's own bytes; a citation ref belongs to a render,
		// never to the stored row.
		row.Ref = ""
		if idx, exists := index[key]; exists {
			// Prefix authority: once a row exists its outbound bytes never change,
			// unless the render already degraded and told us the client's content
			// is the truthful version now.
			if !refresh {
				continue
			}
			row.Meta = withTranscriptIndex(row.Meta, rows[idx].Meta)
			rows[idx] = row
			continue
		}
		// A formatting-only re-serialization of a message the server already
		// holds is the SAME row, not a new one (the unified transcript keeps one
		// row per logical message). The normalized identity decides; a covered
		// row stays under its recorded id because reconciliation owns re-keying
		// fold substrate, and appending a twin would render duplicate history.
		if idx, exists := normIndex[NormalizedIdentity(message)]; exists {
			if coveredNow[transcriptRowKey(rows[idx])] || !refresh {
				// Formatting-only churn: the stored row stays canonical, so the
				// rendered prefix is byte-stable across turns.
				continue
			}
			row.Meta = withTranscriptIndex(row.Meta, rows[idx].Meta)
			rows[idx] = row
			index[key] = idx
			continue
		}
		added = true
		local := ""
		if row.Meta != nil {
			local = row.Meta[MetaMessageIndex]
		}
		row.Meta = withTranscriptIndex(row.Meta, nil)
		row.Meta[MetaMessageIndex] = compositeTranscriptIndex(epoch, local)
		index[key] = len(rows)
		if norm := NormalizedIdentity(row); norm != "" {
			normIndex[norm] = len(rows)
		}
		rows = append(rows, row)
	}
	if added {
		transcript.Epoch = epoch
	}

	maxMessages, maxBytes := transcriptBudgets(cfg)
	covered := transcriptCoveredKeys(state)
	var dropped int
	total := transcriptBytes(rows)
	for len(rows) > maxMessages || (total > maxBytes && len(rows) > 1) {
		head := rows[0]
		key := transcriptRowKey(head)
		if covered[key] {
			// The fold's substrate: search for the next trimmable row instead.
			trimmed := false
			for i := 1; i < len(rows); i++ {
				candidate := transcriptRowKey(rows[i])
				if covered[candidate] {
					continue
				}
				total -= transcriptMessageBytes(rows[i])
				rows = append(rows[:i], rows[i+1:]...)
				dropped++
				trimmed = true
				break
			}
			if !trimmed {
				break
			}
			continue
		}
		total -= transcriptMessageBytes(head)
		rows = rows[1:]
		dropped++
	}
	// Removing a middle row invalidates nothing (rows are addressed by key), but
	// the index was only used during the append above.
	transcript.Messages = rows
	transcript.Rows = len(rows)
	transcript.Dropped += dropped
	transcript.Digest = transcriptDigest(rows)
	transcript.UpdatedAt = nowUnix()
	state.Transcript = transcript
	return state
}

// withTranscriptIndex copies a message's meta map and carries over the
// transcript-unique index from a prior row when one exists (re-appending an
// existing identity must not move it between wire-message groups).
func withTranscriptIndex(source map[string]string, prior map[string]string) map[string]string {
	out := make(map[string]string, len(source)+1)
	for key, value := range source {
		out[key] = value
	}
	if prior != nil {
		if index, ok := prior[MetaMessageIndex]; ok {
			out[MetaMessageIndex] = index
		}
	}
	if out[MetaMessageIndex] == "" {
		out[MetaMessageIndex] = "0"
	}
	return out
}

// compositeTranscriptIndex encodes (append batch, request-local index) into one
// integer large enough that a live request's indices can never collide with it.
func compositeTranscriptIndex(epoch int, local string) string {
	parsed := 0
	if local != "" {
		if value, err := strconv.Atoi(local); err == nil && value >= 0 && value < transcriptEpochStride {
			parsed = value
		}
	}
	return strconv.Itoa(epoch*transcriptEpochStride + parsed)
}

// transcriptMessageBytes approximates one row's persisted cost: its text plus
// the retained raw block (tool-use/thinking payloads and image bytes ride there)
// plus a field overhead.
func transcriptMessageBytes(m Message) int64 {
	size := int64(len(m.Text)) + 64
	for key, value := range m.Meta {
		size += int64(len(key)) + int64(len(value)) + 8
	}
	return size
}

func transcriptBytes(rows []Message) int64 {
	var total int64
	for _, row := range rows {
		total += transcriptMessageBytes(row)
	}
	return total
}

// transcriptDigest hashes the row identities so a snapshot is verifiable and a
// byte-stability regression is detectable from state alone.
func transcriptDigest(rows []Message) string {
	hash := sha256.New()
	for _, row := range rows {
		_, _ = hash.Write([]byte(transcriptRowKey(row)))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(IdentitySig(row)))
		_, _ = hash.Write([]byte{1})
	}
	return hex.EncodeToString(hash.Sum(nil)[:16])
}

// transcriptRowIndex maps a row key to its position. Later duplicates win (the
// newest observation of a key), matching the append-in-place ingest.
func transcriptRowIndex(rows []Message) map[string]int {
	index := make(map[string]int, len(rows))
	for i := range rows {
		index[transcriptRowKey(rows[i])] = i
	}
	return index
}

// SetTranscriptInputTokens records the last measured upstream input_tokens on
// the transcript snapshot (billion-context session.stats.lastInputTokens).
func SetTranscriptInputTokens(state State, tokens int64) State {
	state = cloneState(state)
	if state.Transcript == nil {
		state.Transcript = &Transcript{}
	}
	state.Transcript.InputTokens = tokens
	return state
}

// rekeyTranscript applies reconciliation claims to the transcript rows: a
// covered id that churned onto a new inbound id replaces the row's identity (and
// bytes) in place, and a one-to-many claim (a merged core standing in for a
// reasoning+text pair) splits the row. Row order is preserved, so the positional
// backbone stays meaningful.
//
// Claims whose targets are absent from `incoming` are ignored: the rewrite is
// only applied where the evidence actually exists.
func rekeyTranscript(transcript *Transcript, claims map[string][]string, incoming map[string]Message) {
	if transcript == nil || len(transcript.Messages) == 0 || len(claims) == 0 {
		return
	}
	rows := transcript.Messages
	out := make([]Message, 0, len(rows)+len(claims))
	present := make(map[string]bool, len(rows))
	for _, row := range rows {
		present[transcriptRowKey(row)] = true
	}
	for _, row := range rows {
		key := transcriptRowKey(row)
		targets, claimed := claims[key]
		if !claimed || len(targets) == 0 {
			out = append(out, row)
			continue
		}
		// Drop the old identity; the surviving ids are the claimed targets.
		present[key] = false
		added := false
		seen := make(map[string]bool, len(targets))
		for _, target := range targets {
			if target == "" || seen[target] {
				continue
			}
			seen[target] = true
			if present[target] {
				// A row for this identity already exists further down; do not
				// duplicate it.
				continue
			}
			message, ok := incoming[target]
			if !ok {
				// No bytes for the target this pass: keep the old row so the
				// substrate is not lost.
				continue
			}
			message.Ref = ""
			message.RawID = target
			// The row keeps its transcript-unique wire group across the re-key.
			message.Meta = withTranscriptIndex(message.Meta, row.Meta)
			out = append(out, message)
			present[target] = true
			added = true
		}
		if !added {
			out = append(out, row)
		}
	}
	// Dedupe by key, keeping the first occurrence (positional stability).
	deduped := make([]Message, 0, len(out))
	seenKey := make(map[string]bool, len(out))
	for _, row := range out {
		key := transcriptRowKey(row)
		if seenKey[key] {
			continue
		}
		seenKey[key] = true
		deduped = append(deduped, row)
	}
	transcript.Messages = deduped
	transcript.Rows = len(deduped)
	transcript.Digest = transcriptDigest(deduped)
}

// RekeyTranscript is the exported form used by the engine/tests.
func RekeyTranscript(state State, claims map[string][]string, incoming map[string]Message) State {
	state = cloneState(state)
	if state.Transcript != nil {
		rekeyTranscript(state.Transcript, claims, incoming)
	}
	return state
}

// incomingByKey indexes messages by their durable key.
func incomingByKey(messages []Message) map[string]Message {
	out := make(map[string]Message, len(messages))
	for _, message := range messages {
		key := messageKey(message)
		if key == "" {
			continue
		}
		out[key] = message
	}
	return out
}

// MessageKeys returns the durable key of every message, in order.
func MessageKeys(messages []Message) []string {
	out := make([]string, len(messages))
	for i, message := range messages {
		out[i] = messageKey(message)
	}
	return out
}
