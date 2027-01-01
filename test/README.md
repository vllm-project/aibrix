# AIBrix Testing Framework

This directory contains the comprehensive testing suite for AIBrix, including unit tests, integration tests, end-to-end tests, and performance regression testing.

## Test Structure

```
test/
├── e2e/                    # End-to-end tests against live clusters
│   ├── framework/           # Shared live-cluster test infrastructure
│   ├── gateway/             # Gateway API, routing, and PD tests
│   └── controller/          # Controller-owned lifecycle tests
├── integration/           # Integration tests using Ginkgo framework
├── regression/           # Performance regression tests for releases
├── utils/               # Shared test utilities and helpers
├── run-e2e-tests.sh    # E2E test runner script
└── README.md           # This file
```

## Verification principles

We expect every PR to be tested or otherwise validated before submission,
using checks appropriate to the change. Include evidence in the PR description:
the test or validation commands, any manual verification steps, and their results.
If relevant checks could not be completed, explain why and identify what remains
unverified. Do not describe unexecuted checks as passing.

Start with the narrowest relevant check and broaden verification for changes
that cross package or language boundaries. Run commands from the repository
root unless a guide specifies otherwise.

- Add or update tests for behavior changes, including failure and compatibility
  cases where applicable. Read nearby implementations and tests before
  introducing a new pattern.
- For cluster-level behavior, reuse the helpers and organization under `test/e2e/`;
  use polling rather than arbitrary sleeps.
- Report the commands actually executed and their results, including relevant
  checks that could not be run.

