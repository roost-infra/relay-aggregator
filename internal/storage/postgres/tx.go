package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// Commit runs fn against a real database transaction. Every write made through
// the transaction is committed together, or rolled back when fn returns an
// error (or panics). A failed Commit leaves no partial rows behind, which is
// what the outbox + request-state atomicity depends on.
func (s *Store) Commit(ctx context.Context, fn func(usage.Tx) error) (err error) {
	if fn == nil {
		return errors.New("postgres: nil transaction function")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin: %w", err)
	}
	defer func() {
		if r := recover(); r != nil {
			_ = tx.Rollback(ctx)
			panic(r)
		}
		if err != nil {
			_ = tx.Rollback(ctx)
		}
	}()

	if err = fn(&pgTx{store: s, tx: tx, ctx: ctx}); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: commit: %w", err)
	}
	return nil
}

// pgTx is the usage.Tx implementation bound to one pgx transaction and to the
// context of the Commit call (usage.Tx methods carry no context of their own).
type pgTx struct {
	store *Store
	tx    pgx.Tx
	ctx   context.Context
}

var _ usage.Tx = (*pgTx)(nil)

// GetRequest reads a request inside the transaction and takes a row lock, so
// the later PutRequest cannot lose a concurrent state change. A missing row is
// reported as (zero, false, nil), matching MemoryStore.
func (t *pgTx) GetRequest(requestID string) (usage.Request, bool, error) {
	r, err := scanRequest(t.tx.QueryRow(t.ctx, selectRequestForUpdateSQL, requestID))
	if errors.Is(err, pgx.ErrNoRows) {
		return usage.Request{}, false, nil
	}
	if err != nil {
		return usage.Request{}, false, err
	}
	return r, true, nil
}

// PutRequest validates and writes one request row inside the transaction. It
// rejects a missing request, a changed request id and any state transition not
// allowed by usage.CanTransition, before anything is written.
func (t *pgTx) PutRequest(r usage.Request) error {
	current, ok, err := t.GetRequest(r.RequestID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: request %s", usage.ErrNotFound, r.RequestID)
	}
	if r.RequestID != current.RequestID {
		return fmt.Errorf("%w: request id must not change", usage.ErrConflict)
	}
	if r.State != current.State && !usage.CanTransition(current.State, r.State) {
		return fmt.Errorf("%w: %s -> %s", usage.ErrInvalidTransition, current.State, r.State)
	}
	// Keep updated_at monotonic, like MemoryStore: a caller that does not set
	// it (or sets it before the stored value) gets the store clock.
	if r.UpdatedAt.IsZero() || r.UpdatedAt.Before(current.UpdatedAt) {
		r.UpdatedAt = writeTime(t.store.now())
	}
	_, err = t.tx.Exec(t.ctx, updateRequestSQL, requestArgs(r)...)
	return mapError(err)
}

// AppendAttempt inserts one attempt fact inside the transaction. A missing
// request is a foreign-key violation mapped to usage.ErrNotFound.
func (t *pgTx) AppendAttempt(a usage.Attempt) error {
	_, err := t.tx.Exec(t.ctx, insertAttemptSQL, attemptArgs(a)...)
	return mapError(err)
}

// PutSettlement inserts one settlement. settlement_id, idempotency_key and
// request_id are unique, so a duplicate returns usage.ErrAlreadyExists. This is
// the local guard that prevents a second settlement for the same request even
// when two outbox workers race.
func (t *pgTx) PutSettlement(s usage.Settlement) error {
	createdAt := s.CreatedAt
	if createdAt.IsZero() {
		createdAt = t.store.now()
	}
	_, err := t.tx.Exec(t.ctx, insertSettlementSQL,
		s.SettlementID,
		s.RequestID,
		s.ReservationID,
		s.IdempotencyKey,
		s.AmountMinor,
		s.Currency,
		string(s.Status),
		writeTime(createdAt),
		encodeToolCharges(s.ToolCharges),
	)
	return mapError(err)
}

// PutOutbox inserts one outbox row. The idempotency key is the primary key, so
// a duplicate returns usage.ErrAlreadyExists. Empty state defaults to pending;
// empty timestamps default to the store clock.
func (t *pgTx) PutOutbox(item usage.OutboxItem) error {
	if item.State == "" {
		item.State = usage.OutboxStatePending
	}
	now := t.store.now()
	if item.CreatedAt.IsZero() {
		item.CreatedAt = now
	}
	item.UpdatedAt = now
	if item.NextAttemptAt.IsZero() {
		item.NextAttemptAt = now
	}
	_, err := t.tx.Exec(t.ctx, insertOutboxSQL,
		item.IdempotencyKey,
		item.RequestID,
		string(item.Op),
		item.ReservationID,
		item.SettlementID,
		argInt64(item.AmountMinor),
		item.Currency,
		string(item.State),
		item.Attempts,
		item.LastError,
		writeTime(item.NextAttemptAt),
		writeTime(item.CreatedAt),
		writeTime(item.UpdatedAt),
		encodeToolCharges(item.ToolCharges),
		encodeCompression(item.Compression),
		encodeUsageStats(item.Usage),
		encodeSettleV2(item.SettleV2),
	)
	return mapError(err)
}

// PutReconciliation appends one reconciliation item inside the transaction.
func (t *pgTx) PutReconciliation(item usage.ReconciliationItem) error {
	createdAt := item.CreatedAt
	if createdAt.IsZero() {
		createdAt = t.store.now()
	}
	_, err := t.tx.Exec(t.ctx, insertReconciliationSQL,
		emptyToNull(item.RequestID),
		emptyToNull(item.AttemptID),
		item.Kind,
		item.Detail,
		writeTime(createdAt),
	)
	return err
}

// AckOutbox marks one outbox row acked. A missing row returns
// usage.ErrNotFound.
func (t *pgTx) AckOutbox(idempotencyKey string) error {
	tag, err := t.tx.Exec(t.ctx,
		`UPDATE outbox SET state = $2, updated_at = $3 WHERE idempotency_key = $1`,
		idempotencyKey,
		string(usage.OutboxStateAcked),
		writeTime(t.store.now()),
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: outbox %s", usage.ErrNotFound, idempotencyKey)
	}
	return nil
}

// FailOutbox records one platform failure: it increments attempts, stores the
// error and schedules the next attempt. A terminal failure moves the row to
// terminal_failed. A missing row returns usage.ErrNotFound.
func (t *pgTx) FailOutbox(idempotencyKey string, terminal bool, detail string, nextAttemptAt time.Time) error {
	now := t.store.now()
	if nextAttemptAt.IsZero() {
		nextAttemptAt = now
	}
	tag, err := t.tx.Exec(t.ctx,
		`UPDATE outbox SET
			attempts = attempts + 1,
			last_error = $2,
			next_attempt_at = $3,
			updated_at = $4,
			state = CASE WHEN $5::boolean THEN $6::text ELSE state END
		WHERE idempotency_key = $1`,
		idempotencyKey,
		detail,
		writeTime(nextAttemptAt),
		writeTime(now),
		terminal,
		string(usage.OutboxStateTerminal),
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: outbox %s", usage.ErrNotFound, idempotencyKey)
	}
	return nil
}
