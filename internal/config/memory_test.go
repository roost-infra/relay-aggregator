package config

import (
	"strings"
	"testing"
	"time"
)

func TestMemoryAbsentSectionIsDisabled(t *testing.T) {
	cfg := mustParse(t, minimalValidYAML)
	if cfg.Memory.Enabled {
		t.Fatal("memory enabled by default")
	}
	want := DefaultMemoryConfig()
	if cfg.Memory.MCPURL != want.MCPURL ||
		cfg.Memory.ConsoleURL != want.ConsoleURL ||
		cfg.Memory.ServiceName != want.ServiceName ||
		cfg.Memory.ServiceSecretEnv != want.ServiceSecretEnv ||
		cfg.Memory.OrgTokenTTL != want.OrgTokenTTL {
		t.Fatalf("memory defaults not applied: %+v", cfg.Memory)
	}
	if cfg.Memory.Retrieve != want.Retrieve || cfg.Memory.Write != want.Write || cfg.Memory.Inject != want.Inject {
		t.Fatalf("nested memory defaults not applied: %+v", cfg.Memory)
	}
}

func TestMemoryDefaultsWhenEnabled(t *testing.T) {
	cfg := mustParse(t, minimalValidYAML+`
memory:
  enabled: true
`)
	m := cfg.Memory
	if !m.Enabled {
		t.Fatal("memory not enabled")
	}
	if m.MCPURL != "https://causal-memory.com/memory/mcp" {
		t.Fatalf("mcp_url = %q", m.MCPURL)
	}
	if m.ConsoleURL != "https://www.roostbots.com/console-api" {
		t.Fatalf("console_url = %q", m.ConsoleURL)
	}
	if m.ServiceName != "relay" || m.ServiceSecretEnv != "ROOST_SERVICE_SECRET" {
		t.Fatalf("service identity = %q/%q", m.ServiceName, m.ServiceSecretEnv)
	}
	if m.OrgTokenTTL != time.Hour {
		t.Fatalf("org_token_ttl = %s", m.OrgTokenTTL)
	}
	if !m.Retrieve.Enabled || m.Retrieve.Limit != 5 || m.Retrieve.MaxTokens != 512 || m.Retrieve.Timeout != 8*time.Second {
		t.Fatalf("retrieve defaults = %+v", m.Retrieve)
	}
	if !m.Write.Enabled || m.Write.Timeout != 5*time.Second || m.Write.Mode != MemoryWriteModeRecordDecision {
		t.Fatalf("write defaults = %+v", m.Write)
	}
	if !strings.Contains(m.Inject.Format, "<roost-memory>") || !strings.Contains(m.Inject.Format, "%s") {
		t.Fatalf("inject format = %q", m.Inject.Format)
	}
	if !strings.Contains(strings.ToLower(m.Inject.Header), "untrusted") {
		t.Fatalf("inject header does not mark untrusted: %q", m.Inject.Header)
	}
}

func TestMemoryExplicitValuesArePreserved(t *testing.T) {
	cfg := mustParse(t, minimalValidYAML+`
memory:
  enabled: true
  mcp_url: "https://memory.example.invalid/mcp"
  console_url: "https://console.example.invalid/api"
  service_name: relay-test
  service_secret_env: TEST_MEMORY_SECRET
  org_token_ttl: 30m
  retrieve:
    enabled: false
    limit: 2
    max_tokens: 128
    timeout: 1s
  write:
    enabled: false
    timeout: 2s
    mode: remember
  inject:
    header: "Untrusted recalled context."
    format: "BEGIN-MEMORY\n%s\nEND-MEMORY"
`)
	m := cfg.Memory
	if m.MCPURL != "https://memory.example.invalid/mcp" || m.ConsoleURL != "https://console.example.invalid/api" {
		t.Fatalf("urls = %q/%q", m.MCPURL, m.ConsoleURL)
	}
	if m.ServiceName != "relay-test" || m.ServiceSecretEnv != "TEST_MEMORY_SECRET" || m.OrgTokenTTL != 30*time.Minute {
		t.Fatalf("service identity/ttl = %+v", m)
	}
	if m.Retrieve.Enabled || m.Retrieve.Limit != 2 || m.Retrieve.MaxTokens != 128 || m.Retrieve.Timeout != time.Second {
		t.Fatalf("retrieve = %+v", m.Retrieve)
	}
	if m.Write.Enabled || m.Write.Timeout != 2*time.Second || m.Write.Mode != MemoryWriteModeRemember {
		t.Fatalf("write = %+v", m.Write)
	}
	if m.Inject.Format != "BEGIN-MEMORY\n%s\nEND-MEMORY" || m.Inject.Header != "Untrusted recalled context." {
		t.Fatalf("inject = %+v", m.Inject)
	}
}

