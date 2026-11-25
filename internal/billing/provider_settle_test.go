package billing

import (
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/pricing"
)

func TestSettleV2PayloadCarriesProviderIdentity(t *testing.T) {
	plan := SettlePlan{
		Model:          "gpt-6-astra",
		UpstreamID:     "fyt",
		ProviderID:     "fyt-codeplan",
		ProviderPlanID: "fyt-codeplan-starter",
		Usage:          pricing.Usage{Input: 1000, Output: 10},
	}
	payload := settleV2Payload(plan, nil)
	if payload.ProviderID != "fyt-codeplan" || payload.ProviderPlanID != "fyt-codeplan-starter" {
		t.Fatalf("provider identity = %q/%q", payload.ProviderID, payload.ProviderPlanID)
	}
}
