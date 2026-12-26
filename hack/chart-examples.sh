#!/usr/bin/env bash
# chart-examples.sh — render the chart with each file under examples/ as its
# only values file, the way the files tell readers to use them.
#
# Every example must be a single YAML document: Helm 3 reads only the first
# document of a values file and Helm 4 merges them all, so a multi-document
# file renders on one and not the other.
#
# Usage: chart-examples.sh [chart-dir]   (HELM selects the helm binary)

set -euo pipefail

chart="${1:-charts/cloudflare-tunnel-gateway-controller}"
helm="${HELM:-helm}"
shopt -s nullglob
examples=("${chart}"/examples/*.yaml "${chart}"/examples/*.yml)
[[ ${#examples[@]} -gt 0 ]] || { echo "no examples under ${chart}/examples" >&2; exit 1; }

failed=0
for example in "${examples[@]}"; do
  name="$(basename "${example}")"
  docs="$(yq eval-all '[.] | length' "${example}")" || { echo "FAIL ${name}: not valid YAML" >&2; failed=1; continue; }
  if [[ "${docs}" != 1 ]]; then
    echo "FAIL ${name}: ${docs} YAML documents, a values file must be one" >&2
    failed=1
  elif "${helm}" template example "${chart}" --values "${example}" >/dev/null; then
    echo "ok   ${name}"
  else
    echo "FAIL ${name}: does not render" >&2
    failed=1
  fi
done
exit "${failed}"
