#!/usr/bin/env bash
# Verify custom ancestry and behavioral contracts before accepting upstream updates.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
baseline='e1c2513aa9e8b44286656c91d4fe63916f333d39'
if ! git merge-base --is-ancestor "$baseline" HEAD; then
  echo "BLOCKED: current branch does not contain deployed custom baseline $baseline" >&2
  echo 'Integrate the custom branch explicitly before accepting this update.' >&2
  exit 1
fi
if [[ -n "$(git ls-files -u)" ]]; then
  echo 'BLOCKED: unresolved merge conflicts remain.' >&2
  exit 1
fi
for path in \
  internal/handlers/chat/tier_auto.go \
  internal/handlers/chat/tier_auto_adaptive_compat.go \
  internal/handlers/chat/tier_auto_source_proof_test.go \
  internal/promptcache/cache.go \
  docs/tier-auto-routing.md; do
  [[ -f "$path" ]] || { echo "BLOCKED: missing custom file $path" >&2; exit 1; }
done
if [[ "${1:-}" == '--ancestry-only' ]]; then
  echo 'Custom baseline ancestry and required files verified. Behavioral tests were not run.'
  exit 0
fi
[[ -f web/dist/index.html ]] || {
  echo 'BLOCKED: build the real frontend bundle with make web-build first.' >&2
  exit 1
}
go test -race -count=1 ./internal/promptcache ./internal/guardrails
go test -race -count=1 ./internal/handlers/chat \
  -run 'TestTier|TestDetectRequiredCapabilities|TestValidateCapabilityScan|TestAdmitComboBudget'
go test -race -tags=integration -count=1 -timeout=10m ./internal/integration/...
go vet ./...
echo 'Custom preservation checks passed; manual merge review is still required.'