For code-generation requirements, see
[build and verification](../development/README.md#build-and-verification).
Python runtime checks use `make python-ci` (Ruff, mypy, and tests) and follow
[its local guidance](../python/aibrix/AGENTS.md).

## Development Workflow

1. **Write tests first** - Add regression coverage at the cheapest level that
   reproduces the changed behavior.
2. **Run locally** - Start with the affected package or test. Run `make test`
   for broader unit coverage and `make test-integration` for component interactions.
3. **E2E validation** - Run `make test-e2e` for changes to cluster-level behavior,
   deployment, or interactions that narrower tests cannot verify. Follow any
   additional checks required by the affected component's guide.

Documentation-only changes still need validation, such as checking links,
reviewing rendered output, or running the applicable documentation build.
Follow the [documentation guide](../docs/README.md) for required checks;
Go or cluster tests are unnecessary for these changes.

> Note: Performance regression benchmarks under `test/regression/` run as part
> of the release process, not against every commit. Behavior regression tests
> for fixes remain part of normal change verification.

## Running Tests

### Unit Tests

Unit tests are located alongside source code (`*_test.go` files), not in current test folder.

```bash
# Run all unit tests with coverage
make test

# Run unit tests with the race detector
make test-race-condition

# Run tests for specific package
go test ./pkg/controller/...
```

> The **Ginkgo v1** suites — `pkg/cache`, `pkg/cache/internal/predictor`, `pkg/types`, `pkg/utils`,
> `pkg/plugins/gateway/algorithms` and `pkg/plugins/gateway/queue` — build their
> spec tree once per process. A second in-process run rejects the first
> `BeforeEach` with `You may only call BeforeEach from within a Describe,
> Context or When`, so `go test -count=N` with `N > 1` is not supported for them.
> The Ginkgo v2 integration and e2e suites are not affected. Repeat the v1 suites
> with a fresh process per iteration instead:
>
> ```bash
> for i in 1 2 3; do
>   go test -count=1 ./pkg/plugins/gateway/algorithms ./pkg/plugins/gateway/queue || break
> done
> ```
>
> The Ginkgo CLI that `make ginkgo` installs is v2, while these packages use
> Ginkgo v1. It cannot drive them: `./bin/ginkgo --repeat=2 ./pkg/plugins/gateway/queue`
> fails with `flag provided but not defined: -ginkgo.timeout`, because the v2
> CLI passes v2 flags to the v1 test binary.

### Real Envoy contracts

The default Go test run skips real-Envoy checks. To execute them without allowing
skipped tests to count as a pass, download and independently verify the official
Linux Envoy 1.39.6 and 1.33.2 executables, then run:

```bash
AIBRIX_ENVOY_TEST_BINARY=/path/to/envoy-1.39.6 \
AIBRIX_ENVOY_BASELINE_TEST_BINARY=/path/to/envoy-1.33.2 \
  bash test/run-envoy-contract-tests.sh
```

This runs native Envoy processes with the current source's actual Gateway
`Process` handler and a local mock upstream. It does not use a Kubernetes
cluster, a released plugin image, or an Envoy Gateway-generated configuration.
The runner requires both executables and rejects failed, missing or skipped
contract tests. Each failure probe checks the actual Envoy admin version.

The direct harness records a client-visible change between the previous default
Envoy 1.33.2 and the target 1.39.6. Refused connections, pre-header resets and
route timeouts return the same HTTP status (503, 503 and 504), but their local
replies bypass response processing on 1.33.2 and reach it on 1.39.6. On 1.33.2
they remain `text/plain`; on 1.39.6 the Gateway returns an `application/json`
error envelope. The 503 envelope has type `overloaded_error` and code
`service_unavailable`; the 504 envelope has type `api_error` and a null code.
A backend HTTP 503 control becomes a JSON error on both versions. The probes
assert the body, Content-Type, callbacks and request accounting returning to its
baseline after first observing an increment. This is not a guarantee for every
Gateway-managed processing mode or a test of the separate blacklist change.

### Integration Tests

Integration tests use Ginkgo framework to test component interactions.

```bash
# Run all integration tests
make test-integration

# Run specific integration tests
make test-integration-controller
make test-integration-webhook

# Run Go tests behind the integration build tag (envtest)
make test-integration-tagged

# CI path: stage checked-in CRDs into bases/, skip fmt/vet/manifests, run
# controller alongside gateway+webhook, then the tagged Go tests
make test-integration-ci

# CI unit/race path after verify-codegen + manifests (no second regenerate)
make test-race-condition-ci

```


### End-to-End Tests

E2E tests validate complete AIBrix functionality against a running Kubernetes cluster.

#### Development Environment (Local Testing)

For local development where cluster and AIBrix are already running:

**Prerequisites for Development Mode:**
1. Kubernetes cluster is running and accessible
2. AIBrix is deployed and healthy

```bash
# Development mode - run tests against existing setup
# make sure env `KUBECONFIG` is set correctly
make test-e2e

# Or run script directly
# Note: Required port-forwards should be active in this mode
go test -p 1 ./test/e2e/gateway/... ./test/e2e/controller/... -v -timeout 0
```

#### CI Environment (Automated Testing)
For CI pipelines that need full cluster setup and teardown:

```bash
# Full CI setup - creates Kind cluster and installs AIBrix
KIND_E2E=true INSTALL_AIBRIX=true make test-e2e

or

./test/run-e2e-tests.sh
```

When the suite fails, the runner collects the logs of the `aibrix-system` pods after the `go test`
output, which puts a failed test thousands of lines from the end of the log. It therefore lists the
failed tests again under `Failed e2e tests:`, just before the cleanup output.

**Environment Variables:**
- `KIND_E2E=true` - Creates Kind cluster with proper configuration
- `INSTALL_AIBRIX=true` - Builds images, installs dependencies, and deploys AIBrix
- `AIBRIX_ROLESET_INPLACE_E2E=true` - Runs the additional RoleSet in-place update e2e tests; `INSTALL_AIBRIX=true` builds the shared v1/v2 images whenever the `all` or `controller` suite is selected
- `AIBRIX_ROLESET_INPLACE_E2E_KEEP_ON_FAILURE=true` - Preserves RoleSet in-place e2e resources for debugging failed runs
- `AIBRIX_E2E_SUITE=all|gateway|controller|gateway-pd` - Selects the e2e suite; defaults to `all`
- `AIBRIX_E2E_GATEWAY_URL`, `AIBRIX_E2E_NAMESPACE`, `AIBRIX_E2E_API_KEY`, `AIBRIX_E2E_GATEWAY_NAMESPACE` - Override live-cluster e2e endpoints and namespaces
- `AIBRIX_E2E_KEEP_RESOURCES_ON_FAILURE=true` - Preserves installed e2e resources after a failed local run
- `SKIP_KUBECTL_INSTALL=true` - Skip kubectl installation (default: true)
- `SKIP_KIND_INSTALL=true` - Skip Kind installation (default: true)

#### Prefix-cache sync recovery

With `KUBECONFIG` pointing to the E2E cluster, run the recovery tests with

```sh
go test -count=1 -v ./test/e2e/gateway/routing -run '^TestPrefixCacheSync'
```

The tests use the installed gateway Deployment's image and service account to start
two dedicated gateway Pods. Each test creates its own Redis 7.4 instance and three
worker Pods with a unique model name. The test client connects to each gateway's
`ext_proc` API through a Pod port-forward and simulates the inference response.
This exercises Kubernetes discovery, routing and Redis sync without an inference engine.

Only test-owned Pods are deleted. The five scenarios exercise three failure modes.

- **Gateway restart** — Replace one gateway or both together. The first matching
  request on each new gateway must show 100% overlap after Redis replay.
- **Worker replacement** — Replace the warm worker with a differently named Pod. The
  first request must be cold. After the writer publishes the new holder, the
  reader must match that worker.
- **Redis loss** — Verify that a failed publish is retried after Redis returns.
  Separately, start a fresh reader against empty Redis and keep a previously
  published prefix hot on the surviving writer. A one-minute eviction window
  makes the prefix eligible for refresh after 15 seconds.

#### ModelRouter and gateway namespace integration

The producer/consumer regression uses envtest to run ModelRouter and the
gateway against the same API server. It covers the default namespace, a
relocated plugin Pod with default routes, and an explicitly configured route
namespace. The request uses no routing algorithm override. Envoy status and
ready backend Pods are supplied by the test because envtest does not run Envoy
or a kubelet.

```sh
# Set KUBEBUILDER_ASSETS to the assets installed by make envtest.
go test -tags=integration ./pkg/plugins/gateway \
  -run '^TestModelRouterGatewayNamespace$' -count=1
# Requires Helm; checks the route namespace and rendered Gateway name.
go test ./test/e2e/installation \
  -run '^TestGatewayNamespaceManifests$' -count=1
```

For Kustomize namespace and name transformations, see
[Customizing the gateway manifests](../config/gateway/README.md).
Its render regression checks resource references and the resolved Envoy patches
without requiring a running cluster.

#### ModelRouter Controller E2E

The ModelRouter package runs as part of the default `controller` and `all`
suites. It creates an isolated namespace and validates Deployment and
ModelAdapter discovery, generated HTTPRoute and ReferenceGrant resources, a
request through the gateway to a mock backend, shared ReferenceGrant cleanup,
and controller restart behavior.

To run only this package against an installed test cluster:

```bash
go test -p 1 ./test/e2e/controller/modelrouter/... -v -count=1
```

The package uses the existing `AIBRIX_E2E_KEEP_RESOURCES_ON_FAILURE` setting
to retain its namespace and routing resources for diagnostics after a failure.

#### RayClusterFleet Controller E2E

The RayCluster package runs as part of the default `controller` and `all`
suites. It validates the Fleet to ReplicaSet to RayCluster ownership chain,
KubeRay head readiness and status aggregation, scaling and scale-down ordering,
controller restart convergence, pause/resume behavior, and foreground cleanup.
The tests use the lightweight `aibrix/inplace-e2e:v1` head image with the real
KubeRay operator and do not require GPUs, model weights, or a Ray runtime.

To run only this package against an installed test cluster:

```bash
go test -p 1 ./test/e2e/controller/raycluster/... -v -count=1
```

When running the package outside the standard `INSTALL_AIBRIX=true` flow,
ensure that the KubeRay CRDs/operator and `aibrix/inplace-e2e:v1` are available
to cluster nodes. The KubeRay operator must enable
`RayClusterStatusConditions=true` so readiness assertions can observe
`RayClusterProvisioned` and `HeadPodReady`. Set
`AIBRIX_E2E_KEEP_RESOURCES_ON_FAILURE=true` to retain the isolated test
namespace and its resources for diagnostics after a failure.

#### PodSet Controller E2E

The PodSet package runs as part of the default `controller` and `all` suites.
It validates creation and status, scale-up, drain-aware scale-down and
cancellation, timeout-based deletion, recovery after manual Pod deletion, and
owned-resource cleanup. The tests use the lightweight
`aibrix/inplace-e2e:v1` image that the standard controller-suite installation
builds and loads.

To run only this package against an installed test cluster:

```bash
go test -p 1 ./test/e2e/controller/podset/... -v -count=1
```

When running the package outside the standard `INSTALL_AIBRIX=true` flow,
ensure that `aibrix/inplace-e2e:v1` is available to cluster nodes. Set
`AIBRIX_E2E_KEEP_RESOURCES_ON_FAILURE=true` to retain the isolated test
namespace and its resources for diagnostics after a failure.

#### StormService Controller E2E

The StormService controller package contains three lifecycle tests that run as
part of the default controller suite: Replica-mode creation and scaling,
pause/resume with in-place and fallback updates, and progress-deadline failure
and recovery. The installation E2E job builds and loads
`aibrix/inplace-e2e:v1` and `aibrix/inplace-e2e:v2`, which these tests require.

Volcano gang scheduling is opt-in because it requires a cluster with the
Volcano scheduler and `scheduling.volcano.sh/v1beta1` PodGroup CRD installed.
With `KUBECONFIG` pointing at a prepared cluster and the StormService, RoleSet,
and PodSet controllers running, execute only that test with:

```bash
make test-e2e-stormservice-volcano
```

Set `AIBRIX_STORMSERVICE_E2E_KEEP_ON_FAILURE=true` to retain StormService,
RoleSet, PodSet, Pod, ControllerRevision, Service, and PodGroup resources after
a failure for inspection.

The CI-tested scheduler pair is Kubernetes 1.31.0 with Volcano 1.11.2. AIBrix
currently compiles against `volcano.sh/apis` v1.11.2 and validates the
`minMember` and `minTaskMember` PodGroup fields. Volcano 1.14 and newer add the
different `subGroupPolicy` model used by newer RBG tests; that model is outside
this suite. Any Volcano upgrade must review the Go API module, installed CRD
schema, and Volcano's Kubernetes compatibility matrix together.

### Performance Regression Testing

The `regression/` directory contains benchmark configurations for release testing:

- **v0.2.1/**: performance benchmark baseline
- **v0.3.0/**: KV cache variants
- **v0.4.0/**: Helm-based templates for SGLang/VLLM testing

Before each **release**, run performance benchmarks using configurations in `regression/vX.Y.Z/`:

1. Deploy test configurations (YAML manifests or Helm charts)
2. Run benchmark clients against different setups
3. Collect and analyze performance metrics
4. Compare against previous release baselines

See individual `regression/*/README.md` files for detailed benchmark procedures.

## CI/CD Integration

Tests are automatically executed in CI pipelines:
- Unit tests: Every commit
- Integration tests: Pull requests
- E2E tests: Nightly builds and releases
