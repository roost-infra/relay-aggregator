package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// Default per-request limits. They are applied when the configuration leaves a
// limit unset (zero). Configuration validation rejects non-positive explicit
// values, so a zero here means "use the default".
const (
	DefaultMaxCallsPerRequest = 8
	DefaultMaxRounds          = 4
)

// Options configures a Registry.
type Options struct {
	// Providers is the registered provider set, in advertisement order.
	Providers []Provider
	// EnabledProviders selects providers by name. Empty enables every
	// registered provider.
	EnabledProviders []string
	// MaxCallsPerRequest bounds provider executions per downstream request.
	MaxCallsPerRequest int
	// MaxRounds bounds how many tool-execution rounds a request may run.
	MaxRounds int
	// Models is an optional allowlist of public model names. Empty means all
	// models.
	Models []string
	// ExcludeModels is an optional denylist. It wins over Models.
	ExcludeModels []string
	// Pricing maps tool names to their per-unit price. A nil or empty map keeps
	// the Phase 1 behaviour: tools execute and are metered for logs but produce
	// no billable charge. A non-empty map turns on the priced allowlist: only
	// tools with an enabled, positive price are advertised and executed.
	Pricing map[string]Price
	// FreeTools names tools that are advertised even in priced mode but never
	// billed. They must not also appear in Pricing. A free tool still needs a
	// provider definition; unknown names produce a warning.
	FreeTools []string
}

// Registry is the immutable, per-process tool registry. It answers which tools
// are advertised for a request and executes calls. It holds no request state;
// the gateway owns the per-request budget.
type Registry struct {
	providers   []Provider
	definitions []wire.ToolDef
	byTool      map[string]Provider
	enabled     bool
	maxCalls    int
	maxRounds   int
	models      map[string]bool
	exclude     map[string]bool
	prices      map[string]Price
	priced      bool
	free        map[string]bool
	warnings    []string
}

