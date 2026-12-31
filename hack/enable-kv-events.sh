#!/bin/bash
# migration/enable-kv-events.sh

# Script to enable KV events for existing deployments. Running it again changes nothing.

set -euo pipefail

NAMESPACE=${1:-default}
DEPLOYMENT=${2:-}
ENGINE=${3:-vllm}
DP_SIZE=${4:-1}

if [ -z "$DEPLOYMENT" ] || [[ ! "$ENGINE" =~ ^(vllm|sglang)$ ]] || [[ ! "$DP_SIZE" =~ ^[1-9][0-9]*$ ]]; then
    echo "Usage: $0 [namespace] <deployment-name> [vllm | sglang [dp-size]]"
    exit 1
fi

echo "Enabling KV events for deployment $DEPLOYMENT in namespace $NAMESPACE"

# Add label to deployment
kubectl label deployment -n "$NAMESPACE" "$DEPLOYMENT" \
    model.aibrix.ai/kv-events-enabled=true --overwrite

# Each SGLang DP rank binds the event and replay ports plus its rank, so the
# replay range starts after the DP_SIZE event ports. vLLM uses 5558.
REPLAY_PORT=5558
if [ "$ENGINE" = "sglang" ]; then
    REPLAY_PORT=$((5557 + DP_SIZE))
fi

# Patch deployment to add the KV event label and ports. A strategic merge patch
# finds the container by name and its ports by containerPort, so it also works
# when no ports are declared, and a second run adds nothing.
CONTAINER=$(kubectl get deployment -n "$NAMESPACE" "$DEPLOYMENT" \
    -o jsonpath='{.spec.template.spec.containers[0].name}')
kubectl patch deployment -n "$NAMESPACE" "$DEPLOYMENT" --type=strategic -p='{
  "spec": {"template": {
    "metadata": {"labels": {"model.aibrix.ai/kv-events-enabled": "true"}},
    "spec": {"containers": [{
      "name": "'"$CONTAINER"'",
      "ports": [
        {"containerPort": 5557, "protocol": "TCP", "name": "kv-events"},
        {"containerPort": '"$REPLAY_PORT"', "protocol": "TCP", "name": "kv-replay"}
      ]
    }]}
  }}
}'

if [ "$ENGINE" = "sglang" ]; then
    echo "SGLang reads these settings from its command line. Add these flags to the launch command:"
    echo "  --kv-events-config '{\"publisher\":\"zmq\",\"endpoint\":\"tcp://*:5557\",\"replay_endpoint\":\"tcp://*:$REPLAY_PORT\"}' --page-size 16"
else
    echo "vLLM reads these settings from its command line. Add this flag to the launch command:"
    echo "  --kv-events-config '{\"enable_kv_cache_events\":true,\"publisher\":\"zmq\",\"endpoint\":\"tcp://*:5557\",\"replay_endpoint\":\"tcp://*:5558\"}'"
fi
