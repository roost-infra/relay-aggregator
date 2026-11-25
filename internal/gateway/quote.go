package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// pricingModeFor resolves the downstream pricing mode for a model, falling
// back to the global billing pricing mode.
func (h *Handler) pricingModeFor(model config.ModelConfig) (pricing.Mode, error) {
	kind := model.PricingMode
	if kind == "" {
		kind = h.deps.Config.Billing.PricingMode
	}
	switch kind {
	case config.PricingModeMultiplier:
		return pricing.Mode{Kind: pricing.ModeMultiplier, MultiplierBPS: model.DownstreamMultiplierBPS}, nil
	case config.PricingModeSpread:
		return pricing.Mode{
			Kind: pricing.ModeSpread,
			Spread: pricing.ComponentAmounts{
				Input:      model.SpreadMinorPerMillion.Input,
				Output:     model.SpreadMinorPerMillion.Output,
				CacheRead:  model.SpreadMinorPerMillion.CacheRead,
				CacheWrite: model.SpreadMinorPerMillion.CacheWrite,
			},
		}, nil
	case config.PricingModeCommission:
		return pricing.Mode{Kind: pricing.ModeCommission, CommissionBPS: model.CommissionBPS}, nil
	case config.PricingModeRetail:
		// Billing V2: the configured upstream price is the retail price.
		return pricing.Mode{Kind: pricing.ModeRetail}, nil
	default:
		return pricing.Mode{}, fmt.Errorf("gateway: unknown pricing mode %q", kind)
	}
}

// reservationAmount computes the conservative reservation upper bound: the
// highest downstream charge among all configured upstream prices in the
// platform currency, plus the configured headroom. Routing happens after the
// reservation, so the bound must cover every candidate the router might pick.
//
// The price of each candidate is resolved at the request start instant and the
// estimated prompt length, so a long-context tier or a peak window is part of
// the upper bound. Using the start instant (not the settle instant) matches the
// settlement rule: a request that started in a peak window stays peak.
func (h *Handler) reservationAmount(modelName, currency string, mode pricing.Mode, usage pricing.Usage, at time.Time) (int64, *apiError) {
	catalog := h.deps.Catalog.Snapshot()
	var maxCharge int64
	var priced, modelSeen bool
	for _, up := range catalog.Upstreams {
		mp, ok := up.Models[modelName]
		if !ok {
			continue
		}
		modelSeen = true
		if mp.Currency != currency {
			continue
		}
		price, err := mp.PriceFor(usage.Input, at)
		if err != nil {
			return 0, &apiError{status: http.StatusInternalServerError, code: CodeInternalError, message: "pricing tier or peak window is invalid"}
		}
		charge, err := pricing.Charge(usage, price, mode)
		if err != nil {
			return 0, &apiError{status: http.StatusInternalServerError, code: CodeInternalError, message: "pricing arithmetic overflow"}
		}
		if !priced || charge > maxCharge {
			maxCharge = charge
		}
		priced = true
	}
	if !priced {
		if !modelSeen {
			return 0, &apiError{status: http.StatusServiceUnavailable, code: CodePriceUnavailable, message: "no configured price for the requested model"}
		}
		return 0, &apiError{status: http.StatusServiceUnavailable, code: CodeNoEligibleUpstream, message: "no upstream price in the platform currency"}
	}
	amount, err := pricing.AddHeadroom(maxCharge, h.deps.Config.Billing.ReservationHeadroomBPS)
	if err != nil {
		return 0, &apiError{status: http.StatusInternalServerError, code: CodeInternalError, message: "pricing arithmetic overflow"}
	}
	return amount, nil
}

func priceOf(mp upstream.ModelPrice) pricing.Price {
	return pricing.Price{
		Currency:   mp.Currency,
		Input:      mp.Input,
		Output:     mp.Output,
		CacheRead:  mp.CacheRead,
		CacheWrite: mp.CacheWrite,
	}
}

func usageOf(t upstream.TokenUsage) pricing.Usage {
	return pricing.Usage{Input: t.Input, Output: t.Output, CacheRead: t.CacheRead, CacheWrite: t.CacheWrite}
}

// statsUsageForPlan selects the token view reported in usage_stats. For a
// compressed settlement the console needs the actual upstream meter (including
// cache_read/cache_write), not the charge view: the cache-hit denominator must
// reflect what the provider actually served. A non-compressed plan keeps its
// single usage object unchanged.
func statsUsageForPlan(plan billing.SettlePlan) pricing.Usage {
	if plan.UpstreamUsage != nil {
		return *plan.UpstreamUsage
	}
	return plan.Usage
}

// usageStatsForSettle builds the optional per-settlement usage object from the
// final usage used to price the settlement. After compression is applied,
// used is exactly the usage the money was computed from (billable or upstream
// depending on billing_mode); before that it is the attempt's reported usage.
// The upstream cost is copied only when known: nil means the cost is unknown and
// the field is omitted rather than reported as zero.
func usageStatsForSettle(model, sessionID string, used pricing.Usage, upstreamCost *int64) *usage.UsageStats {
	model = strings.TrimSpace(model)
	if model == "" && used.Input == 0 && used.Output == 0 &&
		used.CacheRead == 0 && used.CacheWrite == 0 && upstreamCost == nil {
		// No usage was reported: omit the object entirely.
		return nil
	}
	stats := &usage.UsageStats{
		Model:            model,
		SessionID:        sessionID,
		Requests:         1,
		InputTokens:      used.Input,
		OutputTokens:     used.Output,
		CacheReadTokens:  used.CacheRead,
		CacheWriteTokens: used.CacheWrite,
	}
	if upstreamCost != nil {
		cost := *upstreamCost
		stats.UpstreamCostMinor = &cost
	}
	return stats
}

