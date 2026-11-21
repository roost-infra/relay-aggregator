package session

import (
	"context"
	"errors"
	"time"
)

// ErrInvalidChain reports a chain that cannot be persisted (no session id, no
// hashes, or a depth that disagrees with the hash count).
var ErrInvalidChain = errors.New("session: invalid affinity chain")

// memoryChain is one stored chain, restricted to a trailing window of levels.
// The depth of levels[i] is baseDepth+i+1 (1-based, from the original chain).
type memoryChain struct {
	scope     ChainScope
	sessionID string
	// depth is the FULL chain depth (it may exceed the retained level window).
	depth     int
	baseDepth int
	levels    []string
	updatedAt time.Time
	expiresAt time.Time
}

// memoryChainKey addresses one session's chain within a tenant scope.
func memoryChainKey(scope ChainScope, sessionID string) string {
	return scope.OrgID + "\x00" + scope.APIKeyHash + "\x00" + sessionID
}

// memoryChainIndexKey addresses one progressive hash within a tenant scope.
func memoryChainIndexKey(scope ChainScope, hash string) string {
	return scope.OrgID + "\x00" + scope.APIKeyHash + "\x00" + hash
}

var _ ChainStore = (*MemoryStore)(nil)

// LookupChain returns the deepest stored chain whose progressive hash at depth
// d equals incoming[d-1]. Every probe is a hash-index lookup; no chain is
// scanned. Ties (two sessions sharing exactly the same prefix depth) go to the
// most recently updated chain.
func (s *MemoryStore) LookupChain(ctx context.Context, scope ChainScope, incoming []string) (ChainMatch, bool, error) {
	if err := ctx.Err(); err != nil {
		return ChainMatch{}, false, err
	}
	if len(incoming) == 0 {
		return ChainMatch{}, false, nil
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneChainsLocked(now)

	var (
		best        ChainMatch
		bestUpdated time.Time
		found       bool
	)
	for i, hash := range incoming {
		depth := i + 1
		bucket := s.chainIndex[memoryChainIndexKey(scope, hash)]
		if len(bucket) == 0 {
			continue
		}
		for key, storedDepth := range bucket {
			if storedDepth != depth {
				continue
			}
			entry := s.chains[key]
			if entry == nil || !now.Before(entry.expiresAt) {
				continue
			}
			// Only the chain's full depth is a replay; a shorter shared prefix
			// is a branch and must not adopt the session.
			if entry.depth != depth {
				continue
			}
			if !found || depth > best.Depth ||
				(depth == best.Depth && (entry.updatedAt.After(bestUpdated) ||
					(entry.updatedAt.Equal(bestUpdated) && entry.sessionID < best.SessionID))) {
				best = ChainMatch{SessionID: entry.sessionID, Depth: depth}
				bestUpdated = entry.updatedAt
				found = true
			}
		}
	}
	return best, found, nil
}

// SaveChain replaces the session's stored chain. The operation is idempotent:
// re-saving the same chain leaves the same index entries. Only the trailing
// MaxStoredChainLevels levels are retained, and the oldest chains are evicted
// once the table exceeds DefaultMaxMemoryChains.
func (s *MemoryStore) SaveChain(ctx context.Context, scope ChainScope, chain Chain, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if chain.SessionID == "" || len(chain.Hashes) == 0 {
		return ErrInvalidChain
	}
	depth := chain.Depth
	if depth == 0 {
		depth = len(chain.Hashes)
	}
	if depth != len(chain.Hashes) {
		return ErrInvalidChain
	}
	if ttl <= 0 {
		ttl = s.defaultTTL
	}
	levels, baseDepth := ChainLevelWindow(chain.Hashes)
	if len(levels) == 0 {
		return ErrInvalidChain
	}
	now := s.now()
	key := memoryChainKey(scope, chain.SessionID)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneChainsLocked(now)
	s.removeChainLocked(key)

	s.chains[key] = &memoryChain{
		scope:     scope,
		sessionID: chain.SessionID,
		depth:     depth,
		baseDepth: baseDepth,
		levels:    append([]string(nil), levels...),
		updatedAt: now,
		expiresAt: now.Add(ttl),
	}
	for i, hash := range levels {
		idxKey := memoryChainIndexKey(scope, hash)
		bucket := s.chainIndex[idxKey]
		if bucket == nil {
			bucket = make(map[string]int, 1)
			s.chainIndex[idxKey] = bucket
		}
		bucket[key] = baseDepth + i + 1
	}
	for len(s.chains) > DefaultMaxMemoryChains {
		s.evictOldestChainLocked()
	}
	return nil
}

// removeChainLocked deletes one chain and every index entry pointing at it.
func (s *MemoryStore) removeChainLocked(key string) {
	entry := s.chains[key]
	if entry == nil {
		return
	}
	for _, hash := range entry.levels {
		idxKey := memoryChainIndexKey(entry.scope, hash)
		bucket := s.chainIndex[idxKey]
		if bucket == nil {
			continue
		}
		delete(bucket, key)
		if len(bucket) == 0 {
			delete(s.chainIndex, idxKey)
		}
	}
	delete(s.chains, key)
}

// pruneChainsLocked drops every chain past its expiry. It runs at most once a
// minute (or on the first write after the clock jumped), so the hot path does
// not pay a full-map scan per request.
func (s *MemoryStore) pruneChainsLocked(now time.Time) {
	if !s.chainPruneAt.IsZero() && now.Before(s.chainPruneAt) {
		return
	}
	for key, entry := range s.chains {
		if !now.Before(entry.expiresAt) {
			s.removeChainLocked(key)
		}
	}
	s.chainPruneAt = now.Add(time.Minute)
}

// evictOldestChainLocked enforces DefaultMaxMemoryChains under capacity
// pressure. Eviction is by last-write time (the durable store uses TTL instead
// of a hard count).
func (s *MemoryStore) evictOldestChainLocked() {
	oldestKey := ""
	var oldest time.Time
	for key, entry := range s.chains {
		if oldestKey == "" || entry.updatedAt.Before(oldest) {
			oldestKey = key
			oldest = entry.updatedAt
		}
	}
	if oldestKey == "" {
		return
	}
	s.removeChainLocked(oldestKey)
}
