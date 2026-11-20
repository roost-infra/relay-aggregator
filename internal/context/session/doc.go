// Package session defines the conversation-session contract shared by the
// context-compression engine and its storage backends.
//
// The package is deliberately IO-free: it describes stable session keys, the
// JSON envelope used to persist core.State (with an explicit schema version),
// the Store interface every backend implements, and a thread-safe in-memory
// implementation used by tests and by single-process deployments.
//
// Storage backends live in internal/context/store and import this package; this
// package never imports a backend, a gateway or a billing package.
package session
