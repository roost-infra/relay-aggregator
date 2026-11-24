package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// ProcessOutbox drains up to limit due outbox rows and returns how many rows
// it acted on. A platform failure does not stop the batch: the row is either
// rescheduled with an exponential backoff or moved to terminal_failed with a
// reconciliation item, and the next row is processed. Only a store error
// aborts the batch.
//
// When there is nothing due it returns ErrOutboxDrained so a worker loop can
// distinguish "idle" from "processed nothing".
//
// Two workers may process the same row concurrently. Correctness relies on the
// platform deduplicating by idempotency key plus the store's settlement unique
// constraint: both acknowledgements are idempotent.
func (s *service) ProcessOutbox(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = DefaultOutboxBatch
	}
	now := s.clock.Now()
	items, err := s.store.PendingOutbox(ctx, now, limit)
	if err != nil {
		return 0, fmt.Errorf("billing: read pending outbox: %w", err)
	}
	if len(items) == 0 {
		return 0, ErrOutboxDrained
	}

	processed := 0
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return processed, err
		}
		if err := s.processOutboxItem(ctx, item); err != nil {
			return processed, err
		}
		processed++
	}
	s.reportBacklog(ctx)
	return processed, nil
}

func (s *service) processOutboxItem(ctx context.Context, item usage.OutboxItem) error {
	switch item.Op {
	case usage.OutboxOpSettle:
		return s.processSettleItem(ctx, item)
	case usage.OutboxOpRelease:
		return s.processReleaseItem(ctx, item)
	default:
		return s.failOutboxTerminal(ctx, item, usage.ReconcileUnknownCost, "", "unknown outbox op "+string(item.Op))
	}
}

func (s *service) processSettleItem(ctx context.Context, item usage.OutboxItem) error {
	request := SettleRequest{
		RequestID:      item.RequestID,
		SettlementID:   item.SettlementID,
		IdempotencyKey: item.IdempotencyKey,
		ReservationID:  item.ReservationID,
		Currency:       item.Currency,
		UsageStatus:    "known",
		ToolCharges:    item.ToolCharges,
		Compression:    item.Compression,
		Usage:          item.Usage,
		V2:             item.SettleV2,
	}
	if item.AmountMinor != nil {
		request.AmountMinor = *item.AmountMinor
	}
	result, err := s.platform.Settle(ctx, request)
	if err == nil {
		if !operationSucceeded(item.Op, result) {
			return s.failOutboxTerminal(ctx, item, usage.ReconcileAmountConflict, "", "settle returned a non-success status "+result.Status)
		}
		return s.ackSettle(ctx, item)
	}

	if terminal, kind := terminalOutboxFailure(err); terminal {
		return s.failOutboxTerminal(ctx, item, kind, platformErrorCode(err), describePlatformError(err))
	}
	return s.failOutboxRetry(ctx, item, err)
}

func (s *service) processReleaseItem(ctx context.Context, item usage.OutboxItem) error {
	_, err := s.platform.Release(ctx, ReleaseRequest{
		RequestID:      item.RequestID,
		IdempotencyKey: item.IdempotencyKey,
		ReservationID:  item.ReservationID,
	})
	if err == nil {
		return s.ackRelease(ctx, item)
	}
	if terminal, kind := terminalOutboxFailure(err); terminal {
		return s.failOutboxTerminal(ctx, item, kind, platformErrorCode(err), describePlatformError(err))
	}
	return s.failOutboxRetry(ctx, item, err)
}

