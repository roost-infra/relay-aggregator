package engine

import (
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func TestDiffLinesLocalizedEdit(t *testing.T) {
	t.Parallel()
	hunks, ok := diffLines("alpha\nbeta\ngamma\ndelta\nepsilon", "alpha\nbeta\nGAMMA\ndelta\nepsilon")
	if !ok {
		t.Fatal("localized edit rejected")
	}
	if len(hunks) != 1 {
		t.Fatalf("hunks = %d, want 1: %#v", len(hunks), hunks)
	}
	for _, want := range []string{"  alpha", "  beta", "-gamma", "+GAMMA", "  delta", "  epsilon"} {
		if !strings.Contains(hunks[0], want) {
			t.Fatalf("hunk %q lacks %q", hunks[0], want)
		}
	}
}

func TestDiffLinesStructuralChangeRejected(t *testing.T) {
	t.Parallel()
	if _, ok := diffLines("one\ntwo\nthree", "completely\ndifferent\ncontent"); ok {
		t.Fatal("structural change accepted as localized")
	}
}

func TestDiffLinesOversizedRejected(t *testing.T) {
	t.Parallel()
	oldText := strings.Repeat("line\n", diffMaxLines+1)
	if _, ok := diffLines(oldText, oldText+"tail"); ok {
		t.Fatal("oversized head diffed")
	}
}

func TestReconcileSystemAnchorCaptureRepeatAndPersistence(t *testing.T) {
	t.Parallel()
	var state core.State
	outcome := reconcileSystemAnchor(&state, anchorSurfaceAnthropic, "head v1")
	if outcome.Outbound != "head v1" || outcome.Action != "anchor_captured" || outcome.Changed {
		t.Fatalf("outcome = %+v", outcome)
	}
	anchor, ok := state.AnchorFor(anchorSurfaceAnthropic)
	if !ok || anchor.Anchor != "head v1" || anchor.LastSeen != "head v1" {
		t.Fatalf("anchor = %+v", anchor)
	}

	// A repeat is a no-op: same outbound head, no new note.
	repeat := reconcileSystemAnchor(&state, anchorSurfaceAnthropic, "head v1")
	if repeat.Outbound != "head v1" || len(repeat.Notes) != 0 || repeat.Changed {
		t.Fatalf("repeat = %+v", repeat)
	}
	if repeat.Action != "" {
		t.Fatalf("repeat action = %q, want empty", repeat.Action)
	}
}

func TestReconcileSystemAnchorLocalizedChangeAppendsNote(t *testing.T) {
	t.Parallel()
	var state core.State
	oldText := "AGENTS.md\n- rule one\n- rule two\n- rule three"
	reconcileSystemAnchor(&state, anchorSurfaceAnthropic, oldText)

	outcome := reconcileSystemAnchor(&state, anchorSurfaceAnthropic, "AGENTS.md\n- rule one\n- rule two CHANGED\n- rule three")
	if outcome.Outbound != oldText {
		t.Fatalf("outbound changed on localized edit: %q", outcome.Outbound)
	}
	if outcome.Action != "anchor_note_appended" || !outcome.Changed {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(outcome.Notes) != 1 || !strings.Contains(outcome.Notes[0], anchorUpdateMarker) {
		t.Fatalf("notes = %#v", outcome.Notes)
	}
	if !strings.Contains(outcome.Notes[0], "-- rule two") || !strings.Contains(outcome.Notes[0], "+- rule two CHANGED") {
		t.Fatalf("note lacks the diff: %q", outcome.Notes[0])
	}

	// The next request already carrying the new head keeps the note but does not
	// duplicate it.
	again := reconcileSystemAnchor(&state, anchorSurfaceAnthropic, "AGENTS.md\n- rule one\n- rule two CHANGED\n- rule three")
	if len(again.Notes) != 1 || again.Outbound != oldText {
		t.Fatalf("again = %+v", again)
	}
	anchor, _ := state.AnchorFor(anchorSurfaceAnthropic)
	if len(anchor.Notes) != 1 {
		t.Fatalf("persisted notes = %#v", anchor.Notes)
	}
}

func TestReconcileSystemAnchorComposesSequentialNotes(t *testing.T) {
	t.Parallel()
	var state core.State
	base := "head\n- one\n- two\n- three\n- four"
	reconcileSystemAnchor(&state, anchorSurfaceAnthropic, base)
	reconcileSystemAnchor(&state, anchorSurfaceAnthropic, "head\n- ONE\n- two\n- three\n- four")
	outcome := reconcileSystemAnchor(&state, anchorSurfaceAnthropic, "head\n- ONE\n- two\n- THREE\n- four")
	if len(outcome.Notes) != 2 {
		t.Fatalf("notes = %d, want 2", len(outcome.Notes))
	}
	if outcome.Outbound != base {
		t.Fatalf("anchor moved: %q", outcome.Outbound)
	}
}

func TestReconcileSystemAnchorStructuralChangeReplaces(t *testing.T) {
	t.Parallel()
	var state core.State
	reconcileSystemAnchor(&state, anchorSurfaceAnthropic, "one\ntwo\nthree")
	outcome := reconcileSystemAnchor(&state, anchorSurfaceAnthropic, "totally\ndifferent\nhead\nwith\nnew\nlines")
	if outcome.Outbound != "totally\ndifferent\nhead\nwith\nnew\nlines" {
		t.Fatalf("structural change did not adopt the new head: %q", outcome.Outbound)
	}
	if outcome.Action != "anchor_replaced_structural" || len(outcome.Notes) != 0 {
		t.Fatalf("outcome = %+v", outcome)
	}
	anchor, _ := state.AnchorFor(anchorSurfaceAnthropic)
	if anchor.Anchor != outcome.Outbound || len(anchor.Notes) != 0 {
		t.Fatalf("anchor = %+v", anchor)
	}
}

func TestReconcileSystemAnchorRemovalKeepsAnchorWithNote(t *testing.T) {
	t.Parallel()
	var state core.State
	anchorText := "persistent head\nline two"
	reconcileSystemAnchor(&state, anchorSurfaceAnthropic, anchorText)
	outcome := reconcileSystemAnchor(&state, anchorSurfaceAnthropic, "")
	if outcome.Outbound != anchorText {
		t.Fatalf("removal broke the anchor: %q", outcome.Outbound)
	}
	if len(outcome.Notes) != 1 || outcome.Notes[0] != anchorRemovedNote {
		t.Fatalf("notes = %#v", outcome.Notes)
	}
}

func TestReconcileSystemAnchorChurnGuardReplaces(t *testing.T) {
	t.Parallel()
	var state core.State
	lines := make([]string, 20)
	for i := range lines {
		lines[i] = "line " + strings.Repeat("x", i+1)
	}
	reconcileSystemAnchor(&state, anchorSurfaceAnthropic, strings.Join(lines, "\n"))
	replaced := false
	for i := 0; i < anchorMaxNotes+1; i++ {
		mutated := append([]string(nil), lines...)
		mutated[i%len(mutated)] = mutated[i%len(mutated)] + " changed"
		outcome := reconcileSystemAnchor(&state, anchorSurfaceAnthropic, strings.Join(mutated, "\n"))
		if outcome.Action == "anchor_replaced_churn" {
			replaced = true
			if len(outcome.Notes) != 0 {
				t.Fatalf("churn replacement kept notes: %#v", outcome.Notes)
			}
			break
		}
	}
	if !replaced {
		t.Fatal("churn guard never tripped")
	}
}
