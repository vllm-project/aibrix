#!/bin/bash
# Helpers for run-test.sh.

# Delete only the PodAutoscalers this benchmark creates: the objects declared
# in the autoscaler manifests of the given directory (deploy.yaml and svc.yaml
# are not autoscalers). Each object is deleted by name in the namespace its
# manifest declares, so PodAutoscalers and HPAs that belong to other workloads,
# in any namespace, are left alone.
delete_benchmark_autoscalers() {
    local yaml_dir="${1:-}"
    local manifest
    if [ -z "${yaml_dir}" ]; then
        echo "delete_benchmark_autoscalers: manifest directory is not given" >&2
        return 1
    fi
    if [ ! -d "${yaml_dir}" ]; then
        echo "delete_benchmark_autoscalers: ${yaml_dir} is not a directory" >&2
        return 1
    fi
    for manifest in "${yaml_dir}"/*.yaml; do
        [ -f "${manifest}" ] || continue
        case "$(basename "${manifest}")" in
            deploy.yaml|svc.yaml) continue ;;
        esac
        kubectl delete -f "${manifest}" --ignore-not-found
    done
}