// terminalOutboxFailure reports whether a platform error means the operation
// will never succeed without human repair. Rejections, conflicts, expired
// reservations and duplicate/bad idempotency state become reconciliation items.
// Unauthorized is deliberately treated as retryable: it is an adapter
// configuration failure, not a business rejection, and retrying with the same
// key cannot duplicate an effect.
func terminalOutboxFailure(err error) (bool, string) {
	perr, ok := asPlatformError(err)
	if !ok {
		return false, ""
	}
	// Billing V2 transition-period mismatches are terminal and get their own
	// reconciliation kind: the row must not be re-forwarded with the same key
	// (the console rolled the transaction back and did not charge).
	switch perr.Code {
	case CodeAmountMismatch:
		return true, usage.ReconcileAmountMismatch
	case CodePriceVersionMismatch:
		return true, usage.ReconcilePriceVersionMismatch
	}
	switch perr.Kind {
	case PlatformKindRejected:
		return true, usage.ReconcileAmountConflict
	case PlatformKindConflict:
		return true, usage.ReconcileAmountConflict
	case PlatformKindExpired:
		return true, usage.ReconcileReservationExpired
	default:
		return false, ""
	}
}

func (s *service) ackSettle(ctx context.Context, item usage.OutboxItem) error {
	now := s.clock.Now()
	err := s.store.Commit(ctx, func(tx usage.Tx) error {
		request, ok, err := tx.GetRequest(item.RequestID)
		if err != nil {
			return err
		}
		if ok {
			switch request.State {
			case usage.RequestSettled:
				// Another worker already confirmed the settlement.
			case usage.RequestSettlePending, usage.RequestSettleUnknown:
				request.State = usage.RequestSettled
				request.ChargeStatus = usage.ChargeSettled
				request.ErrorCode = ""
				if request.DownstreamRevenueMinor == nil && item.AmountMinor != nil {
					amount := *item.AmountMinor
					request.DownstreamRevenueMinor = &amount
				}
				request.UpdatedAt = now
				if err := tx.PutRequest(request); err != nil {
					return err
				}
			default:
				// The platform confirmed a settlement for a request that is no
				// longer in the settle leg of the state machine. Keep the fact
				// for reconciliation instead of forcing an illegal transition.
				if err := tx.PutReconciliation(usage.ReconciliationItem{
					RequestID: item.RequestID,
					Kind:      usage.ReconcileLateSettlement,
					Detail:    "settlement acked while request state was " + string(request.State),
					CreatedAt: now,
				}); err != nil {
					return err
				}
			}
		}
		return tx.AckOutbox(item.IdempotencyKey)
	})
	if err != nil {
		return fmt.Errorf("billing: ack settle outbox: %w", err)
	}
	return nil
}

func (s *service) ackRelease(ctx context.Context, item usage.OutboxItem) error {
	now := s.clock.Now()
	err := s.store.Commit(ctx, func(tx usage.Tx) error {
		request, ok, err := tx.GetRequest(item.RequestID)
		if err != nil {
			return err
		}
		if ok {
			switch request.State {
			case usage.RequestReleased:
				// Another worker already confirmed the release.
			case usage.RequestReleasePending, usage.RequestReleaseUnknown:
				request.State = usage.RequestReleased
				request.ChargeStatus = usage.ChargeReleased
				request.UpdatedAt = now
				if err := tx.PutRequest(request); err != nil {
					return err
				}
			default:
				if err := tx.PutReconciliation(usage.ReconciliationItem{
					RequestID: item.RequestID,
					Kind:      usage.ReconcileUnknownCost,
					Detail:    "release acked while request state was " + string(request.State),
					CreatedAt: now,
				}); err != nil {
					return err
				}
			}
		}
		return tx.AckOutbox(item.IdempotencyKey)
	})
	if err != nil {
		return fmt.Errorf("billing: ack release outbox: %w", err)
	}
	return nil
}

