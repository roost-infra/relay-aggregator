package engine

// Historical fold-state reconciliation and snapshot render wiring
// (billion-context src/server/prepare-anthropic.ts + snapshot-render.ts).
//
// The order this file establishes inside Prepare is:
//
//	load state
//	  → reconcileTurn        (native compaction / claim ladder / rewrite marks)
//	  → snapshotView         (outbound prefix from the transcript, live tail)
//	  → processTurn          (kernel pipeline over the view)
//	  → archive + orphan reap (post-turn, so syncBlocks decided first)
//	  → appendTranscript     (this turn's client bytes become rows)
//
// The reference renders before reconciling; here reconciliation runs first
// because this engine re-keys the persisted transcript rows in the same pass
// (the reference's ingest layer does that at observe time). The resulting
// outbound is the same: covered rows never render, churned ids re-anchor, and
// the client's live tail rides verbatim.

import (
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// reconcileMode resolves the configured reconciliation posture.
func (e *Engine) reconcileMode() core.ReconcileMode {
	if e == nil {
		return core.ReconcileRepair
	}
	return core.ResolveReconcileMode(e.cfg.ReconcileMode)
}

// snapshotMode resolves the configured snapshot-render lane mode.
func (e *Engine) snapshotMode() string {
	if e == nil {
		return SnapshotRenderLive
	}
	switch strings.ToLower(strings.TrimSpace(e.cfg.SnapshotRender)) {
	case SnapshotRenderOff:
		return SnapshotRenderOff
	case SnapshotRenderShadow:
		return SnapshotRenderShadow
	default:
		return SnapshotRenderLive
	}
}

// observeReconcile records one reconciliation pass. Only counts are emitted;
// no message text, summary or ref value ever leaves the process.
func (e *Engine) observeReconcile(p *Prepared, result core.ReconcileResult) {
	if e == nil || p == nil {
		return
	}
	event := Event{
		Kind:               EventPrepared,
		Protocol:           string(p.Protocol),
		Model:              p.Model,
		RequestID:          p.RequestID,
		SessionRef:         sessionRef(p.SessionKey),
		Result:             "reconcile:" + string(result.Kind),
		ReconcileKind:      string(result.Kind),
		ReconcileClaims:    result.Claims,
		ReconcileUnmatched: result.Unmatched,
		ReconcileSuspects:  result.IDRewriteSuspects,
		ReapedBlocks:       result.Reaped,
	}
	e.observe(event)
	if result.Kind == core.ReconcileKindNativeCompaction {
		e.observe(Event{
			Kind:       EventPrepared,
			Protocol:   string(p.Protocol),
			Model:      p.Model,
			RequestID:  p.RequestID,
			SessionRef: sessionRef(p.SessionKey),
			Result:     "native_compaction",
		})
		return
	}
	if result.Rewrite.Detected {
		e.observe(Event{
			Kind:       EventPrepared,
			Protocol:   string(p.Protocol),
			Model:      p.Model,
			RequestID:  p.RequestID,
			SessionRef: sessionRef(p.SessionKey),
			Result:     "history_rewrite",
		})
	}
	if result.Rewrite.ChurnExplained {
		e.observe(Event{
			Kind:       EventPrepared,
			Protocol:   string(p.Protocol),
			Model:      p.Model,
			RequestID:  p.RequestID,
			SessionRef: sessionRef(p.SessionKey),
			Result:     "id_churn_adopted",
		})
	}
	if result.EpochConfirmPending {
		e.observe(Event{
			Kind:       EventPrepared,
			Protocol:   string(p.Protocol),
			Model:      p.Model,
			RequestID:  p.RequestID,
			SessionRef: sessionRef(p.SessionKey),
			Result:     "epoch_confirm_pending",
		})
	}
}

// observeSnapshot records one snapshot render (billion-context noteRender /
// legacyFor).
func (e *Engine) observeSnapshot(p *Prepared, view core.SnapshotView, applied bool) {
	if e == nil || p == nil {
		return
	}
	result := "snapshot_render"
	if !view.Rendered {
		result = "snapshot_degrade"
	} else if !applied {
		result = "snapshot_shadow"
	}
	e.observe(Event{
		Kind:                EventPrepared,
		Protocol:            string(p.Protocol),
		Model:               p.Model,
		RequestID:           p.RequestID,
		SessionRef:          sessionRef(p.SessionKey),
		Result:              result,
		SnapshotReason:      view.Reason,
		SnapshotRendered:    view.Rendered,
		SnapshotPrefixRows:  view.PrefixRows,
		SnapshotCoveredRows: view.CoveredRows,
	})
}

// observeOrphanReap records blocks deactivated because their substrate left the
// client history (billion-context reapOrphansLogged, #1206).
func (e *Engine) observeOrphanReap(p *Prepared, reaped []string) {
	if e == nil || p == nil || len(reaped) == 0 {
		return
	}
	e.observe(Event{
		Kind:         EventPrepared,
		Protocol:     string(p.Protocol),
		Model:        p.Model,
		RequestID:    p.RequestID,
		SessionRef:   sessionRef(p.SessionKey),
		Result:       "orphan_reap",
		ReapedBlocks: len(reaped),
	})
}
