#!/usr/bin/env bash
# Loopback smoke for the ACP fixes. Does not call a paid API and does not print DSNs.
set -euo pipefail
cd "$(dirname "$0")/.."
echo "go test gateway ACP smoke"
go test ./internal/gateway -count=1 -timeout 180s \
  -run 'TestACPModelCompressRebuildsNextTurnWithoutRawSentinel|TestACPPartialStreamDoesNotCommitState|TestACPPersistRequiresCompletedAttempt'
echo "go test acp wire + compress"
go test ./internal/acp -count=1 -timeout 180s \
  -run 'TestActiveTransformPreservesToolPayloadsAndSignatures|TestExecuteRelayCompressDropsCoveredText'
echo "go test memory scope"
go test ./internal/memory -count=1 -timeout 120s \
  -run 'TestUserScopeHidesOtherUsersAndUnmarkedMemory|TestScopeMarkerCannotBeForgedFromBody|TestPrincipalCloserCannotBreakScope|TestUnknownBrokenAndNestedMarkersFailClosed'
configured() {
  if [[ -n "${1:-}" ]]; then
    echo "configured"
  else
    echo "unset"
  fi
}
echo "ROOST_TEST_DATABASE_URL=$(configured "${ROOST_TEST_DATABASE_URL:-}")"
echo "TEST_POSTGRES_DSN=$(configured "${TEST_POSTGRES_DSN:-}")"
echo "CONTEXT_TEST_DATABASE_URL=$(configured "${CONTEXT_TEST_DATABASE_URL:-}")"
if [[ -n "${ROOST_TEST_DATABASE_URL:-}" ]]; then
  go test ./internal/acpstore -count=1 -timeout 180s -run TestPostgresStoreIntegration
fi
if [[ -n "${TEST_POSTGRES_DSN:-}" ]]; then
  go test ./internal/storage/postgres -count=1 -timeout 300s
fi
if [[ -n "${CONTEXT_TEST_DATABASE_URL:-}" ]]; then
  go test ./internal/context/store ./internal/context/tokenize/registry -count=1 -timeout 300s
fi
echo "smoke finished"