func (s *service) failOutboxTerminal(ctx context.Context, item usage.OutboxItem, kind, code, detail string) error {
	if detail == "" {
		detail = "platform permanently rejected the outbox operation"
	}
	now := s.clock.Now()
	err := s.store.Commit(ctx, func(tx usage.Tx) error {
		request, ok, err := tx.GetRequest(item.RequestID)
		if err != nil {
			return err
		}
		if ok {
			switch request.State {
			case usage.RequestSettlePending:
				request.State = usage.RequestSettleUnknown
			case usage.RequestReleasePending:
				request.State = usage.RequestReleaseUnknown
			case usage.RequestSettleUnknown, usage.RequestReleaseUnknown, usage.RequestSettled, usage.RequestReleased:
				// already terminal for this leg
			default:
				// no legal transition; record the item only
			}
			if request.State == usage.RequestSettleUnknown || request.State == usage.RequestReleaseUnknown {
				request.ChargeStatus = usage.ChargePendingReconciliation
				request.UpdatedAt = now
				if err := tx.PutRequest(request); err != nil {
					return err
				}
			}
			// A settle amount is only written on a confirmed settlement; a
			// failed one leaves DownstreamRevenueMinor empty, never zero.
		}
		if kind == "" {
			kind = usage.ReconcileUnknownCost
		}
		if err := tx.PutReconciliation(usage.ReconciliationItem{
			RequestID: item.RequestID,
			Kind:      kind,
			Detail:    detail,
			CreatedAt: now,
		}); err != nil {
			return err
		}
		return tx.FailOutbox(item.IdempotencyKey, true, detail, time.Time{})
	})
	if err != nil {
		return fmt.Errorf("billing: terminal outbox failure: %w", err)
	}

	s.logger.Log(ctx, observability.LevelWarn, "billing: outbox operation needs reconciliation", observability.Fields{
		RequestID:   item.RequestID,
		Status:      string(item.Op),
		Result:      "reconciliation",
		ErrorCode:   code,
		Currency:    item.Currency,
		AmountMinor: item.AmountMinor,
	})
	return nil
}

func (s *service) failOutboxRetry(ctx context.Context, item usage.OutboxItem, cause error) error {
	now := s.clock.Now()
	detail := describePlatformError(cause)
	next := now.Add(s.backoffFor(item.Attempts))
	err := s.store.Commit(ctx, func(tx usage.Tx) error {
		return tx.FailOutbox(item.IdempotencyKey, false, detail, next)
	})
	if err != nil {
		return fmt.Errorf("billing: reschedule outbox: %w", err)
	}
	return nil
}

// backoffFor returns base * 2^attempts capped at retryMax.
func (s *service) backoffFor(attempts int) time.Duration {
	delay := s.retryBase
	for i := 0; i < attempts; i++ {
		if delay >= s.retryMax/2 {
			return s.retryMax
		}
		delay *= 2
	}
	if delay > s.retryMax {
		return s.retryMax
	}
	return delay
}

func (s *service) reportBacklog(ctx context.Context) {
	counts, err := s.store.Counts(ctx)
	if err != nil {
		return
	}
	s.metrics.OutboxPending(counts.OutboxPending)
	s.metrics.ReconciliationPending(counts.ReconciliationPending)
}

// operationSucceeded reports whether a platform result is a positive
// acknowledgement. The simulated platform returns status "succeeded" from the
// operation query and "settled"/"released" from the mutating calls; an empty
// status on a 2xx response is also accepted because the HTTP contract does not
// require a body.
func operationSucceeded(op usage.OutboxOp, result OperationResult) bool {
	if !result.Found && result.Status == "" {
		return false
	}
	switch strings.ToLower(result.Status) {
	case "", "ok", "succeeded", "settled", "released", "captured", "completed":
		return true
	case "pending", "unknown", "processing":
		return false
	default:
		// For a release acknowledgement any positive status is enough; a
		// settle is only acknowledged by a success-shaped status above.
		return false
	}
}

// platformErrorCode returns the small stable platform error code used in
// Request.ErrorCode and reconciliation details. It never contains a secret.
func platformErrorCode(err error) string {
	if perr, ok := asPlatformError(err); ok {
		if perr.Code != "" {
			return perr.Code
		}
		return string(perr.Kind)
	}
	return ""
}

func describePlatformError(err error) string {
	var perr *PlatformError
	if errors.As(err, &perr) {
		message := "platform " + string(perr.Kind)
		if perr.Code != "" {
			message += " (" + perr.Code + ")"
		}
		if perr.Message != "" {
			message += ": " + perr.Message
		}
		return message
	}
	return "platform call failed: " + err.Error()
}