// New builds and validates a registry.
func New(opts Options) (*Registry, error) {
	if len(opts.Providers) == 0 {
		return nil, fmt.Errorf("tools: at least one provider is required")
	}
	maxCalls := opts.MaxCallsPerRequest
	if maxCalls == 0 {
		maxCalls = DefaultMaxCallsPerRequest
	}
	maxRounds := opts.MaxRounds
	if maxRounds == 0 {
		maxRounds = DefaultMaxRounds
	}
	if maxCalls < 1 {
		return nil, fmt.Errorf("tools: max calls per request must be >= 1, got %d", maxCalls)
	}
	if maxRounds < 1 {
		return nil, fmt.Errorf("tools: max rounds must be >= 1, got %d", maxRounds)
	}

	enabled := make(map[string]bool, len(opts.Providers))
	if len(opts.EnabledProviders) == 0 {
		for _, provider := range opts.Providers {
			enabled[provider.Name()] = true
		}
	} else {
		for _, name := range opts.EnabledProviders {
			enabled[strings.TrimSpace(name)] = true
		}
	}

	registry := &Registry{
		byTool:    make(map[string]Provider),
		maxCalls:  maxCalls,
		maxRounds: maxRounds,
		models:    make(map[string]bool, len(opts.Models)),
		exclude:   make(map[string]bool, len(opts.ExcludeModels)),
		prices:    make(map[string]Price, len(opts.Pricing)),
		// A non-nil pricing map means "billable mode". An explicitly empty but
		// non-nil map is a fully priced-out surface (every tool disabled or
		// unpriced), not free mode.
		priced: opts.Pricing != nil,
	}
	configuredPrices := make(map[string]Price, len(opts.Pricing))
	for name, price := range opts.Pricing {
		name = normalizePriceName(name)
		if name == "" {
			return nil, fmt.Errorf("tools: pricing must not contain an empty tool name")
		}
		if price.Unit == "" {
			price.Unit = UnitCall
		}
		if err := price.Validate(); err != nil {
			return nil, err
		}
		configuredPrices[name] = price
	}
	// Free tools are advertised even when the registry is in priced mode. A tool
	// cannot be both free and priced: that conflict would silently drop the
	// charge, so it is a startup error.
	registry.free = make(map[string]bool, len(opts.FreeTools))
	for _, raw := range opts.FreeTools {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, fmt.Errorf("tools: free tools must not contain an empty tool name")
		}
		if registry.free[name] {
			return nil, fmt.Errorf("tools: duplicate free tool %q", name)
		}
		if _, priced := configuredPrices[name]; priced {
			return nil, fmt.Errorf("tools: tool %q is both free and priced", name)
		}
		registry.free[name] = true
	}
	for _, model := range opts.Models {
		model = strings.TrimSpace(model)
		if model == "" {
			return nil, fmt.Errorf("tools: model allowlist must not contain an empty entry")
		}
		if registry.models[model] {
			return nil, fmt.Errorf("tools: duplicate model %q in allowlist", model)
		}
		registry.models[model] = true
	}
	for _, model := range opts.ExcludeModels {
		model = strings.TrimSpace(model)
		if model == "" {
			return nil, fmt.Errorf("tools: model denylist must not contain an empty entry")
		}
		if registry.exclude[model] {
			return nil, fmt.Errorf("tools: duplicate model %q in denylist", model)
		}
		if registry.models[model] {
			return nil, fmt.Errorf("tools: model %q appears in both the allowlist and the denylist", model)
		}
		registry.exclude[model] = true
	}

	seenProvider := make(map[string]bool, len(opts.Providers))
	seenTool := make(map[string]bool)
	for _, provider := range opts.Providers {
		name := strings.TrimSpace(provider.Name())
		if name == "" {
			return nil, fmt.Errorf("tools: provider name must not be empty")
		}
		if seenProvider[name] {
			return nil, fmt.Errorf("tools: duplicate provider %q", name)
		}
		seenProvider[name] = true
		if !enabled[name] {
			continue
		}
		registry.providers = append(registry.providers, provider)
		for _, def := range provider.Definitions() {
			def.Name = strings.TrimSpace(def.Name)
			if def.Name == "" {
				return nil, fmt.Errorf("tools: provider %q returned a tool with an empty name", name)
			}
			if seenTool[def.Name] {
				return nil, fmt.Errorf("tools: duplicate tool name %q", def.Name)
			}
			free := registry.free[def.Name]
			if registry.priced && !free {
				price, ok := configuredPrices[def.Name]
				if !ok {
					registry.warnings = append(registry.warnings,
						fmt.Sprintf("tool %q is not advertised: no tools.pricing entry", def.Name))
					continue
				}
				if price.UnitPriceMicro <= 0 {
					registry.warnings = append(registry.warnings,
						fmt.Sprintf("tool %q is not advertised: its price is zero or disabled", def.Name))
					continue
				}
				registry.prices[def.Name] = price
			}
			seenTool[def.Name] = true
			registry.definitions = append(registry.definitions, def)
			registry.byTool[def.Name] = provider
		}
	}
	for name := range registry.free {
		if !seenTool[name] {
			registry.warnings = append(registry.warnings,
				fmt.Sprintf("free tool %q is not advertised: no enabled provider defines it", name))
		}
	}
	if len(registry.byTool) == 0 {
		if registry.priced {
			// A fully priced-out surface is not a startup error: the safe
			// behaviour is to serve normal token requests with no tools. The
			// warning tells the operator why the tools disappeared.
			registry.warnings = append(registry.warnings,
				"no tool has an enabled price; the Roost tool surface is disabled")
			registry.enabled = false
			return registry, nil
		}
		return nil, fmt.Errorf("tools: no enabled provider contributes a tool definition")
	}
	registry.enabled = true
	if !registry.priced {
		// A free-only surface (for example model-decided memory) is
		// intentionally unbilled; the Phase 1 warning is only useful when a
		// billable-looking tool is actually advertised.
		for name := range registry.byTool {
			if !registry.free[name] {
				registry.warnings = append(registry.warnings,
					"tools.pricing is empty: tools execute without billing (Phase 1 behavior)")
				break
			}
		}
	}
	return registry, nil
}

// Enabled reports whether the registry advertises at least one tool.
func (r *Registry) Enabled() bool { return r != nil && r.enabled }

// AllowsModel reports whether tools may be injected for model. An empty
// allowlist allows every model; the denylist always wins.
func (r *Registry) AllowsModel(model string) bool {
	if r == nil || !r.enabled {
		return false
	}
	model = strings.TrimSpace(model)
	if r.exclude[model] {
		return false
	}
	if len(r.models) > 0 {
		return r.models[model]
	}
	return true
}

// Priced reports whether the registry is in the priced (billable) mode.
func (r *Registry) Priced() bool { return r != nil && r.enabled && r.priced }

// Warnings returns content-free configuration warnings accumulated by New. The
// composition root logs them once at startup.
func (r *Registry) Warnings() []string {
	if r == nil {
		return nil
	}
	return append([]string(nil), r.warnings...)
}

// IsFree reports whether tool is advertised as free (never billed).
func (r *Registry) IsFree(tool string) bool {
	if r == nil {
		return false
	}
	return r.free[strings.TrimSpace(tool)]
}

// PriceFor returns the configured price of an advertised priced tool.
func (r *Registry) PriceFor(tool string) (Price, bool) {
	if r == nil || !r.priced {
		return Price{}, false
	}
	price, ok := r.prices[strings.TrimSpace(tool)]
	return price, ok
}

// ChargeFor converts one successful call's usage into a billable line. It
// returns false in free mode, for an unadvertised tool, or when the usage did
// not meter the configured unit.
func (r *Registry) ChargeFor(tool string, usage Usage) (Charge, bool) {
	price, ok := r.PriceFor(tool)
	if !ok {
		return Charge{}, false
	}
	return price.Charge(strings.TrimSpace(tool), usage)
}

