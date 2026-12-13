#!/bin/bash

# check the required parameters
if [ -z "$1" ]; then
    echo "Error: Missing required parameter."
    echo "Usage: $0 <target-registry>"
    echo "Example: $0 aibrix-container-registry-cn-beijing.cr.volces.com"
    exit 1
fi

TARGET_REGISTRY=$1

# List of images to sync in the format "source_image:tag new_repo_path"
IMAGES=(
    "redis:7.4 ${TARGET_REGISTRY}/aibrix/redis:7.4"
    "valkey/valkey:8-alpine ${TARGET_REGISTRY}/aibrix/valkey:8-alpine"
    "envoyproxy/envoy:v1.39.6@sha256:1fde8efee875e4e4f6a39a90fe49d9338e1caacce5762034ef9fb4bbb9ad6aed ${TARGET_REGISTRY}/aibrix/envoy:v1.39.6"
    "envoyproxy/gateway:v1.9.4@sha256:defcc385af0998a5e879d56c2760825cd6f107b2ddd62002166c3731f8173164 ${TARGET_REGISTRY}/aibrix/gateway:v1.9.4"
    "aibrix/kuberay-operator:v1.2.1-patch-20250726 ${TARGET_REGISTRY}/aibrix/kuberay-operator:v1.2.1-patch-20250726"
    "busybox:stable ${TARGET_REGISTRY}/aibrix/busybox:stable"
)

for ITEM in "${IMAGES[@]}"; do
    SRC_IMAGE=$(echo $ITEM | awk '{print $1}')
    DST_IMAGE=$(echo $ITEM | awk '{print $2}')

    echo "=== Syncing $SRC_IMAGE to $DST_IMAGE ==="
    case "$SRC_IMAGE" in
        *@sha256:*)
            # Digest-pinned sources keep the full multi-arch index, so the
            # mirror serves the identical digest and manifests can pin it.
            docker buildx imagetools create -t "$DST_IMAGE" "$SRC_IMAGE"
            ;;
        *)
            docker pull "$SRC_IMAGE"
            docker tag "$SRC_IMAGE" "$DST_IMAGE"
            docker push "$DST_IMAGE"
            ;;
    esac
done
