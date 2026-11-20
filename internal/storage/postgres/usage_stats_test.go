package postgres

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
	"github.com/JingxuanC/relay-aggregator/migrations"
)

func TestEncodeUsageStatsJSONB(t *testing.T) {
	t.Parallel()
	if got := encodeUsageStats(nil); got != nil {
		t.Fatalf("nil usage stats = %q, want SQL NULL", got)
	}

	cost := int64(1616)
	stats := &usage.UsageStats{
		Model:             "deepseek-v4-pro",
		Requests:          1,
		InputTokens:       33404,
		OutputTokens:      256,
		CacheReadTokens:   8192,
		CacheWriteTokens:  0,
		UpstreamCostMinor: &cost,
	}
	encoded := encodeUsageStats(stats)
	var decoded usage.UsageStats
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode encoded usage stats: %v", err)
	}
	if decoded.Model != stats.Model || decoded.InputTokens != stats.InputTokens || decoded.UpstreamCostMinor == nil || *decoded.UpstreamCostMinor != cost {
		t.Fatalf("round-trip = %+v, want %+v", decoded, stats)
	}
}

func TestUsageStatsMigrationAddsNullableOutboxColumn(t *testing.T) {
	t.Parallel()
	body, err := migrations.FS.ReadFile("0007_settlement_usage.sql")
	if err != nil {
		t.Fatalf("read usage migration: %v", err)
	}
	// Inspect the DDL only: the header comment explains the nullability and
	// would otherwise trip the keyword checks below.
	var ddl []string
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "--") {
			continue
		}
		ddl = append(ddl, line)
	}
	schema := strings.ToLower(strings.Join(ddl, " "))
	if !strings.Contains(schema, "alter table outbox") || !strings.Contains(schema, "usage jsonb") {
		t.Fatalf("usage migration does not add a nullable jsonb usage column: %s", body)
	}
	if strings.Contains(schema, "not null") || strings.Contains(schema, "default") {
		t.Fatalf("usage column must stay nullable without a default for backward compatibility: %s", body)
	}
}