// MaxUnitPriceMicro returns the largest configured per-unit price among the
// advertised tools. It is the worst-case single-call budget used by the
// reservation headroom.
func (r *Registry) MaxUnitPriceMicro() int64 {
	if r == nil {
		return 0
	}
	var max int64
	for _, price := range r.prices {
		if price.UnitPriceMicro > max {
			max = price.UnitPriceMicro
		}
	}
	return max
}

// ReservationMinor returns the conservative tool headroom for a request:
// max_calls_per_request times the most expensive advertised unit price,
// rounded up to a minor unit. It is zero in free mode or when the registry has
// no priced tools.
func (r *Registry) ReservationMinor() (int64, bool) {
	if r == nil || !r.priced || !r.enabled {
		return 0, true
	}
	return reservationMinor(r.MaxUnitPriceMicro(), int64(r.MaxCallsPerRequest()))
}

// MaxCallsPerRequest returns the configured execution budget.
func (r *Registry) MaxCallsPerRequest() int {
	if r == nil || r.maxCalls <= 0 {
		return DefaultMaxCallsPerRequest
	}
	return r.maxCalls
}

// MaxRounds returns the configured tool-round budget.
func (r *Registry) MaxRounds() int {
	if r == nil || r.maxRounds <= 0 {
		return DefaultMaxRounds
	}
	return r.maxRounds
}

// Definitions returns the advertised tool surface in stable provider order.
// The returned slice is a copy; the definitions themselves are read-only.
func (r *Registry) Definitions() []wire.ToolDef {
	if r == nil {
		return nil
	}
	return append([]wire.ToolDef(nil), r.definitions...)
}

// DefinitionsFiltered returns the advertised definitions whose names are not in
// exclude. A nil/empty exclude is equivalent to Definitions. The returned slice
// is a fresh copy, so a caller may inject a request-scoped subset without
// mutating the process registry.
func (r *Registry) DefinitionsFiltered(exclude map[string]bool) []wire.ToolDef {
	if r == nil {
		return nil
	}
	if len(exclude) == 0 {
		return r.Definitions()
	}
	out := make([]wire.ToolDef, 0, len(r.definitions))
	for _, def := range r.definitions {
		if exclude[def.Name] {
			continue
		}
		out = append(out, def)
	}
	return out
}

// Without returns a request-scoped shallow view of the registry with the named
// tools removed. Providers, limits, model filters, prices and free markers are
// shared read-only; only the advertised definition/owner sets differ. A view
// with no remaining tool is disabled, so the gateway injects nothing and a
// hallucinated call is rejected as an unknown tool.
func (r *Registry) Without(names ...string) *Registry {
	if r == nil {
		return nil
	}
	if len(names) == 0 {
		return r
	}
	exclude := make(map[string]bool, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name != "" {
			exclude[name] = true
		}
	}
	if len(exclude) == 0 {
		return r
	}
	filtered := *r
	filtered.definitions = r.DefinitionsFiltered(exclude)
	filtered.byTool = make(map[string]Provider, len(r.byTool))
	for name, provider := range r.byTool {
		if exclude[name] {
			continue
		}
		filtered.byTool[name] = provider
	}
	filtered.enabled = len(filtered.definitions) > 0
	filtered.warnings = append([]string(nil), r.warnings...)
	return &filtered
}

// ToolNames returns the advertised tool names in stable order.
func (r *Registry) ToolNames() []string {
	if r == nil {
		return nil
	}
	names := make([]string, 0, len(r.definitions))
	for _, def := range r.definitions {
		names = append(names, def.Name)
	}
	return names
}

// ProviderFor reports the provider that owns tool.
func (r *Registry) ProviderFor(tool string) (Provider, bool) {
	if r == nil {
		return nil, false
	}
	provider, ok := r.byTool[tool]
	return provider, ok
}

// Execute runs one tool call. A tool-level failure is returned as a Result
// carrying a compact error object; the gateway forwards it to the model and the
// user request stays successful. The error return is reserved for a malformed
// internal state and is also converted by the gateway.
func (r *Registry) Execute(ctx context.Context, call Call) (Result, error) {
	provider, ok := r.ProviderFor(call.Name)
	if !ok {
		return Result{
			Content:   ErrorContent(call.Name, ErrorCodeUnknownTool, "unknown tool"),
			ErrorCode: ErrorCodeUnknownTool,
		}, nil
	}
	result, err := provider.Execute(ctx, call)
	if err != nil {
		return Result{
			Content:   ErrorContent(call.Name, ErrorCodeProviderError, "tool execution failed"),
			ErrorCode: ErrorCodeProviderError,
		}, err
	}
	if len(result.Content) == 0 {
		result.Content = ErrorContent(call.Name, ErrorCodeProviderError, "tool produced no result")
		result.Billable = false
		if result.ErrorCode == "" {
			result.ErrorCode = ErrorCodeProviderError
		}
	}
	return result, nil
}
