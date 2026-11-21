package acp

import "strings"

// This file ports kernel/src/prompts.ts.

// Prompts mirrors the Prompts interface: the four load-bearing prompt texts
// consumed by the nudge renderer and the adapter's system prompt.
type Prompts struct {
	CompressPhilosophy string
	HowToCompressRules string
	Tier2DistillRules  string
	Tier3CondenseRules string
}

// DefaultPrompts mirrors defaultPrompts (frozen upstream).
var DefaultPrompts = Prompts{
	CompressPhilosophy: CompressPhilosophy,
	HowToCompressRules: HowToCompressRules,
	Tier2DistillRules:  Tier2DistillRules,
	Tier3CondenseRules: Tier3CondenseRules,
}

// ResolvePromptsOptions mirrors ResolvePromptsOptions.
type ResolvePromptsOptions struct {
	AcknowledgeRisk      bool
	LanguagePreservation bool
}

// ResolvePromptsOpts mirrors resolvePrompts(overrides, options). Only non-nil
// string fields override; any override requires AcknowledgeRisk (upstream
// throws), reported as an error.
func ResolvePrompts(overrides *Prompts, options ResolvePromptsOptions) (Prompts, error) {
	clean := Prompts{}
	overridden := make([]string, 0)
	if overrides != nil {
		if overrides.CompressPhilosophy != "" {
			clean.CompressPhilosophy = overrides.CompressPhilosophy
			overridden = append(overridden, "compressPhilosophy")
		}
		if overrides.HowToCompressRules != "" {
			clean.HowToCompressRules = overrides.HowToCompressRules
			overridden = append(overridden, "howToCompressRules")
		}
		if overrides.Tier2DistillRules != "" {
			clean.Tier2DistillRules = overrides.Tier2DistillRules
			overridden = append(overridden, "tier2DistillRules")
		}
		if overrides.Tier3CondenseRules != "" {
			clean.Tier3CondenseRules = overrides.Tier3CondenseRules
			overridden = append(overridden, "tier3CondenseRules")
		}
	}
	if len(overridden) > 0 && !options.AcknowledgeRisk {
		return Prompts{}, &ProjectionError{
			"resolvePrompts: overriding compression rules requires { acknowledgeRisk: true }. " +
				"Overridden keys: " + strings.Join(overridden, ", ") +
				". These rules are quality-critical (tuned over months of production use); " +
				"changing them can degrade summary quality and break retrieval (summaries may lose paths, signatures, decisions).",
		}
	}
	merged := DefaultPrompts
	if clean.CompressPhilosophy != "" {
		merged.CompressPhilosophy = clean.CompressPhilosophy
	}
	if clean.HowToCompressRules != "" {
		merged.HowToCompressRules = clean.HowToCompressRules
	}
	if clean.Tier2DistillRules != "" {
		merged.Tier2DistillRules = clean.Tier2DistillRules
	}
	if clean.Tier3CondenseRules != "" {
		merged.Tier3CondenseRules = clean.Tier3CondenseRules
	}
	if options.LanguagePreservation {
		return Prompts{
			CompressPhilosophy: merged.CompressPhilosophy + "\n- " + LanguagePreservationRule,
			HowToCompressRules: merged.HowToCompressRules + "\n\n" + LanguagePreservationRule,
			Tier2DistillRules:  merged.Tier2DistillRules + "\n\n" + LanguagePreservationRule,
			Tier3CondenseRules: merged.Tier3CondenseRules + "\n\n" + LanguagePreservationRule,
		}, nil
	}
	return merged, nil
}
