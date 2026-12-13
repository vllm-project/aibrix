# Images used by the CI end-to-end jobs. Bake builds them in parallel.

variable "TAG" {
  type    = string
  default = "nightly"
}

# Only the cache warming run on main sets this to "true". Every other run just
# reads the cache, so pull requests don't fill the repository's cache quota.
variable "CACHE_WRITE" {
  type    = string
  default = "false"
}

function "gha_cache_to" {
  params = [scope]
  result = CACHE_WRITE == "true" ? ["type=gha,mode=max,scope=${scope}"] : []
}

group "default" {
  targets = ["controller-manager", "gateway-plugins", "runtime", "metadata-service", "vllm-mock"]
}

# The installation e2e job also needs the test-only images, built here so they
# share the parallel build, the cache and the single kind load.
group "e2e" {
  targets = ["default", "inplace-e2e-v1", "inplace-e2e-v2", "external-router-e2e"]
}

target "controller-manager" {
  context    = "."
  dockerfile = "build/container/Dockerfile"
  tags       = ["aibrix/controller-manager:${TAG}"]
  cache-from = ["type=gha,scope=controller-manager"]
  cache-to   = gha_cache_to("controller-manager")
}

target "gateway-plugins" {
  context    = "."
  dockerfile = "build/container/Dockerfile.gateway"
  tags       = ["aibrix/gateway-plugins:${TAG}"]
  cache-from = ["type=gha,scope=gateway-plugins"]
  cache-to   = gha_cache_to("gateway-plugins")
}

target "runtime" {
  context    = "."
  dockerfile = "build/container/Dockerfile.python"
  target     = "runtime"
  tags       = ["aibrix/runtime:${TAG}"]
  cache-from = ["type=gha,scope=runtime"]
  cache-to   = gha_cache_to("runtime")
}

target "metadata-service" {
  context    = "."
  dockerfile = "build/container/Dockerfile.python"
  target     = "metadata-service"
  tags       = ["aibrix/metadata-service:${TAG}"]
  cache-from = ["type=gha,scope=metadata-service"]
  cache-to   = gha_cache_to("metadata-service")
}

target "vllm-mock" {
  context    = "development/app"
  dockerfile = "Dockerfile"
  tags       = ["aibrix/vllm-mock:${TAG}"]
  cache-from = ["type=gha,scope=vllm-mock"]
  cache-to   = gha_cache_to("vllm-mock")
}

# The RoleSet in-place update e2e rolls a pod from v1 to v2 of this image.
target "inplace-e2e-v1" {
  context = "test/e2e/controller/roleset/inplace-image"
  args    = { INPLACE_E2E_VERSION = "v1" }
  tags    = ["aibrix/inplace-e2e:v1"]
}

target "inplace-e2e-v2" {
  inherits = ["inplace-e2e-v1"]
  args     = { INPLACE_E2E_VERSION = "v2" }
  tags     = ["aibrix/inplace-e2e:v2"]
}

target "external-router-e2e" {
  context    = "test/e2e/gateway/routing/testdata/external-router"
  tags       = ["aibrix/external-router-e2e:nightly"]
  cache-from = ["type=gha,scope=external-router-e2e"]
  cache-to   = gha_cache_to("external-router-e2e")
}
