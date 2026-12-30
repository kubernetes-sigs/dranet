#!/usr/bin/env bash

# Copyright The Kubernetes Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.


# Check that the embedded PCI ID database (third_party/pciids/pci.ids.gz) is exactly pci.ids from
# the pciutils/pciids commit recorded in third_party/pciids/SOURCE. Refresh both with
# make update-pciids.

set -o errexit
set -o nounset
set -o pipefail

REPO_ROOT=$(dirname "${BASH_SOURCE[0]}")/..
cd "${REPO_ROOT}"

DIR=third_party/pciids
commit=$(sed -n 's/^commit=//p' "${DIR}/SOURCE")
version=$(sed -n 's/^version=//p' "${DIR}/SOURCE")
if [ -z "${commit}" ] || [ -z "${version}" ]; then
  echo "${DIR}/SOURCE has no commit= or version= line. Please run 'make update-pciids'."
  exit 1
fi
url="https://raw.githubusercontent.com/pciutils/pciids/${commit}/pci.ids"

tmp=$(mktemp)
trap 'rm -f "${tmp}"' EXIT

echo "Checking ${DIR}/pci.ids.gz against pciutils/pciids@${commit}..."
curl -fsSL --retry 3 --retry-connrefused "${url}" -o "${tmp}"

# Compare decompressed bytes: gzip builds may compress identical input differently.
if ! gzip -dc "${DIR}/pci.ids.gz" | cmp -s - "${tmp}"; then
  echo ""
  echo "${DIR}/pci.ids.gz does not match ${url}. Please run 'make update-pciids'."
  exit 1
fi
if ! grep -q "^#[[:space:]]*Version:[[:space:]]*${version}\$" "${tmp}"; then
  echo ""
  echo "${DIR}/SOURCE says version ${version}, but ${url} is a different version. Please run 'make update-pciids'."
  exit 1
fi
