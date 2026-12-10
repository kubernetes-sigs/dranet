/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package pcidb

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"strings"
	"testing"

	"sigs.k8s.io/dranet/third_party"
)

// The embedded database must name widely deployed network devices. An
// unknown ID gets dra.net/pciDevice "unknown", so filters that select devices
// by name drop it
func TestEmbeddedPCIDBHasRecentDevices(t *testing.T) {
	want := map[string]map[string]string{
		"1d0f": { // Amazon
			"ec20": "Elastic Network Adapter (ENA)",
			"efa4": "Elastic Fabric Adapter (EFA)", // 800 Gbps EFA (2026)
		},
		"1ae0": {"0042": "Compute Engine Virtual Ethernet [gVNIC]"}, // Google
		"1414": {"00ba": "Microsoft Azure Network Adapter"},         // Microsoft MANA
		"15b3": {"1021": "MT2910 Family [ConnectX-7]"},              // NVIDIA (Mellanox)
	}
	zr, err := gzip.NewReader(bytes.NewReader(third_party.PCIDBGZ))
	if err != nil {
		t.Fatalf("embedded pci.ids.gz: %v", err)
	}
	found := map[string]string{}
	vendor := ""
	scanner := bufio.NewScanner(zr)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "\t\t"):
		case strings.HasPrefix(line, "\t"):
			if devices, ok := want[vendor]; ok {
				id, name, _ := strings.Cut(strings.TrimPrefix(line, "\t"), "  ")
				if _, ok := devices[id]; ok {
					found[vendor+":"+id] = name
				}
			}
		default:
			vendor, _, _ = strings.Cut(line, "  ")
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("reading embedded pci.ids.gz: %v", err)
	}
	for v, devices := range want {
		for id, name := range devices {
			if got := found[v+":"+id]; got != name {
				t.Errorf("embedded pci.ids names %s:%s %q, want %q (run make update-pciids)", v, id, got, name)
			}
		}
	}
}
