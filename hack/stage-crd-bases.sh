#!/usr/bin/env bash

# Copyright 2026 The Aibrix Team.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Copy checked-in Helm CRDs into config/crd/bases for envtest consumers.
# CI verifies those chart files against freshly generated bases on the lint job,
# so integration can skip `make manifests` and still load the same CRDs.

set -o errexit
set -o nounset
set -o pipefail

SCRIPT_ROOT=$(dirname "${BASH_SOURCE[0]}")/..
BASES_DIR="${SCRIPT_ROOT}/config/crd/bases"
HELM_CRDS_DIR="${SCRIPT_ROOT}/dist/chart/crds"

if [[ ! -d "${HELM_CRDS_DIR}" ]]; then
  echo "ERROR: Helm CRD directory does not exist: ${HELM_CRDS_DIR}" >&2
  echo "   Please run 'make sync-crds-to-helm' to populate it." >&2
  exit 1
fi

mkdir -p "${BASES_DIR}"
cp "${HELM_CRDS_DIR}"/*.yaml "${BASES_DIR}/"
echo "Staged checked-in CRDs into ${BASES_DIR}"
