#!/bin/bash
# Checks that the autoscaling benchmark only deletes its own autoscalers.
# Runs without a cluster: a fake kubectl on PATH records every call.
set -u

here="$(cd "$(dirname "$0")/.." && pwd)"
fail=0
check() { # check <description> <command...>
    local desc=$1; shift
    if "$@"; then echo "PASS: ${desc}"; else echo "FAIL: ${desc}"; fail=1; fi
}

tmp=$(mktemp -d)
trap 'rm -rf "${tmp}"' EXIT
mkdir -p "${tmp}/bin"
cat > "${tmp}/bin/kubectl" <<'FAKE'
#!/bin/bash
echo "$*" >> "${KUBECTL_LOG}"
FAKE
chmod +x "${tmp}/bin/kubectl"
export KUBECTL_LOG="${tmp}/kubectl.log"
: > "${KUBECTL_LOG}"

# 1. run-test.sh must not contain a cluster-wide delete.
no_cluster_wide_delete() {
    ! grep -nE 'kubectl +delete +.*(--all-namespaces|--all|-A)( |$)' "${here}/run-test.sh"
}
check "run-test.sh has no cluster-wide kubectl delete" no_cluster_wide_delete

# 2. The cleanup helper deletes exactly the autoscaler manifests.
if [ -f "${here}/cleanup_autoscalers.sh" ]; then
    source "${here}/cleanup_autoscalers.sh"
    ( PATH="${tmp}/bin:${PATH}" && delete_benchmark_autoscalers "${here}/deepseek-llm-7b-chat" )

    only_manifest_deletes() {
        ! grep -vE '^delete -f .*/(apa|hpa|kpa|optimizer-kpa)\.yaml --ignore-not-found$' "${KUBECTL_LOG}"
    }
    check "helper only deletes the four autoscaler manifests" only_manifest_deletes
    check "helper deletes all four autoscaler manifests" \
        test "$(wc -l < "${KUBECTL_LOG}")" -eq 4
    no_deploy_or_svc() {
        ! grep -E 'deploy.yaml|svc.yaml' "${KUBECTL_LOG}"
    }
    check "helper does not touch deploy.yaml or svc.yaml" no_deploy_or_svc

    # A missing or empty directory argument must fail without calling kubectl.
    : > "${KUBECTL_LOG}"
    rejects_bad_dir() {
        ( PATH="${tmp}/bin:${PATH}" && ! delete_benchmark_autoscalers "$1" ) 2>/dev/null
    }
    check "helper rejects an empty directory argument" rejects_bad_dir ""
    check "helper rejects a missing directory" rejects_bad_dir "${tmp}/does-not-exist"
    check "helper made no kubectl call for bad input" test ! -s "${KUBECTL_LOG}"
else
    check "cleanup_autoscalers.sh exists" false
fi

exit ${fail}
