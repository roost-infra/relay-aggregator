#!/usr/bin/env bash
# Loopback smoke for the ACP fixes. Does not call a paid API.
set -euo pipefail
cd "$(dirname "$0")/.."
echo "go test gateway ACP smoke"
go test ./internal/gateway -count=1 -timeout 180s \
  -run 'TestACPModelCompressRebuildsNextTurnWithoutRawSentinel|TestACPPartialStreamDoesNotCommitState|TestActiveTransformPreservesToolPayloadsAndSignatures|TestACPPersistRequiresCompletedAttempt'
echo "go test acp wire + compress"
go test ./internal/acp -count=1 -timeout 180s \
  -run 'TestActiveTransformPreservesToolPayloadsAndSignatures|TestExecuteRelayCompressDropsCoveredText'
echo "go test memory scope"
go test ./internal/memory -count=1 -timeout 120s -run 'TestUserScopeHidesOtherUsersAndUnmarkedMemory'
if [[ -n "${ROOST_TEST_DATABASE_URL:-}" ]]; then
  echo "postgres integration against ${ROOST_TEST_DATABASE_URL%%\?*}"
  go test ./internal/acpstore -count=1 -timeout 180s -run TestPostgresStoreIntegration -v
else
  echo "ROOST_TEST_DATABASE_URL unset; skipping postgres integration"
fi
echo "smoke finished"
