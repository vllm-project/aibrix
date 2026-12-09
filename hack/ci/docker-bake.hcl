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
