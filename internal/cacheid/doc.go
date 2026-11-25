// Package cacheid implements the relay's cache-facing identity primitives:
//
//   - an anonymous content-prefix session resolver (used only as an analytics
//     fallback when the request carries no explicit/standard session id),
//   - a cache_prefix_key that identifies the exact forwarded prompt prefix
//     (model + system + tools + the first N messages) for upstream affinity,
//   - the opt-in Anthropic cache_control breakpoint injector.
//
// Everything here is content-free at the boundary: the package returns opaque
// hashes and rewrites request bodies; it never logs prompt text.
package cacheid