// routingSnapshot binds catalog, health and policy into one immutable value.
func (h *Handler) routingSnapshot() router.Snapshot {
	return router.Snapshot{
		Catalog:          h.deps.Catalog.Snapshot(),
		Health:           h.deps.Health.Snapshot(),
		PriceSnapshotTTL: h.deps.Config.Routing.PriceSnapshotTTL,
		LatencyWeights:   h.deps.Config.Routing.LatencyWeights,
		Now:              h.now(),
	}
}

func (h *Handler) strategyFor(model config.ModelConfig) string {
	if model.Strategy != "" {
		return model.Strategy
	}
	return h.deps.Config.Routing.DefaultStrategy
}

// outputCap applies require_max_tokens and the configured output cap to a chat
// completion request.
func (h *Handler) outputCap(req *chatCompletionRequest) (int64, *apiError) {
	requested := int64(0)
	if req.MaxTokens != nil {
		requested = *req.MaxTokens
	} else if req.MaxCompletionTokens != nil {
		requested = *req.MaxCompletionTokens
	}
	return h.outputCapFor(requested)
}

// outputCapFor applies require_max_tokens and the configured output cap to a
// protocol-neutral requested output limit. A zero value means the client did
// not provide one.
func (h *Handler) outputCapFor(requested int64) (int64, *apiError) {
	if requested < 0 {
		return 0, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "max_tokens must not be negative"}
	}
	def := h.deps.Config.Billing.DefaultMaxOutputTokens
	if def <= 0 {
		def = 4096
	}
	if requested == 0 {
		if h.deps.Config.Billing.RequireMaxTokens {
			return 0, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "max_tokens is required by policy"}
		}
		requested = def
	}
	if requested > def {
		requested = def
	}
	return requested, nil
}

// reservationQuote is the pre-reservation price/currency check. It returns the
// amount to reserve.
func (h *Handler) reservationQuote(model config.ModelConfig, currency string, inputEstimate, outputCap int64, at time.Time) (pricing.Mode, int64, *apiError) {
	mode, err := h.pricingModeFor(model)
	if err != nil {
		return pricing.Mode{}, 0, &apiError{status: http.StatusInternalServerError, code: CodeInternalError, message: "invalid pricing configuration"}
	}
	amount, apiErr := h.reservationAmount(model.PublicName, currency, mode, pricing.Usage{Input: inputEstimate, Output: outputCap}, at)
	if apiErr != nil {
		return pricing.Mode{}, 0, apiErr
	}
	return mode, amount, nil
}

// authAPIError maps a platform authorize error onto a downstream error.
func authAPIError(err error) apiError {
	var platformErr *billing.PlatformError
	if errors.As(err, &platformErr) {
		switch platformErr.Kind {
		case billing.PlatformKindUnauthorized, billing.PlatformKindRejected:
			return apiError{status: http.StatusUnauthorized, code: CodeUnauthorized, message: "api key is invalid"}
		default:
			return apiError{status: http.StatusServiceUnavailable, code: CodePlatformUnavailable, message: "platform is unavailable"}
		}
	}
	return apiError{status: http.StatusServiceUnavailable, code: CodePlatformUnavailable, message: "platform is unavailable"}
}

// reserveAPIError maps a reservation failure onto a downstream error and the
// request state the gateway should record.
func reserveAPIError(err error) (apiError, usage.RequestState) {
	var platformErr *billing.PlatformError
	if errors.As(err, &platformErr) {
		switch platformErr.Kind {
		case billing.PlatformKindRejected:
			if platformErr.Code == "insufficient_balance" {
				return apiError{status: http.StatusPaymentRequired, code: CodeInsufficientBalance, message: "insufficient balance"}, usage.RequestReserveRejected
			}
			return apiError{status: http.StatusPaymentRequired, code: CodeInsufficientBalance, message: "reservation rejected"}, usage.RequestReserveRejected
		case billing.PlatformKindUnauthorized:
			return apiError{status: http.StatusUnauthorized, code: CodeUnauthorized, message: "api key is invalid"}, usage.RequestReserveRejected
		case billing.PlatformKindConflict, billing.PlatformKindExpired:
			return apiError{status: http.StatusServiceUnavailable, code: CodePlatformUnavailable, message: "platform reservation conflict"}, usage.RequestReserveUnknown
		default:
			return apiError{status: http.StatusServiceUnavailable, code: CodePlatformUnavailable, message: "platform reservation result unknown"}, usage.RequestReserveUnknown
		}
	}
	return apiError{status: http.StatusServiceUnavailable, code: CodePlatformUnavailable, message: "platform reservation failed"}, usage.RequestReserveUnknown
}
