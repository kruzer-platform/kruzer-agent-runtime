#!/usr/bin/env bash
# Self-test of .github/risk-tiers (ADR 0017 in kruzer-platform): fixed cases keep their
# tier, and every tracked file is covered by a rule. Run by `make risk-check` and by CI
# (job "Risk tier rules") on the pull request's own version of the rules.
set -euo pipefail
cd "$(dirname "$0")/.."
rules=.github/risk-tiers
failed=0
while read -r want path; do
  got="$(echo "$path" | scripts/risk-tier.sh "$rules" | awk 'NR == 1 {print $1}')"
  [ "$got" = "$want" ] || { echo "✘ risk tier of $path: $got (expected $want)"; failed=1; }
done <<'CASES'
low docs/index.md
low README.md
medium catalog-info.yaml
high cmd/server/main.go
high agents/noop.yaml
high internal/httpapi/httpapi.go
high deploy/overlays/local/kustomization.yaml
high deploy/overlays/staging/kustomization.yaml
high deploy/base/deployment.yaml
high .github/workflows/ci.yml
high .github/risk-tiers
high scripts/check-bump.sh
high scripts/risk-tier.sh
high AGENTS.md
high Dockerfile
high sandbox/Dockerfile
high sandbox/primer.md
high go.mod
high a-new-folder/anything.go
CASES
# -z: git would quote unusual names; the matched rule is the last field, since a path may
# contain spaces.
unlisted="$(git ls-files -z | tr '\0' '\n' | scripts/risk-tier.sh "$rules" | awk '$NF == "(unlisted)"' | sed -E 's/^high (.*) \(unlisted\)$/\1/')"
[ -z "$unlisted" ] || { echo "✘ tracked files no rule covers (they would be high): $(tr '\n' ' ' <<<"$unlisted")"; failed=1; }
if ((failed)); then echo "risk-check FAILED"; exit 1; fi
echo "risk-check OK: fixed cases hold, every tracked file is covered by a rule"
