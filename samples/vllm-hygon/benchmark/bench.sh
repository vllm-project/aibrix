#!/usr/bin/env bash
# Run one shared-prefix benchmark round from the bench-client pod.
#
# Usage: ./bench.sh <label> <direct|gateway> <request-rate>
#
# Each round resets the prefix cache on every replica, records the replicas'
# prefix-cache counters, runs `vllm bench serve`, records the counters again,
# and writes the following files to $OUT:
#   <label>.log        benchmark output
#   <label>.json       benchmark result with per-request details
#   <label>.cache.txt  requests and prefix-cache token hit rate per replica
#
# Size the workload with NUM_PREFIXES, PREFIX_LEN, and PROMPTS_PER_PREFIX; see
# README.md for how to choose them.
set -euo pipefail

LABEL=$1; TARGET=$2; RATE=$3
NS=${NS:-aibrix-bench}
MODEL=${MODEL:-qwen3-8b}
CLIENT=${CLIENT:-bench-client}
TOKENIZER=${TOKENIZER:-/models/Qwen3-8B}
OUT=${OUT:-$(cd "$(dirname "$0")" && pwd)/results}
NUM_PREFIXES=${NUM_PREFIXES:-70}
PREFIX_LEN=${PREFIX_LEN:-12000}
PROMPTS_PER_PREFIX=${PROMPTS_PER_PREFIX:-10}
NUM_PROMPTS=$((NUM_PREFIXES * PROMPTS_PER_PREFIX))
mkdir -p "$OUT"

case $TARGET in
  direct)
    BASE=http://$MODEL.$NS.svc.cluster.local:8000 ;;
  gateway)
    GW_SVC=$(kubectl get svc -n envoy-gateway-system \
      -l gateway.envoyproxy.io/owning-gateway-name=aibrix-eg \
      -o jsonpath='{.items[0].metadata.name}') || true
    [ -n "$GW_SVC" ] || { echo "envoy gateway service not found in envoy-gateway-system" >&2; exit 1; }
    BASE=http://$GW_SVC.envoy-gateway-system.svc.cluster.local:80 ;;
  *) echo "unknown target $TARGET" >&2; exit 1 ;;
esac

PODS=$(kubectl -n "$NS" get pod -l model.aibrix.ai/name="$MODEL" \
  -o jsonpath='{range .items[*]}{.status.podIP}{" "}{end}')

# Print "<pod IP> <prefix-cache queries> <prefix-cache hits> <successful requests>"
# for every replica.
snapshot() {
  # shellcheck disable=SC2086
  kubectl exec -i "$CLIENT" -n "$NS" -- python3 - $PODS <<'EOF'
import sys, urllib.request
names = ["vllm:prefix_cache_queries_total", "vllm:prefix_cache_hits_total", "vllm:request_success_total"]
for ip in sys.argv[1:]:
    text = urllib.request.urlopen(f"http://{ip}:8000/metrics", timeout=5).read().decode()
    vals = []
    for n in names:
        vals.append(sum(float(l.rsplit(" ", 1)[1]) for l in text.splitlines()
                        if l.startswith(n + "{") or l.startswith(n + " ")))
    print(ip, *vals)
EOF
}

for ip in $PODS; do
  kubectl exec "$CLIENT" -n "$NS" -- python3 -c \
    "import urllib.request as u; u.urlopen(u.Request('http://$ip:8000/reset_prefix_cache', method='POST'), timeout=30)"
done

snapshot > "$OUT/$LABEL.before"

kubectl exec "$CLIENT" -n "$NS" -- vllm bench serve \
  --backend openai-chat --endpoint /v1/chat/completions \
  --base-url "$BASE" --model "$MODEL" --tokenizer "$TOKENIZER" \
  --dataset-name prefix_repetition \
  --prefix-repetition-num-prefixes "$NUM_PREFIXES" \
  --prefix-repetition-prefix-len "$PREFIX_LEN" \
  --prefix-repetition-suffix-len 200 \
  --prefix-repetition-output-len 128 \
  --num-prompts "$NUM_PROMPTS" --request-rate "$RATE" --max-concurrency 128 \
  --seed 42 --ignore-eos \
  --percentile-metrics ttft,tpot,itl,e2el --metric-percentiles 50,90,99 \
  --goodput ttft:1000 tpot:100 \
  --save-result --save-detailed --result-dir /tmp/results --result-filename "$LABEL.json" \
  | tee "$OUT/$LABEL.log"

snapshot > "$OUT/$LABEL.after"

kubectl cp "$NS/$CLIENT:/tmp/results/$LABEL.json" "$OUT/$LABEL.json"
paste "$OUT/$LABEL.before" "$OUT/$LABEL.after" | awk '
  { q=$6-$2; h=$7-$3; r=$8-$4; Q+=q; H+=h;
    printf "pod %-15s requests=%-6d hit_rate=%.1f%%\n", $1, r, (q>0?100*h/q:0) }
  END { printf "TOTAL prefix cache hit rate = %.1f%%\n", (Q>0?100*H/Q:0) }' \
  | tee "$OUT/$LABEL.cache.txt"
rm -f "$OUT/$LABEL.before" "$OUT/$LABEL.after"
