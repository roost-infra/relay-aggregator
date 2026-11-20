package engine

import (
	"context"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// DecisionOutcome is one side-channel decision round's result. The distinction
// between a parsed "no" and a hard failure matters: a parsed answer (either
// way) resets the ladder (src/nudge-decide.ts recordDecision(ok=true)), while
// only a hard failure increments it. A "no" is also the model exercising its
// veto, so it must not feed the self-heal idle streak (no nudge was injected
// into the main request).
type DecisionOutcome int

const (
	// DecisionYes is a parsed affirmative answer.
	DecisionYes DecisionOutcome = iota
	// DecisionNo is a parsed negative answer (a legitimate veto).
	DecisionNo
	// DecisionFailed is a hard failure: timeout, transport error, empty or
	// unparseable answer.
	DecisionFailed
)

// RecordDecisionOutcome persists one decision round's result into the session's
// consecutive-failure ladder and updates the in-memory Prepared state. The
// store is re-read under the per-session lock and only the ladder fields are
// changed, so a concurrent settlement's usage meter is never clobbered.
//
// Failures are best-effort: a store error is returned for logging but the
// caller must not fail the user request because of it.
func (e *Engine) RecordDecisionOutcome(ctx context.Context, p *Prepared, outcome DecisionOutcome) error {
	if e == nil || e.store == nil || p == nil || p.Shadow {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ok := outcome != DecisionFailed
	core.RecordDecisionOutcome(&p.State.Nudge, ok)
	if outcome == DecisionNo {
		// The veto round carried no nudge into the main request: it is not an
		// idle/nudge-active round for the self-heal streak.
		p.State.Nudge.LastNudgeShownTokens = 0
	}

	unlock, err := e.store.Lock(ctx, p.SessionKey, e.cfg.StoreTTL)
	if err != nil {
		return err
	}
	defer unlock()
	state, found, loadErr := e.store.Load(ctx, p.SessionKey)
	if loadErr != nil {
		return loadErr
	}
	if !found {
		state = p.State
	}
	core.RecordDecisionOutcome(&state.Nudge, ok)
	if outcome == DecisionNo {
		state.Nudge.LastNudgeShownTokens = 0
	}
	if saveErr := e.store.Save(ctx, p.SessionKey, state, e.cfg.StoreTTL); saveErr != nil {
		return saveErr
	}
	p.State = state
	return nil
}

// ConsumeDecisionFallback resets the ladder after the advisory fallback fired
// (src/nudge-decide.ts consumeFallback), so the next failures start a fresh
// streak.
func (e *Engine) ConsumeDecisionFallback(ctx context.Context, p *Prepared) error {
	if e == nil || p == nil {
		return nil
	}
	core.ConsumeDecisionFallback(&p.State.Nudge)
	if e.store == nil || p.Shadow {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, err := e.store.Lock(ctx, p.SessionKey, e.cfg.StoreTTL)
	if err != nil {
		return err
	}
	defer unlock()
	state, found, loadErr := e.store.Load(ctx, p.SessionKey)
	if loadErr != nil {
		return loadErr
	}
	if !found {
		state = p.State
	}
	core.ConsumeDecisionFallback(&state.Nudge)
	if saveErr := e.store.Save(ctx, p.SessionKey, state, e.cfg.StoreTTL); saveErr != nil {
		return saveErr
	}
	p.State = state
	return nil
}
