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

package metrics

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func writeSysfsFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestSysfsReader_ReadCounters(t *testing.T) {
	sysfsRoot := t.TempDir()
	portDir := filepath.Join(sysfsRoot, "class", "infiniband", "mlx5_0", "ports", "1")

	// port_xmit_data and port_rcv_data are in 4-byte words.
	writeSysfsFile(t, filepath.Join(portDir, "counters", "port_xmit_data"), "250\n")
	writeSysfsFile(t, filepath.Join(portDir, "counters", "port_rcv_data"), "500\n")
	writeSysfsFile(t, filepath.Join(portDir, "counters", "port_xmit_packets"), "10\n")
	writeSysfsFile(t, filepath.Join(portDir, "counters", "port_rcv_packets"), "20\n")
	writeSysfsFile(t, filepath.Join(portDir, "hw_counters", "roce_adp_retrans"), "7\n")
	writeSysfsFile(t, filepath.Join(portDir, "hw_counters", "out_of_buffer"), "2\n")
	writeSysfsFile(t, filepath.Join(portDir, "state"), "4: ACTIVE\n")

	reader := NewSysfsReader(sysfsRoot)
	got, err := reader.ReadCounters("mlx5_0", "")
	if err != nil {
		t.Fatalf("ReadCounters() unexpected error: %v", err)
	}

	want := RawRDMACounters{
		TxBytes:          1000, // 250 * 4
		RxBytes:          2000, // 500 * 4
		TxPackets:        10,
		RxPackets:        20,
		RoCERetrans:      7,
		HasRoCERetrans:   true,
		RxOutOfBuffer:    2,
		HasRxOutOfBuffer: true,
		LinkActive:       true,
		HasLinkState:     true,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("ReadCounters() mismatch (-want +got):\n%s", diff)
	}

	// Verify DOWN state maps to LinkActive = false.
	writeSysfsFile(t, filepath.Join(portDir, "state"), "1: DOWN\n")
	gotDown, err := reader.ReadCounters("mlx5_0", "")
	if err != nil {
		t.Fatalf("ReadCounters() on DOWN port failed: %v", err)
	}
	if !gotDown.HasLinkState || gotDown.LinkActive {
		t.Errorf("LinkActive on DOWN state = (%v, %v), want (true, false)", gotDown.HasLinkState, gotDown.LinkActive)
	}
}

func TestSysfsReader_OptionalHwCountersAbsent(t *testing.T) {
	sysfsRoot := t.TempDir()
	portDir := filepath.Join(sysfsRoot, "class", "infiniband", "mlx5_3", "ports", "1")

	writeSysfsFile(t, filepath.Join(portDir, "counters", "port_xmit_data"), "10\n")
	writeSysfsFile(t, filepath.Join(portDir, "counters", "port_rcv_data"), "20\n")
	writeSysfsFile(t, filepath.Join(portDir, "counters", "port_xmit_packets"), "1\n")
	writeSysfsFile(t, filepath.Join(portDir, "counters", "port_rcv_packets"), "2\n")
	// Intentionally omit roce_adp_retrans (e.g., SR-IOV VF or IB-only NIC) while keeping out_of_buffer.
	writeSysfsFile(t, filepath.Join(portDir, "hw_counters", "out_of_buffer"), "5\n")

	reader := NewSysfsReader(sysfsRoot)
	got, err := reader.ReadCounters("mlx5_3", "")
	if err != nil {
		t.Fatalf("ReadCounters() unexpected error when optional hw_counter is missing: %v", err)
	}
	if got.HasRoCERetrans {
		t.Errorf("HasRoCERetrans = true, want false when roce_adp_retrans is absent")
	}
	if !got.HasRxOutOfBuffer || got.RxOutOfBuffer != 5 {
		t.Errorf("RxOutOfBuffer = (%v, %d), want (true, 5)", got.HasRxOutOfBuffer, got.RxOutOfBuffer)
	}
	if got.HasLinkState {
		t.Errorf("HasLinkState = true, want false when state file is absent")
	}
}

func TestSysfsReader_Errors(t *testing.T) {
	reader := NewSysfsReader(t.TempDir())
	if _, err := reader.ReadCounters("nonexistent_mlx5", ""); err == nil {
		t.Fatal("expected error for missing RDMA device, got nil")
	}
	if _, err := reader.ReadCounters("", ""); err == nil {
		t.Fatal("expected error for empty RDMA device, got nil")
	}
	if _, err := reader.ReadCounters("mlx5_0", "/var/run/netns/pod-1"); !errors.Is(err, ErrExclusiveModeUnsupported) {
		t.Fatalf("expected ErrExclusiveModeUnsupported for non-empty netnsPath, got %v", err)
	}
}

