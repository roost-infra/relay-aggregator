package gateway

import (
	"strings"
	"testing"
)

func TestTruncateRunes(t *testing.T) {
	short := "用户：hi\n助手：ok"
	if got := truncateRunes(short, 4000); got != short {
		t.Fatalf("short text changed: %q", got)
	}
	long := strings.Repeat("记", 5000)
	got := truncateRunes(long, 4000)
	if len([]rune(got)) != 4000 {
		t.Fatalf("rune length = %d, want 4000", len([]rune(got)))
	}
}
