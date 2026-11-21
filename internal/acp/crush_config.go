package acp

import "sort"

// This file keeps the config-resolution face of kernel/src/crush.ts; the
// deterministic crushers, plugin registry and applyCrushToMessages live in
// crush.go.

// DefaultCrushConfig mirrors DEFAULT_CRUSH_CONFIG.
var DefaultCrushConfig = CrushConfig{Enabled: false, MinReduction: 0.1}

// ResolveCrushConfig mirrors resolveCrushConfig.
func ResolveCrushConfig(config Config) CrushConfig {
	resolved := DefaultCrushConfig
	if config.Crush != nil {
		resolved.Enabled = config.Crush.Enabled
		resolved.MinReduction = config.Crush.MinReduction
		if config.Crush.Strategies != nil {
			resolved.Strategies = make(map[string]CrushStrategyOverride, len(config.Crush.Strategies))
			for id, override := range config.Crush.Strategies {
				copied := override
				if override.ExcludeTools != nil {
					copied.ExcludeTools = append([]string(nil), override.ExcludeTools...)
				}
				resolved.Strategies[id] = copied
			}
		}
	}
	return resolved
}

// sortedCrushStrategyIDs returns strategy ids in a deterministic order for the
// view-latch config digest.
func sortedCrushStrategyIDs(strategies map[string]CrushStrategyOverride) []string {
	ids := make([]string, 0, len(strategies))
	for id := range strategies {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
