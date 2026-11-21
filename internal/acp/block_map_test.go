package acp

import "testing"

func TestResolveBlockSpanPrefersStoredRefs(t *testing.T) {
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"a", "b"}
	block.StartRef, block.EndRef = ptr("m00010"), ptr("m00020")
	span := ResolveBlockSpan(block, map[string]string{})
	if span == nil || span.StartRef != "m00010" || span.EndRef != "m00020" {
		t.Fatalf("span = %#v", span)
	}
}

func TestResolveBlockSpanCanonicalizesDirection(t *testing.T) {
	block := newTestBlock("b1")
	block.StartRef, block.EndRef = ptr("m00020"), ptr("m00010")
	span := ResolveBlockSpan(block, map[string]string{})
	if span == nil || span.StartRef != "m00010" || span.EndRef != "m00020" {
		t.Fatalf("span = %#v", span)
	}
}

func TestResolveBlockSpanFallsBackToEffectiveIDs(t *testing.T) {
	byRaw := map[string]string{"a": "m00044", "b": "m00001", "c": "m00030"}
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"a", "b", "c"}
	span := ResolveBlockSpan(block, byRaw)
	if span == nil || span.StartRef != "m00001" || span.EndRef != "m00044" {
		t.Fatalf("span = %#v", span)
	}
}

func TestResolveBlockSpanSortsNumerically(t *testing.T) {
	byRaw := map[string]string{"a": "m00009", "b": "m000100"}
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"a", "b"}
	span := ResolveBlockSpan(block, byRaw)
	if span == nil || span.StartRef != "m00009" || span.EndRef != "m000100" {
		t.Fatalf("span = %#v", span)
	}
}

func TestResolveBlockSpanNilWhenNothingResolves(t *testing.T) {
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"gone"}
	if span := ResolveBlockSpan(block, map[string]string{}); span != nil {
		t.Fatalf("span = %#v, want nil", span)
	}
}

func TestResolveBlockSpanIgnoresBlockSpecs(t *testing.T) {
	byRaw := map[string]string{"a": "m00001", "b": "m00020"}
	block := newTestBlock("b1")
	block.Tier = Tier2
	block.EffectiveMessageIDs = []string{"a", "b"}
	block.StartRef, block.EndRef = ptr("b1"), ptr("b2")
	span := ResolveBlockSpan(block, byRaw)
	if span == nil || span.StartRef != "m00001" || span.EndRef != "m00020" {
		t.Fatalf("span = %#v", span)
	}

	block.StartRef, block.EndRef = ptr("b1"), ptr("m00020")
	span = ResolveBlockSpan(block, byRaw)
	if span == nil || span.StartRef != "m00001" || span.EndRef != "m00020" {
		t.Fatalf("mixed span = %#v", span)
	}
}

func TestActiveBlockSpansSkipsInactiveAndUnresolvable(t *testing.T) {
	state := CreateInitialState()
	state.MessageRefs = refMap(map[string]string{"a": "m00001", "b": "m00002"})
	first := newTestBlock("b1")
	first.EffectiveMessageIDs = []string{"a"}
	first.StartRef, first.EndRef = ptr("m00001"), ptr("m00001")
	inactive := newTestBlock("b2")
	inactive.Active = false
	inactive.StartRef, inactive.EndRef = ptr("m00002"), ptr("m00002")
	unresolvable := newTestBlock("b3")
	unresolvable.Tier = Tier2
	unresolvable.EffectiveMessageIDs = []string{"vanished"}
	state.Blocks = append(state.Blocks, first, inactive, unresolvable)

	spans := ActiveBlockSpans(state)
	if len(spans) != 1 || spans[0].BlockID != "b1" || spans[0].StartRef != "m00001" || spans[0].EndRef != "m00001" {
		t.Fatalf("spans = %#v", spans)
	}
}

func TestFormatCreatedBlocks(t *testing.T) {
	state := CreateInitialState()
	first := newTestBlock("b3")
	first.StartRef, first.EndRef = ptr("m00044"), ptr("m00097")
	second := newTestBlock("b4")
	second.StartRef, second.EndRef = ptr("m00103"), ptr("m00123")
	state.Blocks = append(state.Blocks, first, second)

	if got := FormatCreatedBlocks(state, []*CompressionBlock{first, second}); got != "blocks: b3=m00044–m00097, b4=m00103–m00123" {
		t.Fatalf("formatted = %q", got)
	}

	bare := newTestBlock("b5")
	bare.EffectiveMessageIDs = []string{"gone"}
	if got := FormatCreatedBlocks(state, []*CompressionBlock{bare}); got != "blocks: b5" {
		t.Fatalf("bare formatted = %q", got)
	}
	if got := FormatCreatedBlocks(state, nil); got != "" {
		t.Fatalf("empty formatted = %q", got)
	}
}
