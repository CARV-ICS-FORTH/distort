#!/usr/bin/env bash
# Run the read-only F42 probe inside the isolated worker's agent.
set -euo pipefail
cd "$(dirname "$0")/.."
case "${1:-}" in
  unused|host|partition|secondary|swap|holder|inspection) ;;
  *) echo "Choose unused, host, partition, secondary, swap, holder or inspection" >&2; exit 2 ;;
esac
export KUBECONFIG="$PWD/kubeconfig.yaml"
export KUBECTL="${KUBECTL:-kubectl}"
bash vagrant/verify-local-kubeconfig.sh "$KUBECONFIG"
for node in distort-master distort-worker-1 distort-worker-2; do
  "$KUBECTL" wait --for=condition=Ready "node/$node" --timeout=10s
done
pod=$("$KUBECTL" -n distort-system get pods -l app.kubernetes.io/component=agent \
  --field-selector spec.nodeName=distort-worker-2,status.phase=Running -o jsonpath='{.items[*].metadata.name}')
[[ -n "$pod" && "$pod" != *" "* ]] || { echo "Expected exactly one running agent" >&2; exit 1; }
arch=$("$KUBECTL" get node distort-worker-2 -o jsonpath='{.status.nodeInfo.architecture}')
binary=$(mktemp)
trap 'rm -f "$binary"' EXIT
GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go test -c -tags=p001lab -o "$binary" ./internal/agent
"$KUBECTL" -n distort-system exec -i "$pod" -c agent -- sh -ec '
  probe=$(mktemp)
  trap '\''rm -f "$probe"'\'' EXIT
  cat > "$probe"
  chmod 700 "$probe"
  DISTORT_GUARD_CASE="$1" "$probe" -test.run="^TestF42Lab$" -test.v
' sh "$1" < "$binary"
