package config

import (
	"strings"
	"testing"
)

func TestCacheIdentityDefaultsAndPartialSection(t *testing.T) {
	base := withoutCompressionSection(t)

	cfg, err := Parse(base)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := DefaultCacheIdentityConfig()
	if cfg.CacheIdentity != want {
		t.Fatalf("absent-section defaults = %+v, want %+v", cfg.CacheIdentity, want)
	}

	body := string(base) + `
cache_identity:
  upstream_affinity: true
  auto_cache_control: true
  auto_cache_control_canary_pct: 25
`
	cfg, err = Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse partial: %v", err)
	}
	if !cfg.CacheIdentity.AnonymousSession || !cfg.CacheIdentity.CachePrefixKey {
		t.Fatalf("partial section lost the enabled defaults: %+v", cfg.CacheIdentity)
	}
	if cfg.CacheIdentity.PrefixMessages != want.PrefixMessages {
		t.Fatalf("prefix messages = %d, want %d", cfg.CacheIdentity.PrefixMessages, want.PrefixMessages)
	}
	if !cfg.CacheIdentity.UpstreamAffinity || !cfg.CacheIdentity.AutoCacheControl ||
		cfg.CacheIdentity.AutoCacheControlCanaryPct != 25 {
		t.Fatalf("explicit knobs not honored: %+v", cfg.CacheIdentity)
	}

	body = string(base) + `
cache_identity:
  anonymous_session: false
  cache_prefix_key: false
`
	cfg, err = Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse disabled: %v", err)
	}
	if cfg.CacheIdentity.AnonymousSession || cfg.CacheIdentity.CachePrefixKey {
		t.Fatalf("explicit false was overwritten: %+v", cfg.CacheIdentity)
	}
}

func TestCacheIdentityValidation(t *testing.T) {
	base := func() *Config {
		cfg, err := Parse(withoutCompressionSection(t))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		return cfg
	}
	for _, tc := range []struct {
		name    string
		mutate  func(*Config)
		wantSub string
	}{
		{"zero window", func(c *Config) { c.CacheIdentity.PrefixMessages = 0 }, "cache_identity.prefix_messages"},
		{"oversized window", func(c *Config) { c.CacheIdentity.PrefixMessages = 513 }, "cache_identity.prefix_messages"},
		{"negative canary", func(c *Config) { c.CacheIdentity.AutoCacheControlCanaryPct = -1 }, "cache_identity.auto_cache_control_canary_pct"},
		{"canary over 100", func(c *Config) { c.CacheIdentity.AutoCacheControlCanaryPct = 101 }, "cache_identity.auto_cache_control_canary_pct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Validate = %v, want containing %q", err, tc.wantSub)
			}
		})
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
}
