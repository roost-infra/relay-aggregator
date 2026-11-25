package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/binary"

	"github.com/JingxuanC/relay-aggregator/internal/cacheid"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// anonymousSessionID resolves the content-prefix fallback for analytics
// attribution. It is consulted only when no explicit/standard session carrier
// exists, so a client-provided id always stays authoritative. Any error is
// fail-open: the caller keeps the session-less behavior.
func (h *Handler) anonymousSessionID(ctx context.Context, protocol upstream.Protocol, body []byte, scope session.ChainScope) string {
	if h == nil || h.cacheResolver == nil || !h.deps.Config.CacheIdentity.AnonymousSession {
		return ""
	}
	id, _ := h.cacheResolver.Resolve(ctx, scope, engineProtocol(protocol), body)
	return id
}

// cachePrefixKey hashes the exact forwarded prompt prefix. It returns "" when
// the feature is disabled or the body cannot be decoded; routing then keeps its
// normal behavior.
func (h *Handler) cachePrefixKey(protocol upstream.Protocol, body []byte, model string) string {
	if h == nil || !h.deps.Config.CacheIdentity.CachePrefixKey {
		return ""
	}
	key, err := cacheid.PrefixKey(engineProtocol(protocol), body, model, h.deps.Config.CacheIdentity.PrefixMessages)
	if err != nil {
		return ""
	}
	return key
}

// maybeInjectCacheControl applies the opt-in Anthropic breakpoint injector.
// The injector itself refuses to touch a body that already carries any
// cache_control marker, so an explicit client strategy is never modified.
func (h *Handler) maybeInjectCacheControl(req *relayRequest, body []byte) []byte {
	if !h.autoCacheControlEnabled(req) {
		return body
	}
	injected, changed, err := cacheid.InjectAnthropicCacheControl(body)
	if err != nil || !changed {
		return body
	}
	return injected
}

// autoCacheControlEnabled is the deterministic grayscale switch. It runs only
// for Anthropic Messages bodies with a resolved session; a percentage of 0 or
// 100 means every enabled session (the boolean is the master switch).
func (h *Handler) autoCacheControlEnabled(req *relayRequest) bool {
	if h == nil || req == nil || req.protocol != upstream.ProtocolMessages {
		return false
	}
	cfg := h.deps.Config.CacheIdentity
	if !cfg.AutoCacheControl {
		return false
	}
	pct := cfg.AutoCacheControlCanaryPct
	if pct <= 0 || pct >= 100 {
		return true
	}
	if req.sessionID == "" {
		return false
	}
	sum := sha256.Sum256([]byte(req.sessionID))
	bucket := binary.BigEndian.Uint64(sum[:8]) % 100
	return int(bucket) < pct
}

// cacheAffinityEnabled reports the routing affinity opt-in.
func (h *Handler) cacheAffinityEnabled() bool {
	return h != nil && h.deps.Config.CacheIdentity.UpstreamAffinity
}
