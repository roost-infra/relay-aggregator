package config

import (
	"strings"
	"testing"
	"time"
)

func TestPreflightDefaultsAreDisabled(t *testing.T) {
	cfg, err := Parse(withoutCompressionSection(t))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	pf := cfg.ContextCompression.Preflight
	if pf.Enabled {
		t.Fatal("preflight must default to disabled")
	}
	if pf.TargetPct != 0.75 || pf.WallPct != 0.95 {
		t.Fatalf("bands = %v/%v, want 0.75/0.95", pf.TargetPct, pf.WallPct)
	}
	if pf.BatchRanges != 8 || pf.MinGainTokens != 4096 || pf.MaxRounds != 4 {
		t.Fatalf("defaults = %+v", pf)
	}
	if pf.Timeout != 60*time.Second {
		t.Fatalf("timeout = %s, want 60s", pf.Timeout)
	}
}

func TestPreflightPartialSectionKeepsDefaults(t *testing.T) {
	body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  preflight:
    enabled: true
    target_pct: 0.6
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	pf := cfg.ContextCompression.Preflight
	if !pf.Enabled {
		t.Fatal("explicit enabled=true was dropped")
	}
	if pf.TargetPct != 0.6 {
		t.Fatalf("target_pct = %v, want 0.6", pf.TargetPct)
	}
	if pf.WallPct != 0.95 || pf.BatchRanges != 8 || pf.MaxRounds != 4 || pf.MinGainTokens != 4096 {
		t.Fatalf("omitted knobs lost their defaults: %+v", pf)
	}
}

func TestPreflightRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		name  string
		extra string
		want  string
	}{
		{"wall below target", "    target_pct: 0.9\n    wall_pct: 0.8\n", "wall_pct"},
		{"target out of range", "    target_pct: 1.5\n", "target_pct"},
		{"batch out of range", "    batch_ranges: 64\n", "batch_ranges"},
		{"rounds out of range", "    max_rounds: 0\n", "max_rounds"},
		{"timeout too long", "    timeout: 1h\n", "timeout"},
		{"negative gain", "    min_gain_tokens: -1\n", "min_gain_tokens"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  preflight:
    enabled: true
` + tc.extra
			_, err := Parse([]byte(body))
			if err == nil {
				t.Fatalf("configuration accepted, want a %q error", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to name %q", err, tc.want)
			}
		})
	}
}

func TestPreflightExplicitDisableSticks(t *testing.T) {
	body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  preflight:
    enabled: false
    batch_ranges: 2
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	pf := cfg.ContextCompression.Preflight
	if pf.Enabled {
		t.Fatal("explicit enabled=false was dropped")
	}
	if pf.BatchRanges != 2 {
		t.Fatalf("batch_ranges = %d, want 2", pf.BatchRanges)
	}
}
