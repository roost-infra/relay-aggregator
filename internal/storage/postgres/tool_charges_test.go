package postgres

import (
	"encoding/json"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

func TestEncodeToolChargesJSONB(t *testing.T) {
	t.Parallel()
	if got := string(encodeToolCharges(nil)); got != "[]" {
		t.Fatalf("nil breakdown = %s, want [] so the column is never null", got)
	}

	charges := []usage.ToolCharge{{
		Tool:              "search",
		Unit:              "call",
		Quantity:          1,
		UnitPriceMicro:    7000,
		AmountMinor:       7,
		ProviderCostMicro: 750,
		Status:            "succeeded",
	}}
	encoded := encodeToolCharges(charges)
	var decoded []usage.ToolCharge
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode encoded charges: %v", err)
	}
	if len(decoded) != 1 || decoded[0].Tool != "search" || decoded[0].AmountMinor != 7 {
		t.Fatalf("round-trip = %+v", decoded)
	}
}
