package main

import (
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

func TestEngineConfigFromMapsSessionAffinity(t *testing.T) {
	in := config.DefaultContextCompressionConfig()
	in.SessionAffinity = config.SessionAffinityConfig{Enabled: false, ChainTTL: 3 * time.Hour}
	out := engineConfigFrom(in)
	if out.SessionAffinity == nil {
		t.Fatal("session affinity not mapped")
	}
	if out.SessionAffinity.Enabled {
		t.Fatal("session affinity enabled flag not mapped")
	}
	if out.SessionAffinity.ChainTTL != 3*time.Hour {
		t.Fatalf("chain ttl = %s, want 3h", out.SessionAffinity.ChainTTL)
	}

	in.SessionAffinity = config.SessionAffinityConfig{Enabled: true, ChainTTL: 24 * time.Hour}
	out = engineConfigFrom(in)
	if out.SessionAffinity == nil || !out.SessionAffinity.Enabled || out.SessionAffinity.ChainTTL != 24*time.Hour {
		t.Fatalf("mapped affinity = %+v", out.SessionAffinity)
	}
}

func TestEngineConfigFromMapsSavingsShare(t *testing.T) {
	in := config.DefaultContextCompressionConfig()
	if in.SavingsShareBPS != 3000 {
		t.Fatalf("config default savings share = %d, want 3000", in.SavingsShareBPS)
	}
	out := engineConfigFrom(in)
	if out.SavingsShareBPS == nil || *out.SavingsShareBPS != 3000 {
		t.Fatalf("mapped default savings share = %v, want 3000", out.SavingsShareBPS)
	}

	in.SavingsShareBPS = 5000
	out = engineConfigFrom(in)
	if out.SavingsShareBPS == nil || *out.SavingsShareBPS != 5000 {
		t.Fatalf("mapped override savings share = %v, want 5000", out.SavingsShareBPS)
	}

	// The mapping must copy the scalar, never alias the config struct.
	in.SavingsShareBPS = 0
	if out.SavingsShareBPS == nil || *out.SavingsShareBPS != 5000 {
		t.Fatalf("mapped savings share was aliased: %v", out.SavingsShareBPS)
	}
}
