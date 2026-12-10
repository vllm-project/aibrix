# Images published by the Docker Push Images workflow. Bake builds them in
# parallel for the architecture of the runner.
#
# cache-from reads the build cache that Warm CI Caches saves from
# docker-bake.hcl. That cache is amd64 only. Nothing here writes to it.

group "default" {
  targets = ["controller-manager", "gateway-plugins", "metadata-service", "runtime", "kvcache-watcher", "vllm-mock"]
}

# Pushes to Docker Hub and GHCR by digest, without tags. The workflow's publish
# job adds the tags.
function "push_by_digest" {
  params = [name]
  result = ["type=image,\"name=aibrix/${name},ghcr.io/aibrix/${name}\",push-by-digest=true,name-canonical=true,push=true"]
}

target "controller-manager" {
  context    = "."
  dockerfile = "build/container/Dockerfile"
  output     = push_by_digest("controller-manager")
  cache-from = ["type=gha,scope=controller-manager"]
}

target "gateway-plugins" {
  context    = "."
  dockerfile = "build/container/Dockerfile.gateway"
  output     = push_by_digest("gateway-plugins")
  cache-from = ["type=gha,scope=gateway-plugins"]
}

target "metadata-service" {
  context    = "."
  dockerfile = "build/container/Dockerfile.python"
  target     = "metadata-service"
  output     = push_by_digest("metadata-service")
  cache-from = ["type=gha,scope=metadata-service"]
}

target "runtime" {
  context    = "."
  dockerfile = "build/container/Dockerfile.python"
  target     = "runtime"
  output     = push_by_digest("runtime")
  cache-from = ["type=gha,scope=runtime"]
}

target "kvcache-watcher" {
  context    = "."
  dockerfile = "build/container/Dockerfile.kvcache"
  output     = push_by_digest("kvcache-watcher")
}

target "vllm-mock" {
  context    = "development/app"
  dockerfile = "Dockerfile"
  output     = push_by_digest("vllm-mock")
  cache-from = ["type=gha,scope=vllm-mock"]
}