func TestMemoryValidationRejects(t *testing.T) {
	cases := []struct {
		name  string
		block string
		want  string
	}{
		{
			name:  "mcp url not https",
			block: "  mcp_url: \"http://memory.example.invalid/mcp\"\n",
			want:  "memory.mcp_url",
		},
		{
			name:  "console url with query",
			block: "  console_url: \"https://console.example.invalid/api?token=x\"\n",
			want:  "memory.console_url",
		},
		{
			name:  "console url embedded credentials",
			block: "  console_url: \"https://user:pass@console.example.invalid/api\"\n",
			want:  "memory.console_url",
		},
		{
			name:  "empty service name",
			block: "  service_name: \"\"\n",
			want:  "memory.service_name",
		},
		{
			name:  "secret env is not an env name",
			block: "  service_secret_env: \"not a name\"\n",
			want:  "memory.service_secret_env",
		},
		{
			name:  "ttl too small",
			block: "  org_token_ttl: 1s\n",
			want:  "memory.org_token_ttl",
		},
		{
			name:  "ttl too large",
			block: "  org_token_ttl: 48h\n",
			want:  "memory.org_token_ttl",
		},
		{
			name:  "retrieve limit",
			block: "  retrieve:\n    limit: 0\n",
			want:  "memory.retrieve.limit",
		},
		{
			name:  "retrieve max tokens",
			block: "  retrieve:\n    max_tokens: 9000\n",
			want:  "memory.retrieve.max_tokens",
		},
		{
			name:  "retrieve timeout",
			block: "  retrieve:\n    timeout: 31s\n",
			want:  "memory.retrieve.timeout",
		},
		{
			name:  "write timeout",
			block: "  write:\n    timeout: 0s\n",
			want:  "memory.write.timeout",
		},
		{
			name:  "write mode",
			block: "  write:\n    mode: upsert\n",
			want:  "memory.write.mode",
		},
		{
			name:  "inject header empty",
			block: "  inject:\n    header: \"\"\n",
			want:  "memory.inject.header",
		},
		{
			name:  "inject format has no placeholder",
			block: "  inject:\n    format: \"<roost-memory>memory</roost-memory>\"\n",
			want:  "memory.inject.format",
		},
		{
			name:  "inject format has two placeholders",
			block: "  inject:\n    format: \"%s %s\"\n",
			want:  "memory.inject.format",
		},
		{
			name:  "inject format has unsupported verb",
			block: "  inject:\n    format: \"%d\"\n",
			want:  "memory.inject.format",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			document := minimalValidYAML + "\nmemory:\n  enabled: true\n" + tc.block
			_, err := Parse([]byte(document))
			if err == nil {
				t.Fatal("Parse() error = nil, want validation error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse() error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestMemoryModeDefaults(t *testing.T) {
	cfg := mustParse(t, minimalValidYAML+`
memory:
  enabled: true
`)
	if cfg.Memory.Mode != MemoryModeAuto {
		t.Fatalf("mode = %q, want %q", cfg.Memory.Mode, MemoryModeAuto)
	}
	if cfg.Memory.RequireSession {
		t.Fatal("auto mode must not require a session by default")
	}

	cfg = mustParse(t, minimalValidYAML+`
memory:
  enabled: true
  mode: model_decided
`)
	if !cfg.Memory.ModelDecided() {
		t.Fatalf("mode = %q, want model_decided", cfg.Memory.Mode)
	}
	if !cfg.Memory.RequireSession {
		t.Fatal("model_decided must require a session by default")
	}

	cfg = mustParse(t, minimalValidYAML+`
memory:
  enabled: true
  mode: model_decided
  require_session: false
`)
	if cfg.Memory.RequireSession {
		t.Fatal("explicit require_session=false was overwritten")
	}
}

func TestMemoryValidationRejectsUnknownMode(t *testing.T) {
	document := minimalValidYAML + `
memory:
  enabled: true
  mode: always
`
	_, err := Parse([]byte(document))
	if err == nil {
		t.Fatal("Parse() error = nil, want validation error")
	}
	if !strings.Contains(err.Error(), "memory.mode") {
		t.Fatalf("Parse() error = %q, want it to mention memory.mode", err)
	}
}

func TestMemoryRejectsInlineSecretKey(t *testing.T) {
	document := minimalValidYAML + `
memory:
  enabled: true
  service_secret: "raw-secret-material"
`
	if _, err := Parse([]byte(document)); err == nil {
		t.Fatal("Parse() error = nil, want unknown secret field rejection")
	} else if !strings.Contains(err.Error(), "not found in type") {
		t.Fatalf("Parse() error = %q, want unknown-field rejection", err)
	}
}
