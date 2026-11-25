package gateway

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

func TestStatsUsageForPlanPrefersUpstreamUsage(t *testing.T) {
	charge := pricing.Usage{Input: 900, Output: 20, CacheRead: 10, CacheWrite: 5}
	upstreamUsage := pricing.Usage{Input: 300, Output: 20, CacheRead: 600, CacheWrite: 5}

	plan := billing.SettlePlan{Usage: charge, UpstreamUsage: &upstreamUsage}
	if got := statsUsageForPlan(plan); got != upstreamUsage {
		t.Fatalf("compressed stats usage = %+v, want upstream %+v", got, upstreamUsage)
	}

	plan = billing.SettlePlan{Usage: charge}
	if got := statsUsageForPlan(plan); got != charge {
		t.Fatalf("uncompressed stats usage = %+v, want charge %+v", got, charge)
	}
}

func TestAutoCacheControlGate(t *testing.T) {
	handler := func(cfg config.CacheIdentityConfig) *Handler {
		return &Handler{deps: Deps{Config: &config.Config{CacheIdentity: cfg}}}
	}

	enabled := handler(config.CacheIdentityConfig{AutoCacheControl: true, AutoCacheControlCanaryPct: 0})
	if !enabled.autoCacheControlEnabled(&relayRequest{protocol: upstream.ProtocolMessages, sessionID: "s"}) {
		t.Fatal("enabled feature did not select an Anthropic session")
	}
	if enabled.autoCacheControlEnabled(&relayRequest{protocol: upstream.ProtocolChat, sessionID: "s"}) {
		t.Fatal("cache_control gate selected a non-Anthropic protocol")
	}
	disabled := handler(config.CacheIdentityConfig{AutoCacheControl: false})
	if disabled.autoCacheControlEnabled(&relayRequest{protocol: upstream.ProtocolMessages, sessionID: "s"}) {
		t.Fatal("disabled feature selected a session")
	}

	// A 25% canary must bucket deterministically by session id.
	canary := handler(config.CacheIdentityConfig{AutoCacheControl: true, AutoCacheControlCanaryPct: 25})
	for _, session := range []string{"session-a", "session-b", "session-c", "session-d"} {
		sum := sha256.Sum256([]byte(session))
		want := int(binary.BigEndian.Uint64(sum[:8])%100) < 25
		got := canary.autoCacheControlEnabled(&relayRequest{protocol: upstream.ProtocolMessages, sessionID: session})
		if got != want {
			t.Fatalf("canary(%q) = %v, want %v", session, got, want)
		}
	}
	if canary.autoCacheControlEnabled(&relayRequest{protocol: upstream.ProtocolMessages}) {
		t.Fatal("empty session was admitted to a partial canary")
	}
}
