#!/usr/bin/env bash
# Compare direct Service access with three AIBrix gateway routing strategies.
#
# Usage:
#   ./run-compare.sh check                 switch to each strategy and verify it took effect
#   [REPEATS=n] ./run-compare.sh "<rates>" run the comparison, for example: REPEATS=1 ./run-compare.sh 2
#
# For every request rate, the script runs `direct` and then, through the
# gateway, `random`, `least-request`, and `prefix-cache`. Before the gateway
# rounds of a strategy, it sets ROUTING_ALGORITHM on the gateway plugin,
# restarts the plugin (which also clears its prefix index), sends a probe
# request without a `routing-strategy` header, and aborts unless the
# `routing-strategy` response header matches.
#
# Rounds that already have results are skipped, so an interrupted run can be
# resumed by running the same command again.
set -euo pipefail
cd "$(dirname "$0")"

NS=${NS:-aibrix-bench}
MODEL=${MODEL:-qwen3-8b}
CLIENT=${CLIENT:-bench-client}
OUT=${OUT:-$PWD/results}
export NS MODEL CLIENT OUT
GW_NS=aibrix-system
GW=deploy/aibrix-gateway-plugins

die() { echo "ABORT: $*"; exit 1; }

SVC=$(kubectl get svc -n envoy-gateway-system \
  -l gateway.envoyproxy.io/owning-gateway-name=aibrix-eg \
  -o jsonpath='{.items[0].metadata.name}') || die "get the envoy gateway service"
[ -n "$SVC" ] || die "envoy gateway service not found in envoy-gateway-system"

# Print "<routing-strategy header> <target-pod header>" of one gateway response.
probe() {
  kubectl exec "$CLIENT" -n "$NS" -- python3 -c "
import urllib.request, json
r = urllib.request.Request('http://$SVC.envoy-gateway-system.svc.cluster.local:80/v1/chat/completions',
    data=json.dumps({'model': '$MODEL', 'messages': [{'role': 'user', 'content': 'hi /no_think'}], 'max_tokens': 4}).encode(),
    headers={'Content-Type': 'application/json'})
x = urllib.request.urlopen(r, timeout=60)
print(x.headers.get('routing-strategy'), x.headers.get('target-pod'))"
}

set_strategy() {
  kubectl -n $GW_NS set env $GW ROUTING_ALGORITHM="$1" >/dev/null || die "set env"
  kubectl -n $GW_NS rollout restart $GW >/dev/null
  kubectl -n $GW_NS rollout status $GW --timeout=5m >/dev/null || die "gateway rollout"
  # A restarted plugin can take a moment to accept requests, so retry a probe
  # that fails. A probe that answers with another strategy is a real
  # configuration problem and aborts immediately.
  local got=""
  for _ in 1 2 3 4 5 6; do
    if got=$(probe 2>/dev/null) && [ -n "$got" ]; then
      break
    fi
    echo "probe failed, retrying in 10 s"
    sleep 10
  done
  [ -n "$got" ] || die "probe $1 failed after 6 attempts"
  echo "strategy=$1 probe=[$got]"
  [ "${got%% *}" = "$1" ] || die "strategy $1 not effective, got [$got]"
}

run() {
  [ -s "$OUT/$1.cache.txt" ] && { echo "skip $1"; return; }
  mkdir -p "$OUT"
  ./bench.sh "$@" > "$OUT/run-$1.log" 2>&1 || die "bench $1, see $OUT/run-$1.log"
  echo "$(date +%T) done $1"
}

if [ "${1:-}" = check ]; then
  for s in random least-request prefix-cache; do set_strategy $s; done
  echo CHECK_OK
  exit 0
fi

for R in ${1:?request rates}; do
  for i in $(seq 1 "${REPEATS:-3}"); do run "sp-direct-r$R-$i" direct "$R"; done
  for s in random least-request prefix-cache; do
    set_strategy $s
    for i in $(seq 1 "${REPEATS:-3}"); do run "sp-gw-$s-r$R-$i" gateway "$R"; done
  done
done
echo RUN_COMPARE_DONE
