#!/usr/bin/env bash

# Copyright 2024 The Aibrix Team.

# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at

#     http://www.apache.org/licenses/LICENSE-2.0

# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# This script runs end-to-end tests for the Aibrix project.
# It sets up the environment, manages port-forwards, and ensures cleanup.

set -x
set -o errexit
set -o nounset

# Set to empty if unbound/empty
KIND_E2E=${KIND_E2E:-}
SKIP_KUBECTL_INSTALL=${SKIP_KUBECTL_INSTALL:-true}
SKIP_KIND_INSTALL=${SKIP_KIND_INSTALL:-true}
SKIP_INSTALL=${SKIP_INSTALL:-}
SET_KUBECONFIG=${SET_KUBECONFIG:-}
INSTALL_AIBRIX=${INSTALL_AIBRIX:-}
AIBRIX_ROLESET_INPLACE_E2E=${AIBRIX_ROLESET_INPLACE_E2E:-}
AIBRIX_E2E_SUITE=${AIBRIX_E2E_SUITE:-all}
AIBRIX_E2E_KEEP_RESOURCES_ON_FAILURE=${AIBRIX_E2E_KEEP_RESOURCES_ON_FAILURE:-false}
# The go test output of the e2e suite, set once the suite runs, so a failed test can be named again at
# the end of the log (see report_failed_tests).
E2E_TEST_LOG=
# Bash's SECONDS when the e2e test binaries started building, and how long that build took.
E2E_START_SECONDS=0
E2E_BUILD_SECONDS=0

# setup kind cluster
if [ -n "$KIND_E2E" ]; then
  K8S_VERSION=${KUBERNETES_VERSION:-v1.32.0}
  if [ -z "${SKIP_KUBECTL_INSTALL}" ]; then
    curl -Lo kubectl https://dl.k8s.io/release/${K8S_VERSION}/bin/linux/amd64/kubectl && chmod +x kubectl && mv kubectl /usr/local/bin/
  fi
  if [ -z "${SKIP_KIND_INSTALL}" ]; then
    wget https://github.com/kubernetes-sigs/kind/releases/download/v0.26.0/kind-linux-amd64
    chmod +x kind-linux-amd64
    mv kind-linux-amd64 kind
    export PATH=$PATH:$PWD
  fi

  # If we did not set SKIP_INSTALL
  if [ -z "$SKIP_INSTALL" ]; then
    kind create cluster --image kindest/node:${K8S_VERSION} --config=./hack/ci/kind-config.yaml
  fi
fi

if [ -n "$SET_KUBECONFIG" ]; then
  kind get kubeconfig > /tmp/admin.conf
  export KUBECONFIG=/tmp/admin.conf
fi

# build images
if [ -n "$INSTALL_AIBRIX" ]; then
  make docker-build-all
  kind load docker-image aibrix/controller-manager:nightly aibrix/gateway-plugins:nightly aibrix/metadata-service:nightly aibrix/runtime:nightly

  if [ "$AIBRIX_E2E_SUITE" = "all" ] || [ "$AIBRIX_E2E_SUITE" = "controller" ]; then
    # StormService lifecycle tests are part of the controller suite and always
    # require these two small local images. RoleSet in-place tests reuse them.
    docker build \
      --build-arg INPLACE_E2E_VERSION=v1 \
      -t aibrix/inplace-e2e:v1 \
      -f test/e2e/controller/roleset/inplace-image/Dockerfile \
      test/e2e/controller/roleset/inplace-image
    docker build \
      --build-arg INPLACE_E2E_VERSION=v2 \
      -t aibrix/inplace-e2e:v2 \
      -f test/e2e/controller/roleset/inplace-image/Dockerfile \
      test/e2e/controller/roleset/inplace-image
    kind load docker-image aibrix/inplace-e2e:v1 aibrix/inplace-e2e:v2
  fi

  # config/test always installs this fixture, so every install path must make
  # its image available even when the selected suite does not run its tests.
  docker build -t aibrix/external-router-e2e:nightly \
    -f test/e2e/gateway/routing/testdata/external-router/Dockerfile \
    test/e2e/gateway/routing/testdata/external-router
  kind load docker-image aibrix/external-router-e2e:nightly

  kubectl apply -k config/dependency --server-side
  kubectl apply -k config/test

  cd development/app
  docker build -t aibrix/vllm-mock:nightly -f Dockerfile .
  kind load docker-image aibrix/vllm-mock:nightly
  kubectl apply -k config/mock
  cd ../..

  trap cleanup EXIT
fi

# Function to kill existing port-forward processes
kill_existing_port_forwards() {
  # If a PID file exists, kill all processes listed in it
  if [ -f /tmp/aibrix-port-forwards.pid ]; then
    echo "Killing existing port-forward processes..."
    while read pid; do
      if ps -p $pid > /dev/null; then
        kill $pid 2>/dev/null || true
      fi
    done < /tmp/aibrix-port-forwards.pid
    rm -f /tmp/aibrix-port-forwards.pid
  fi
}

# Start port forwarding and store PIDs
start_port_forwards() {
  # Kill any existing port-forwards first
  kill_existing_port_forwards

  # Start new port-forwards and store PIDs
  echo "Starting port-forwarding..."
  # Each port-forward runs in the background and its PID is saved
  kubectl port-forward svc/llama2-7b 8000:8000 >/dev/null 2>&1 & echo $! >> /tmp/aibrix-port-forwards.pid
  kubectl -n envoy-gateway-system port-forward service/envoy-aibrix-system-aibrix-eg-903790dc 8888:80 >/dev/null 2>&1 & echo $! >> /tmp/aibrix-port-forwards.pid
  kubectl -n aibrix-system port-forward service/aibrix-redis-master 6379:6379 >/dev/null 2>&1 & echo $! >> /tmp/aibrix-port-forwards.pid
  if [ "$AIBRIX_E2E_SUITE" = "all" ] || [ "$AIBRIX_E2E_SUITE" = "gateway" ]; then
    kubectl -n aibrix-system port-forward service/external-router-e2e 18080:8080 >/dev/null 2>&1 & echo $! >> /tmp/aibrix-port-forwards.pid
    export AIBRIX_E2E_EXTERNAL_ROUTER_ADMIN_URL=http://127.0.0.1:18080
  fi
}

