package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/acpstore"
	"github.com/JingxuanC/relay-aggregator/internal/config"
)

func TestACPSessionLocksSerializeSameKey(t *testing.T) {
	t.Parallel()

	locks := newACPSessionLocks()
	key, err := acpstore.NewLegacySessionKey("org-1", "session-1")
	if err != nil {
		t.Fatalf("NewSessionKey: %v", err)
	}
	first, err := locks.acquire(context.Background(), key)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if got := locks.Len(); got != 1 {
		t.Fatalf("Len = %d, want 1", got)
	}

	acquired := make(chan func(), 1)
	go func() {
		release, err := locks.acquire(context.Background(), key)
		if err != nil {
			acquired <- nil
			return
		}
		acquired <- release
	}()

	select {
	case release := <-acquired:
		if release != nil {
			release()
		}
		t.Fatal("second acquire for the same key was not serialized")
	case <-time.After(50 * time.Millisecond):
	}

	first()
	select {
	case release := <-acquired:
		if release == nil {
			t.Fatal("second acquire failed")
		}
		release()
	case <-time.After(2 * time.Second):
		t.Fatal("second acquire did not proceed after release")
	}
	if got := locks.Len(); got != 0 {
		t.Fatalf("Len after both turns = %d, want 0", got)
	}
}

func TestACPSessionLocksDifferentKeysDoNotBlock(t *testing.T) {
	t.Parallel()

	locks := newACPSessionLocks()
	keyA, _ := acpstore.NewLegacySessionKey("org-1", "session-a")
	keyB, _ := acpstore.NewLegacySessionKey("org-1", "session-b")
	releaseA, err := locks.acquire(context.Background(), keyA)
	if err != nil {
		t.Fatalf("acquire A: %v", err)
	}
	defer releaseA()
	done := make(chan func(), 1)
	go func() {
		release, err := locks.acquire(context.Background(), keyB)
		if err != nil {
			done <- nil
			return
		}
		done <- release
	}()
	select {
	case release := <-done:
		if release == nil {
			t.Fatal("acquire B failed")
		}
		release()
	case <-time.After(2 * time.Second):
		t.Fatal("different keys blocked each other")
	}
}

func TestACPSessionLocksCanceledWaiter(t *testing.T) {
	t.Parallel()

	locks := newACPSessionLocks()
	key, _ := acpstore.NewLegacySessionKey("org-1", "session-1")
	release, err := locks.acquire(context.Background(), key)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := locks.acquire(ctx, key); err == nil {
		t.Fatal("acquire with canceled context returned no error")
	}
	release()
	if got := locks.Len(); got != 0 {
		t.Fatalf("Len after canceled waiter = %d, want 0", got)
	}
}

func TestNewACPRuntimeRequiresPostgresStore(t *testing.T) {
	t.Parallel()

	cfg := config.ACPConfig{Enabled: true, Store: config.StorageBackendPostgres}
	if _, err := newACPRuntime(cfg, nil); err == nil {
		t.Fatal("postgres runtime accepted a nil store")
	}
	memory, err := newACPRuntime(config.ACPConfig{Enabled: true, Store: config.StorageBackendMemory}, nil)
	if err != nil {
		t.Fatalf("memory runtime: %v", err)
	}
	if memory.store == nil || memory.locks == nil {
		t.Fatal("memory runtime is incomplete")
	}
}

func TestACPConfigOverridesMapping(t *testing.T) {
	t.Parallel()

	limit, preserveMessages, preserveTokens, promotion := 128000, 7, 9000, 6
	tier2, tier3, tiersEnabled := 1200, 2400, false
	cfg := config.ACPConfig{ConfigOverrides: config.ACPConfigOverrides{
		ModelContextLimit:      &limit,
		PreserveRecentMessages: &preserveMessages,
		PreserveRecentTokens:   &preserveTokens,
		PromotionThreshold:     &promotion,
		Tier2Trigger:           &tier2,
		Tier3Trigger:           &tier3,
		TiersEnabled:           &tiersEnabled,
	}}
	overrides := acpConfigOverrides(cfg)
	if overrides.ModelContextLimit == nil || *overrides.ModelContextLimit != limit {
		t.Fatalf("model context limit = %v", overrides.ModelContextLimit)
	}
	if overrides.PreserveRecentMessages == nil || *overrides.PreserveRecentMessages != preserveMessages {
		t.Fatalf("preserve messages = %v", overrides.PreserveRecentMessages)
	}
	if overrides.PreserveRecentTokens == nil || *overrides.PreserveRecentTokens != preserveTokens {
		t.Fatalf("preserve tokens = %v", overrides.PreserveRecentTokens)
	}
	if overrides.PromotionThreshold == nil || *overrides.PromotionThreshold != promotion {
		t.Fatalf("promotion threshold = %v", overrides.PromotionThreshold)
	}
	if overrides.Tiers == nil || overrides.Tiers.Enabled == nil || *overrides.Tiers.Enabled {
		t.Fatalf("tiers = %+v", overrides.Tiers)
	}
	if overrides.Tiers.Tier2Trigger == nil || *overrides.Tiers.Tier2Trigger != tier2 {
		t.Fatalf("tier2 = %v", overrides.Tiers.Tier2Trigger)
	}

	resolved := acp.DefaultConfig(acpContextLimit(config.ModelConfig{ContextWindow: 32000}, config.ACPConfig{}), overrides)
	if resolved.ModelContextLimit != limit {
		t.Fatalf("resolved ModelContextLimit = %d, want %d", resolved.ModelContextLimit, limit)
	}
	if resolved.PreserveRecentMessages != preserveMessages {
		t.Fatalf("resolved PreserveRecentMessages = %d", resolved.PreserveRecentMessages)
	}
	if resolved.Tiers.Tier2Trigger != tier2 || resolved.Tiers.Tier3Trigger != tier3 {
		t.Fatalf("resolved tiers = %+v", resolved.Tiers)
	}
}

func TestACPContextLimitFallsBackToModelWindow(t *testing.T) {
	t.Parallel()

	if got := acpContextLimit(config.ModelConfig{ContextWindow: 64000}, config.ACPConfig{}); got != 64000 {
		t.Fatalf("context limit = %d, want 64000", got)
	}
	if got := acpContextLimit(config.ModelConfig{}, config.ACPConfig{}); got != acp.DefaultRelayModelContextLimit {
		t.Fatalf("context limit = %d, want default", got)
	}
	override := 4096
	got := acpContextLimit(config.ModelConfig{ContextWindow: 64000}, config.ACPConfig{
		ConfigOverrides: config.ACPConfigOverrides{ModelContextLimit: &override},
	})
	if got != override {
		t.Fatalf("override context limit = %d, want %d", got, override)
	}
}

func TestACPSessionKeyUsesAuthenticatedUser(t *testing.T) {
	t.Parallel()

	bound, err := acpSessionKey("org-1", "user-1", "header-1")
	if err != nil {
		t.Fatalf("user-bound key: %v", err)
	}
	if bound.OrgID != "org-1" || bound.UserID != "user-1" || bound.SessionID != "header-1" {
		t.Fatalf("user-bound key = %+v", bound)
	}
	legacy, err := acpSessionKey("org-1", "", "header-1")
	if err != nil {
		t.Fatalf("legacy key: %v", err)
	}
	if legacy.OrgID != "org-1" || legacy.UserID != "" || legacy.SessionID != "header-1" {
		t.Fatalf("legacy key = %+v", legacy)
	}
	if _, err := acpSessionKey("org-1", "", ""); err == nil {
		t.Fatal("blank header was accepted")
	}
}
