package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/JingxuanC/relay-aggregator/internal/context/session"
)

// chainPruneInterval bounds how often the write path deletes expired chain
// rows. The read path always filters on expires_at, so pruning is pure
// housekeeping; throttling keeps it off the per-request cost.
const chainPruneInterval = 5 * time.Minute

const chainPruneTimeout = 5 * time.Second

var _ session.ChainStore = (*PostgresStore)(nil)

// LookupChain resolves the deepest stored chain whose FULL depth d matches
// incoming[d-1]. It is one index probe on session_chains_lookup_idx
// (org_id, api_key_hash, hash); no session table is scanned.
func (s *PostgresStore) LookupChain(ctx context.Context, scope session.ChainScope, incoming []string) (session.ChainMatch, bool, error) {
	if len(incoming) == 0 {
		return session.ChainMatch{}, false, nil
	}
	var (
		sessionID string
		depth     int
	)
	err := s.pool.QueryRow(ctx, s.sql.lookupChain,
		scope.OrgID, scope.APIKeyHash, incoming, s.now(),
	).Scan(&sessionID, &depth)
	if errors.Is(err, pgx.ErrNoRows) {
		return session.ChainMatch{}, false, nil
	}
	if err != nil {
		return session.ChainMatch{}, false, fmt.Errorf("store: lookup session chain: %w", err)
	}
	return session.ChainMatch{SessionID: sessionID, Depth: depth}, true, nil
}

// SaveChain replaces one session's stored chain in a transaction, so a replayed
// or appended history re-anchors idempotently and stale levels from a shorter
// chain cannot linger. Only the trailing MaxStoredChainLevels levels are
// written; chain_depth keeps the session's true depth on every row.
func (s *PostgresStore) SaveChain(ctx context.Context, scope session.ChainScope, chain session.Chain, ttl time.Duration) error {
	if chain.SessionID == "" || len(chain.Hashes) == 0 {
		return session.ErrInvalidChain
	}
	depth := chain.Depth
	if depth == 0 {
		depth = len(chain.Hashes)
	}
	if depth != len(chain.Hashes) {
		return session.ErrInvalidChain
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	levels, baseDepth := session.ChainLevelWindow(chain.Hashes)
	if len(levels) == 0 {
		return session.ErrInvalidChain
	}
	depths := make([]int32, len(levels))
	for i := range levels {
		depths[i] = int32(baseDepth + i + 1)
	}

	now := s.now()
	expiresAt := now.Add(ttl)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin chain save: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, s.sql.deleteChain,
		scope.OrgID, scope.APIKeyHash, chain.SessionID,
	); err != nil {
		return fmt.Errorf("store: delete session chain: %w", err)
	}
	if _, err := tx.Exec(ctx, s.sql.upsertChainRows,
		scope.OrgID, scope.APIKeyHash, chain.SessionID, now, expiresAt,
		depths, levels, depth,
	); err != nil {
		return fmt.Errorf("store: upsert session chain: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit chain save: %w", err)
	}
	s.maybePruneChains(ctx, now)
	return nil
}

// maybePruneChains deletes a bounded batch of expired rows at most once per
// chainPruneInterval. The caller's cancellation is detached because a committed
// chain save must not be reported as failed by cleanup; the timeout still
// bounds the work.
func (s *PostgresStore) maybePruneChains(ctx context.Context, now time.Time) {
	s.chainMu.Lock()
	if !s.chainPruneAt.IsZero() && now.Before(s.chainPruneAt) {
		s.chainMu.Unlock()
		return
	}
	s.chainPruneAt = now.Add(chainPruneInterval)
	s.chainMu.Unlock()

	pruneCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), chainPruneTimeout)
	defer cancel()
	_, _ = s.pool.Exec(pruneCtx, s.sql.pruneChains, now)
}
