package acp

import (
	"strings"
	"testing"
)

// Go-specific edges the TypeScript golden corpus cannot express: nil plugin
// fields, an explicitly empty plugin list, slice-identity preservation, and
// V8's exact toFixed decisions.

func TestCrushHostPluginNilFieldsFailOpen(t *testing.T) {
	ResetCrushPlugins()
	defer ResetCrushPlugins()
	text := "[" + strings.TrimSuffix(strings.Repeat(`{"a":1,"b":"x","c":true},`, 8), ",") + "]"
	if got := CrushText(text, CrushOptions{Plugins: []CrushPluginDef{{ID: "no-run", Kinds: []CrushKind{CrushKindJSON}}}}); got != nil {
		t.Fatalf("nil Run should fail open, got %#v", got)
	}
	if got := CrushText(text, CrushOptions{Plugins: []CrushPluginDef{}}); got != nil {
		t.Fatalf("an explicitly empty plugin list must not fall back to the registry, got %#v", got)
	}
	if got := CrushText(text, CrushOptions{}); got == nil || got.Strategy != "json-fold" {
		t.Fatalf("nil plugin list should use the registry, got %#v", got)
	}
}

func TestApplyCrushToMessagesReturnsInputSliceWhenUnchanged(t *testing.T) {
	config := DefaultConfig(100_000, ConfigOverrides{
		Absorb: &AbsorbConfigOverrides{Enabled: ptr(true), MinToolTokens: ptr(100), ExcludeTools: []string{}},
		Crush:  &CrushConfigOverrides{Enabled: ptr(true), MinReduction: ptr(0.1)},
	})
	messages := []CoreMessage{testMessage("m1", RoleUser), testMessage("m2", RoleAssistant)}
	got := ApplyCrushToMessages(messages, config, 1000, DefaultCountTokens)
	if got.CrushedCount != 0 || got.DistilledCount != 0 {
		t.Fatalf("counts = %d/%d, want 0/0", got.CrushedCount, got.DistilledCount)
	}
	if len(got.Messages) != len(messages) || &got.Messages[0] != &messages[0] {
		t.Fatal("unchanged ApplyCrushToMessages must return the input slice")
	}
}

// Expected values were read from V8: (-1.25).toFixed(1) === "-1.3" and
// (0.15).toFixed(1) === "0.1" because V8 rounds the exact binary value.
func TestJSToFixedMatchesV8(t *testing.T) {
	cases := []struct {
		value  float64
		digits int
		want   string
	}{
		{1.25, 1, "1.3"},
		{1.35, 1, "1.4"},
		{0.05, 1, "0.1"},
		{1.005, 2, "1.00"},
		{2.5, 0, "3"},
		{-1.25, 1, "-1.3"},
		{-0.04, 1, "-0.0"},
		{-0.25, 0, "-0"},
		{999.95, 1, "1000.0"},
		{12.35, 1, "12.3"},
		{0.15, 1, "0.1"},
		{2.675, 2, "2.67"},
		{8.15, 1, "8.2"},
		{0.1 + 0.2, 1, "0.3"},
	}
	for _, test := range cases {
		if got := jsToFixed(test.value, test.digits); got != test.want {
			t.Fatalf("jsToFixed(%v, %d) = %q, want %q", test.value, test.digits, got, test.want)
		}
	}
}
