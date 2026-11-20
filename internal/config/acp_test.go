package config

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestACPSectionDefaultsToDisabled(t *testing.T) {
	t.Parallel()

	cfg := mustParse(t, minimalValidYAML)
	if got, want := cfg.ACP, DefaultACPConfig(); !reflect.DeepEqual(got, want) {
		t.Fatalf("default ACP = %+v, want %+v", got, want)
	}
	if cfg.ACP.Enabled {
		t.Fatal("ACP must default to disabled")
	}
	if !cfg.ACP.Shadow {
		t.Fatal("ACP shadow must default to true")
	}
	if cfg.ACP.Store != StorageBackendMemory {
		t.Fatalf("ACP store = %q, want memory", cfg.ACP.Store)
	}
	if cfg.ACP.SessionHeader != "X-Roost-Session" {
		t.Fatalf("ACP session_header = %q", cfg.ACP.SessionHeader)
	}
	if cfg.ACP.TTL != time.Hour {
		t.Fatalf("ACP ttl = %s, want 1h", cfg.ACP.TTL)
	}
}

func TestACPPartialSectionKeepsDefaults(t *testing.T) {
	t.Parallel()

	cfg := mustParse(t, minimalValidYAML+`
acp:
  enabled: true
`)
	if !cfg.ACP.Enabled {
		t.Fatal("enabled = false, want true")
	}
	if !cfg.ACP.Shadow {
		t.Fatal("omitted shadow must default to true")
	}
	if cfg.ACP.Store != StorageBackendMemory {
		t.Fatalf("store = %q", cfg.ACP.Store)
	}
	if cfg.ACP.TTL != time.Hour {
		t.Fatalf("ttl = %s", cfg.ACP.TTL)
	}
}

func TestACPExplicitValuesAndOverridesParse(t *testing.T) {
	t.Parallel()

	cfg := mustParse(t, minimalValidYAML+`
acp:
  enabled: true
  shadow: false
  store: memory
  postgres_dsn_secret_ref: ""
  session_header: X-ACP-Test-Session
  ttl: 30m
  config_overrides:
    model_context_limit: 128000
    preserve_recent_messages: 7
    preserve_recent_tokens: 9000
    promotion_threshold: 6
    tier2_trigger: 1200
    tier3_trigger: 2400
    tiers_enabled: false
`)
	if !cfg.ACP.Enabled || cfg.ACP.Shadow {
		t.Fatalf("enabled/shadow = %v/%v", cfg.ACP.Enabled, cfg.ACP.Shadow)
	}
	if cfg.ACP.SessionHeader != "X-ACP-Test-Session" {
		t.Fatalf("session_header = %q", cfg.ACP.SessionHeader)
	}
	if cfg.ACP.TTL != 30*time.Minute {
		t.Fatalf("ttl = %s", cfg.ACP.TTL)
	}
	o := cfg.ACP.ConfigOverrides
	if o.ModelContextLimit == nil || *o.ModelContextLimit != 128000 {
		t.Fatalf("model_context_limit = %v", o.ModelContextLimit)
	}
	if o.PreserveRecentMessages == nil || *o.PreserveRecentMessages != 7 {
		t.Fatalf("preserve_recent_messages = %v", o.PreserveRecentMessages)
	}
	if o.TiersEnabled == nil || *o.TiersEnabled {
		t.Fatalf("tiers_enabled = %v", o.TiersEnabled)
	}
	// An explicit value survives validation and appears in the checksum.
	if _, err := cfg.Checksum(); err != nil {
		t.Fatalf("Checksum: %v", err)
	}
}

func TestACPPostgresReusesStorageDSNRef(t *testing.T) {
	t.Parallel()

	document := strings.Replace(minimalValidYAML,
		"storage:\n  backend: memory\n  postgres_dsn_secret_ref: \"\"",
		"storage:\n  backend: memory\n  postgres_dsn_secret_ref: \"secret://env/RELAY_PG_DSN\"", 1)
	cfg := mustParse(t, document+`
acp:
  enabled: true
  store: postgres
`)
	if got := cfg.ACPPostgresDSNSecretRef(); got != "secret://env/RELAY_PG_DSN" {
		t.Fatalf("effective DSN ref = %q", got)
	}
}

func TestACPValidationRejects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		suffix   string
		contains string
	}{
		{
			name:     "invalid store",
			suffix:   "acp:\n  store: redis\n",
			contains: "acp.store",
		},
		{
			name:     "postgres without any ref",
			suffix:   "acp:\n  store: postgres\n",
			contains: "acp.store: postgres requires",
		},
		{
			name:     "postgres invalid dedicated ref",
			suffix:   "acp:\n  store: postgres\n  postgres_dsn_secret_ref: postgres://db\n",
			contains: "acp.postgres_dsn_secret_ref",
		},
		{
			name:     "empty header",
			suffix:   "acp:\n  session_header: \"\"\n",
			contains: "acp.session_header",
		},
		{
			name:     "header with space",
			suffix:   "acp:\n  session_header: \"X ACP Session\"\n",
			contains: "acp.session_header",
		},
		{
			name:     "zero ttl",
			suffix:   "acp:\n  ttl: 0s\n",
			contains: "acp.ttl",
		},
		{
			name:     "negative ttl",
			suffix:   "acp:\n  ttl: -1s\n",
			contains: "acp.ttl",
		},
		{
			name:     "zero model context limit",
			suffix:   "acp:\n  config_overrides:\n    model_context_limit: 0\n",
			contains: "acp.config_overrides.model_context_limit",
		},
		{
			name:     "negative preserve messages",
			suffix:   "acp:\n  config_overrides:\n    preserve_recent_messages: -1\n",
			contains: "acp.config_overrides.preserve_recent_messages",
		},
		{
			name:     "negative preserve tokens",
			suffix:   "acp:\n  config_overrides:\n    preserve_recent_tokens: -1\n",
			contains: "acp.config_overrides.preserve_recent_tokens",
		},
		{
			name:     "zero promotion threshold",
			suffix:   "acp:\n  config_overrides:\n    promotion_threshold: 0\n",
			contains: "acp.config_overrides.promotion_threshold",
		},
		{
			name:     "tier3 not above tier2",
			suffix:   "acp:\n  config_overrides:\n    tier2_trigger: 2000\n    tier3_trigger: 2000\n",
			contains: "acp.config_overrides.tier3_trigger",
		},
		{
			name:     "unknown override key",
			suffix:   "acp:\n  config_overrides:\n    turbo: true\n",
			contains: "field turbo not found",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]byte(minimalValidYAML + "\n" + tc.suffix))
			if err == nil {
				t.Fatalf("Parse accepted invalid acp configuration")
			}
			if !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error = %q, want substring %q", err, tc.contains)
			}
		})
	}
}