# Name the failed e2e tests. The suite prints every test with -v, and collect_logs then dumps the log of
# every aibrix-system pod after it, so a failed test ends up thousands of lines from the end of the log
# and out of reach of anyone reading only its tail.
report_failed_tests() {
  if [ -n "$E2E_TEST_LOG" ] && [ -s "$E2E_TEST_LOG" ]; then
    echo "Failed e2e tests:"
    grep -E '^[[:space:]]*(--- FAIL:|FAIL([[:space:]]|$)|panic:)' "$E2E_TEST_LOG" || true
  fi
}

format_duration() {
  printf '%dm%02ds' $(($1 / 60)) $(($1 % 60))
}

# Summarize where the time went, since go test prints each duration next to its test, spread over
# thousands of lines. The body is a subshell so that turning off tracing does not leak to the caller.
report_test_timings() (
  set +x
  export LC_ALL=C
  if [ -z "$E2E_TEST_LOG" ] || [ ! -s "$E2E_TEST_LOG" ]; then
    return 0
  fi
  echo "E2E timing: $(format_duration $((SECONDS - E2E_START_SECONDS))) total," \
    "including $(format_duration "$E2E_BUILD_SECONDS") to build the test binaries"
  echo "Time per package:"
  awk '($1 == "ok" || $1 == "FAIL") && $3 ~ /^[0-9.]+s$/ { print "  " $3 "\t" $2 }' "$E2E_TEST_LOG" | sort -rn
  echo "Slowest 20 tests:"
  awk '/^--- (PASS|FAIL):/ { gsub(/[()]/, "", $4); print "  " $4 "\t" $3 }' "$E2E_TEST_LOG" | sort -rn | awk 'NR <= 20'
)

# Comprehensive cleanup function that handles both k8s resources and port forwards
function cleanup {
  exit_code=$?
  report_test_timings || true
  if [ "$exit_code" -ne 0 ]; then
    report_failed_tests
  fi
  if [ -n "$E2E_TEST_LOG" ]; then
    rm -f "$E2E_TEST_LOG"
  fi
  echo "Running cleanup..."
  # Always kill port forwards when exiting
  kill_existing_port_forwards

  if [ -n "$INSTALL_AIBRIX" ]; then
    if [ "$exit_code" -ne 0 ] && [ "$AIBRIX_E2E_KEEP_RESOURCES_ON_FAILURE" = "true" ]; then
      echo "Preserving e2e resources after failure"
      return
    fi
    echo "Cleaning up k8s resources..."
    # Clean up k8s resources if INSTALL_AIBRIX is set
    kubectl delete --ignore-not-found=true -k config/test
    kubectl delete --ignore-not-found=true -k config/dependency
    cd development/app
    kubectl delete -k config/mock
    cd ../..
  else
    echo "Skipping k8s cleanup as INSTALL_AIBRIX is not set"
  fi
}

# Set up single trap for cleanup
trap cleanup EXIT

# Function to collect logs on error
collect_logs() {
  echo "Collecting pods and logs"
  kubectl get pods -n aibrix-system

  for pod in $(kubectl get pods -n aibrix-system -o name); do
    echo "Logs for ${pod}"
    kubectl logs -n aibrix-system ${pod}
  done
}

trap 'collect_logs' ERR

# Start port forwarding before running tests
start_port_forwards

# Run tests using gotestsum
# The test exit code is captured and used as the script's exit code
# so CI can detect failures

case "$AIBRIX_E2E_SUITE" in
  all)
    E2E_PACKAGES=(./test/e2e/gateway/... ./test/e2e/controller/...)
    ;;
  gateway)
    E2E_PACKAGES=(./test/e2e/gateway/...)
    ;;
  controller)
    E2E_PACKAGES=(./test/e2e/controller/...)
    ;;
  gateway-pd)
    E2E_PACKAGES=(./test/e2e/gateway/pd)
    ;;
  *)
    echo "invalid AIBRIX_E2E_SUITE: $AIBRIX_E2E_SUITE (expected all, gateway, controller, or gateway-pd)" >&2
    exit 2
    ;;
esac

# -p also limits concurrent compile actions, so building under -p 1 is serial. Build every
# test binary in parallel first; -run='^$' matches no tests.
echo "Building $AIBRIX_E2E_SUITE e2e test binaries..."
E2E_START_SECONDS=$SECONDS
go test -count=1 -run='^$' "${E2E_PACKAGES[@]}"
E2E_BUILD_SECONDS=$((SECONDS - E2E_START_SECONDS))

echo "Running $AIBRIX_E2E_SUITE e2e suite..."
E2E_TEST_LOG=$(mktemp "${TMPDIR:-/tmp}/aibrix-e2e-go-test.XXXXXX")
# pipefail keeps go test's exit status through tee, so a failed suite still runs collect_logs.
set -o pipefail
# E2E packages share one cluster, fixed mock resources, and Redis state. Keep package
# execution serial even when a suite grows new subdirectories.
go test -p 1 "${E2E_PACKAGES[@]}" -v -timeout 0 2>&1 | tee "$E2E_TEST_LOG"
TEST_EXIT_CODE=$?

# Exit with the test's exit code
exit $TEST_EXIT_CODE
