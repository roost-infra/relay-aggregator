package acp

// Shared proxy-layer helpers live here so the session, compress-settings,
// session-id, session-resolve and persistence ports compile against one
// definition.

// LogFunc is the logging seam the proxy modules call. Upstream writes through
// src/logger.ts (a module-level tee); this package performs no IO, so every
// ported function that logs takes the callback explicitly (nil is a no-op).
type LogFunc func(level string, message string)

func logf(log LogFunc, level, message string) {
	if log != nil {
		log(level, message)
	}
}