func TestRDMABaseline_Clone(t *testing.T) {
	orig := NewBaselineFromCounters(RawRDMACounters{TxBytes: 100}, map[int]uint64{5: 42})
	cp := orig.Clone()
	cp.PFCPauseDurationUs[5] = 999
	if orig.PFCPauseDurationUs[5] != 42 {
		t.Fatalf("Clone() did not deep-copy PFCPauseDurationUs: orig=%d", orig.PFCPauseDurationUs[5])
	}
	var nilBase *RDMABaseline
	if nilBase.Clone() != nil {
		t.Fatal("Clone() on nil baseline should return nil")
	}
}

func TestResolvePhysicalNIC(t *testing.T) {
	t.Run("virtual IPVLAN resolves physical parent NIC and PCI BDF via sysfs", func(t *testing.T) {
		sysfsRoot := t.TempDir()

		pciDevDir := filepath.Join(sysfsRoot, "devices", "pci0000:06", "0000:06:00.0", "0000:08:00.0")
		if err := os.MkdirAll(filepath.Join(pciDevDir, "net", "gpu0rdma0"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(pciDevDir, "infiniband", "mlx5_0"), 0755); err != nil {
			t.Fatal(err)
		}

		virtNetDir := filepath.Join(sysfsRoot, "devices", "virtual", "net", "gpu0ipvlan0")
		if err := os.MkdirAll(virtNetDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(sysfsRoot, "class", "net"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(virtNetDir, filepath.Join(sysfsRoot, "class", "net", "gpu0ipvlan0")); err != nil {
			t.Fatal(err)
		}

		ibClassDir := filepath.Join(sysfsRoot, "class", "infiniband", "mlx5_0")
		if err := os.MkdirAll(ibClassDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(pciDevDir, filepath.Join(ibClassDir, "device")); err != nil {
			t.Fatal(err)
		}

		gotIf, gotPCI := ResolvePhysicalNIC(sysfsRoot, "gpu0ipvlan0", "mlx5_0", "", "")
		if gotIf != "gpu0rdma0" {
			t.Errorf("physicalIfName = %q, want %q", gotIf, "gpu0rdma0")
		}
		if gotPCI != "0000:08:00.0" {
			t.Errorf("pciAddress = %q, want %q", gotPCI, "0000:08:00.0")
		}
	})

	t.Run("physical PF or SR-IOV VF keeps its own interface name and snapshot PCI address", func(t *testing.T) {
		sysfsRoot := t.TempDir()
		vfPCIDir := filepath.Join(sysfsRoot, "devices", "pci0000:8c", "0000:8e:00.2")
		if err := os.MkdirAll(vfPCIDir, 0755); err != nil {
			t.Fatal(err)
		}
		netEntryDir := filepath.Join(sysfsRoot, "class", "net", "eth2")
		if err := os.MkdirAll(netEntryDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(vfPCIDir, filepath.Join(netEntryDir, "device")); err != nil {
			t.Fatal(err)
		}

		gotIf, gotPCI := ResolvePhysicalNIC(sysfsRoot, "eth2", "mlx5_2", "ignoredParent", "0000:8e:00.2")
		if gotIf != "eth2" {
			t.Errorf("physicalIfName = %q, want %q", gotIf, "eth2")
		}
		if gotPCI != "0000:8e:00.2" {
			t.Errorf("pciAddress = %q, want %q", gotPCI, "0000:8e:00.2")
		}
	})

	t.Run("IB-only and auxiliary-bus device resolves empty interface name and parent PCI BDF", func(t *testing.T) {
		sysfsRoot := t.TempDir()
		auxDevDir := filepath.Join(sysfsRoot, "devices", "pci0000:00", "0000:12:00.0", "idpf.rdma.0")
		if err := os.MkdirAll(auxDevDir, 0755); err != nil {
			t.Fatal(err)
		}
		ibClassDir := filepath.Join(sysfsRoot, "class", "infiniband", "irdma0")
		if err := os.MkdirAll(ibClassDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(auxDevDir, filepath.Join(ibClassDir, "device")); err != nil {
			t.Fatal(err)
		}

		gotIf, gotPCI := ResolvePhysicalNIC(sysfsRoot, "", "irdma0", "", "")
		if gotIf != "" {
			t.Errorf("physicalIfName = %q, want empty string", gotIf)
		}
		if gotPCI != "0000:12:00.0" {
			t.Errorf("pciAddress = %q, want %q", gotPCI, "0000:12:00.0")
		}
	})
}
