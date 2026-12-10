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


# Refresh the PCI ID database that dranet embeds (third_party/pciids/pci.ids.gz). dranet names devices
# from it (dra.net/pciVendor, dra.net/pciDevice), so devices newer than the file get "unknown".

set -o errexit -o nounset -o pipefail

URL=${PCIIDS_URL:-https://pci-ids.ucw.cz/v2.2/pci.ids}
OUT="$(git rev-parse --show-toplevel)/third_party/pciids/pci.ids.gz"

# Prints the "# Version:" value of the pci.ids on stdin.
version() { sed -n 's/^#[[:space:]]*Version:[[:space:]]*//p'; }

tmp=$(mktemp)
trap 'rm -f "${tmp}"' EXIT
curl -fsSL --retry 3 --retry-connrefused "${URL}" -o "${tmp}"

# Reject an error page or a truncated download (the real file is ~1.7 MB).
new=$(version < "${tmp}")
if [ -z "${new}" ] || [ "$(wc -c < "${tmp}")" -lt 1000000 ]; then
  echo "${URL} did not return a complete pci.ids file" >&2
  exit 1
fi

old=$(gzip -dc "${OUT}" | version)
gzip -9 -n -c "${tmp}" > "${OUT}"
echo "${old} -> ${new}"
