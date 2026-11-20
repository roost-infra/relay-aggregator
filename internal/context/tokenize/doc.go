// Package tokenize estimates and (optionally) measures token counts for relay
// requests.
//
// The package is the stable foundation of the tokenizer unification plan
// (tokenizer-unification-plan.md). It deliberately has no tokenizer dependency
// and does not import the registry, tiktoken, hf or provider subpackages, so
// those can depend on this package without an import cycle.
//
// Layers:
//
//   - FallbackCounter: a deterministic heuristic (CJK 0.7/rune, UTF-8 bytes/4
//     for everything else, per-message and per-request structural overhead).
//     Safe, allocation-light and always available, used for gating,
//     reservations and as the error path.
//   - ProviderCounter: wraps an injected count function (the engine supplies the
//     upstream /v1/messages/count_tokens HTTP call). Successful counts are cached
//     by (model, sha256(text)) in a bounded LRU; provider errors, non-positive
//     counts and timeouts fall back to the heuristic instead of failing a
//     request.
//   - CountResult/Confidence/Source: the result shape shared with the registry
//     and billing. Confidence below ConfidenceMedium lets billing degrade to the
//     compressed meter so an over-estimate is never charged as "original".
//   - Singleflight and SingleflightCounter: collapse concurrent identical counts
//     so an expensive family counter (HF BPE or a provider API) runs once.
//
// The Counter interface is retained for backward compatibility with the engine;
// ModelCounter is the context-aware text-only interface consumed by the
// tokenize/registry family counters.
package tokenize
