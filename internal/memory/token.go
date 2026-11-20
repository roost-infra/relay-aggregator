package memory

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// TokenCache is a bounded, TTL-scoped per-org token cache. It mints tokens on
// demand, deduplicates concurrent mints for the same org, and invalidates an
// entry only when the rejected token is still the current one.
//
// The cache never logs or exposes a token; callers receive it only to put it in
// an Authorization header.
type TokenCache struct {
	mu       sync.Mutex
	entries  map[string]tokenEntry
	inflight map[string]*tokenCall
	ttl      time.Duration
	max      int
	minter   TokenMinter
	now      func() time.Time
}

type tokenEntry struct {
	token     string
	expiresAt time.Time
}

type tokenCall struct {
	done  chan struct{}
	token string
	err   error
}

// TokenCacheOption customizes the cache.
type TokenCacheOption func(*TokenCache) error

// WithTokenCacheClock replaces the clock used for expiry checks.
func WithTokenCacheClock(now func() time.Time) TokenCacheOption {
	return func(c *TokenCache) error {
		if now == nil {
			return fmt.Errorf("%w: nil token cache clock", ErrInvalidConfig)
		}
		c.now = now
		return nil
	}
}

// WithTokenCacheMaxEntries bounds the number of cached organizations
// (default 1024, minimum 1).
func WithTokenCacheMaxEntries(max int) TokenCacheOption {
	return func(c *TokenCache) error {
		if max < 1 {
			return fmt.Errorf("%w: token cache max entries must be >= 1", ErrInvalidConfig)
		}
		c.max = max
		return nil
	}
}

// NewTokenCache builds a cache around minter with the configured TTL.
func NewTokenCache(minter TokenMinter, ttl time.Duration, opts ...TokenCacheOption) (*TokenCache, error) {
	if minter == nil {
		return nil, fmt.Errorf("%w: nil token minter", ErrInvalidConfig)
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("%w: org_token_ttl must be positive", ErrInvalidConfig)
	}
	c := &TokenCache{
		entries:  make(map[string]tokenEntry),
		inflight: make(map[string]*tokenCall),
		ttl:      ttl,
		max:      defaultMaxEntries,
		minter:   minter,
		now:      time.Now,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(c); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// Token returns a cached token or mints a new one. Concurrent calls for the same
// org share one mint. The returned token must never be logged.
func (c *TokenCache) Token(ctx context.Context, orgID string) (string, error) {
	if c == nil {
		return "", ErrTokenUnavailable
	}
	now := c.now()
	c.mu.Lock()
	if entry, ok := c.entries[orgID]; ok {
		if now.Before(entry.expiresAt) {
			token := entry.token
			c.mu.Unlock()
			return token, nil
		}
		delete(c.entries, orgID)
	}
	if call, ok := c.inflight[orgID]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.token, call.err
		case <-ctx.Done():
			return "", newError("token", ErrorCodeTokenUnavailable, 0, ctx.Err())
		}
	}
	call := &tokenCall{done: make(chan struct{})}
	c.inflight[orgID] = call
	c.mu.Unlock()

	minted, err := c.minter.Mint(ctx, orgID)
	c.mu.Lock()
	delete(c.inflight, orgID)
	if err != nil {
		call.err = err
		close(call.done)
		c.mu.Unlock()
		return "", err
	}
	if minted.Token == "" {
		call.err = ErrTokenUnavailable
		close(call.done)
		c.mu.Unlock()
		return "", ErrTokenUnavailable
	}
	c.entries[orgID] = tokenEntry{token: minted.Token, expiresAt: c.now().Add(c.ttl)}
	c.evictLocked()
	call.token = minted.Token
	close(call.done)
	c.mu.Unlock()
	return minted.Token, nil
}

// Invalidate drops the cached token for orgID only when it still matches the
// rejected token. Matching prevents a stale 401 from deleting a token minted by
// a concurrent refresh.
func (c *TokenCache) Invalidate(orgID, token string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[orgID]
	if ok && entry.token == token {
		delete(c.entries, orgID)
	}
}

// evictLocked enforces the bound by dropping the entry that expires first.
// The lock must be held.
func (c *TokenCache) evictLocked() {
	for len(c.entries) > c.max {
		var oldestOrg string
		var oldest time.Time
		first := true
		for org, entry := range c.entries {
			if first || entry.expiresAt.Before(oldest) {
				oldestOrg = org
				oldest = entry.expiresAt
				first = false
			}
		}
		if oldestOrg == "" {
			return
		}
		delete(c.entries, oldestOrg)
	}
}
