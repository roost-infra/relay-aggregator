package engine

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// Cache-prefix stability instrumentation (billion-context #1637 /
// prepare-anthropic.ts cache marks).
//
// The provider caches an exact byte prefix. A fold round rewrites the body at
// the fold anchor, so the ONLY way the next stateless reuse turn can read the
// fold round's cache is for the two bodies to agree byte-for-byte on their
// stable prefix — system, the client's tools, and every message before the
// first ephemeral note / fold anchor — with the same cache_control breakpoints
// on the same messages. This file records that shape for every rendered main
// body without ever touching prompt content.
//
// Diagnostics are content-free: sha256 hashes, counts, roles, sizes and
// positions only. Set CONTEXT_DEBUG_PREFIX to surface them at info level; they
// are otherwise emitted at debug.

// PrefixStage names the render site that produced a body.
const (
	prefixStagePrepare       = "prepare"
	prefixStageDirective     = "directive"
	prefixStageAdvisory      = "advisory"
	prefixStageToolRound     = "tool_round"
	prefixStageFoldFinal     = "fold_final"
	prefixStageCompressedEnd = "compressed_end"
	prefixStageNoCompression = "no_compression"
	prefixStagePreflight     = "preflight"
)

// prefixDiagFor renders the diagnostics of one main body.
func prefixDiagFor(protocol core.Protocol, body []byte) (wire.PrefixDiag, error) {
	return wire.PrefixDiagOf(protocol, body)
}

// comparePrefixBodies compares two rendered main bodies for the same session
// and returns the content-free first-divergence report.
func comparePrefixBodies(protocol core.Protocol, a, b []byte) (wire.PrefixDiff, error) {
	left, err := prefixDiagFor(protocol, a)
	if err != nil {
		return wire.PrefixDiff{}, fmt.Errorf("engine: prefix diag (fold): %w", err)
	}
	right, err := prefixDiagFor(protocol, b)
	if err != nil {
		return wire.PrefixDiff{}, fmt.Errorf("engine: prefix diag (reuse): %w", err)
	}
	return wire.ComparePrefixes(left, right), nil
}

// observePrefix emits one content-free prefix record for a rendered main body.
func (e *Engine) observePrefix(p *Prepared, stage string, body []byte) {
	if e == nil || p == nil || len(body) == 0 {
		return
	}
	diag, err := prefixDiagFor(p.Protocol, body)
	if err != nil {
		return
	}
	marks := make([]string, 0, len(diag.CacheMarkPositions))
	for _, position := range diag.CacheMarkPositions {
		marks = append(marks, strconv.Itoa(position))
	}
	e.observe(Event{
		Kind:               EventPrepared,
		Protocol:           string(p.Protocol),
		Model:              p.Model,
		RequestID:          p.RequestID,
		SessionRef:         sessionRef(p.SessionKey),
		Result:             "prefix_" + stage,
		PrefixHash:         diag.StablePrefixHash,
		FullPrefixHash:     diag.FullHash,
		StableMessages:     diag.StableMessages,
		TotalMessages:      diag.TotalMessages,
		CacheMarkPositions: strings.Join(marks, ","),
		SystemCached:       diag.SystemCached,
		ToolsCached:        diag.ToolsCached,
		BodyBytes:          int64(diag.Bytes),
	})
}

// recordFoldSeam stores the content-free fingerprint of the fold round's body on
// the session state so the next prepared turn can compare against it.
func (e *Engine) recordFoldSeam(p *Prepared, body []byte) {
	if e == nil || p == nil || len(body) == 0 {
		return
	}
	diag, err := prefixDiagFor(p.Protocol, body)
	if err != nil {
		return
	}
	p.State.FoldSeam = &core.FoldSeam{
		Protocol:           string(p.Protocol),
		SystemHash:         diag.SystemHash,
		ToolsHash:          diag.ToolsHash,
		StablePrefixHash:   diag.StablePrefixHash,
		FullHash:           diag.FullHash,
		StableMessages:     diag.StableMessages,
		MessageHashes:      append([]string(nil), diag.MessageHashes...),
		MessageRoles:       append([]string(nil), diag.MessageRoles...),
		MessageBytes:       append([]int(nil), diag.MessageBytes...),
		CacheMarkPositions: append([]int(nil), diag.CacheMarkPositions...),
		Turn:               p.State.Nudge.TurnIndex,
	}
}

// observeFoldSeam compares this turn's rendered main body against the fold
// round that preceded it, records the content-free first divergence, and clears
// the seam (one comparison per fold).
func (e *Engine) observeFoldSeam(p *Prepared, body []byte) {
	if e == nil || p == nil || p.State.FoldSeam == nil || len(body) == 0 {
		return
	}
	seam := p.State.FoldSeam
	p.State.FoldSeam = nil
	diag, err := prefixDiagFor(p.Protocol, body)
	if err != nil {
		return
	}
	shared := 0
	firstDiff := -1
	role := ""
	foldBytes, reuseBytes := 0, 0
	limit := len(seam.MessageHashes)
	if len(diag.MessageHashes) < limit {
		limit = len(diag.MessageHashes)
	}
	for i := 0; i < limit; i++ {
		if seam.MessageHashes[i] != diag.MessageHashes[i] {
			firstDiff = i
			if i < len(seam.MessageRoles) {
				role = seam.MessageRoles[i]
			}
			if i < len(seam.MessageBytes) {
				foldBytes = seam.MessageBytes[i]
			}
			if i < len(diag.MessageBytes) {
				reuseBytes = diag.MessageBytes[i]
			}
			break
		}
		shared++
	}
	if firstDiff < 0 && len(seam.MessageHashes) != len(diag.MessageHashes) {
		firstDiff = limit
		if limit < len(seam.MessageRoles) {
			role = seam.MessageRoles[limit]
			foldBytes = seam.MessageBytes[limit]
		} else if limit < len(diag.MessageRoles) {
			role = diag.MessageRoles[limit]
			reuseBytes = diag.MessageBytes[limit]
		}
	}
	stableMatched := seam.SystemHash == diag.SystemHash &&
		seam.ToolsHash == diag.ToolsHash &&
		seam.StablePrefixHash == diag.StablePrefixHash
	result := "prefix_seam_match"
	if !stableMatched || firstDiff >= 0 && firstDiff < seam.StableMessages {
		result = "prefix_seam_mismatch"
	}
	seamMarks := make([]string, 0, len(seam.CacheMarkPositions))
	for _, position := range seam.CacheMarkPositions {
		seamMarks = append(seamMarks, strconv.Itoa(position))
	}
	reuseMarks := make([]string, 0, len(diag.CacheMarkPositions))
	for _, position := range diag.CacheMarkPositions {
		reuseMarks = append(reuseMarks, strconv.Itoa(position))
	}
	e.observe(Event{
		Kind:                   EventPrepared,
		Protocol:               string(p.Protocol),
		Model:                  p.Model,
		RequestID:              p.RequestID,
		SessionRef:             sessionRef(p.SessionKey),
		Result:                 result,
		FoldReused:             p.ReusedFold,
		FoldSeamCompared:       true,
		FoldSeamStable:         stableMatched,
		FoldSeamStableMessages: seam.StableMessages,
		FoldSeamFirstDiff:      firstDiff,
		FoldSeamRole:           role,
		FoldSeamFoldBytes:      foldBytes,
		FoldSeamReuseBytes:     reuseBytes,
		FoldSeamShared:         shared,
		FoldSeamFoldMarks:      strings.Join(seamMarks, ","),
		FoldSeamReuseMarks:     strings.Join(reuseMarks, ","),
	})
}
