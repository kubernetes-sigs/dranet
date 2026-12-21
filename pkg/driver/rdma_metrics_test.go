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

package driver

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/containerd/nri/pkg/api"
	"github.com/google/go-cmp/cmp"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/dranet/pkg/apis"
	"sigs.k8s.io/dranet/pkg/features"
	"sigs.k8s.io/dranet/pkg/metrics"
)

type mockDriverCounterReader struct {
	mu       sync.Mutex
	counters map[string]metrics.RawRDMACounters
	err      error
}

func (m *mockDriverCounterReader) Set(dev string, c metrics.RawRDMACounters) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counters == nil {
		m.counters = make(map[string]metrics.RawRDMACounters)
	}
	m.counters[dev] = c
}

func (m *mockDriverCounterReader) ReadCounters(rdmaDev string, _ string) (metrics.RawRDMACounters, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return metrics.RawRDMACounters{}, m.err
	}
	c, ok := m.counters[rdmaDev]
	if !ok {
		return metrics.RawRDMACounters{}, fmt.Errorf("unknown device %s", rdmaDev)
	}
	return c, nil
}

type mockDriverPFCReader struct {
	mu    sync.Mutex
	byDev map[string]map[int]uint64
	err   error
	calls int
}

func (m *mockDriverPFCReader) ReadPFCPauseDurationUs(deviceKey, ifName, _ string) (map[int]uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ifName == "" {
		return nil, nil
	}
	m.calls++
	if m.err != nil {
		return nil, m.err
	}
	return maps.Clone(m.byDev[deviceKey]), nil
}

func setRDMAMetricsForTest(t *testing.T, enabled bool) {
	t.Helper()
	prev := features.DefaultFeatureGate.Enabled(features.RDMAMetrics)
	if err := features.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
		string(features.RDMAMetrics): enabled,
	}); err != nil {
		t.Fatalf("set RDMAMetrics=%v: %v", enabled, err)
	}
	t.Cleanup(func() {
		_ = features.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
			string(features.RDMAMetrics): prev,
		})
	})
}

func newIBOnlyClaim(uid, ns, name, podName, podUID, device string) *resourcev1.ResourceClaim {
	return &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID(uid),
			Namespace: ns,
			Name:      name,
		},
		Status: resourcev1.ResourceClaimStatus{
			ReservedFor: []resourcev1.ResourceClaimConsumerReference{
				{APIGroup: "", Resource: "pods", Name: podName, UID: types.UID(podUID)},
			},
			Allocation: &resourcev1.AllocationResult{
				Devices: resourcev1.DeviceAllocationResult{
					Results: []resourcev1.DeviceRequestAllocationResult{
						{Driver: "dra.net", Device: device, Request: "rdma-0"},
					},
				},
			},
		},
	}
}

func TestExtractWorkloadNamePrecedence(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{
			name: "JobSet takes highest precedence over Job and app",
			labels: map[string]string{
				"jobset.sigs.k8s.io/jobset-name": "train-jobset",
				"batch.kubernetes.io/job-name":   "train-jobset-worker-0",
				"app":                            "worker",
			},
			want: "train-jobset",
		},
		{
			name: "LeaderWorkerSet takes precedence over app.kubernetes.io/name",
			labels: map[string]string{
				"leaderworkerset.sigs.k8s.io/name": "serve-lws",
				"app.kubernetes.io/name":           "serve",
			},
			want: "serve-lws",
		},
		{
			name:   "Standalone Pod with no workload labels returns empty string",
			labels: map[string]string{"env": "prod"},
			want:   "",
		},
		{
			name:   "Nil labels returns empty string",
			labels: nil,
			want:   "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractWorkloadName(tc.labels); got != tc.want {
				t.Errorf("extractWorkloadName() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRDMAMetrics_DisabledIsNoOp(t *testing.T) {
	setRDMAMetricsForTest(t, false)
	ctx := context.Background()

	fakeDB := newFakeInventoryDB()
	fakeDB.IsIBOnlyDeviceFunc = func(string) bool { return true }
	fakeDB.GetRDMADeviceNameFunc = func(string) (string, error) { return "mlx5_0", nil }
	fakeDB.GetDeviceFunc = func(deviceName string) (resourcev1.Device, bool) {
		return resourcev1.Device{Name: deviceName}, true
	}

	store := mustNewPodConfigStore()
	np := &NetworkDriver{
		driverName:        "dra.net",
		nodeName:          "node-0",
		kubeClient:        fake.NewSimpleClientset(),
		netdb:             fakeDB,
		rdmaSharedMode:    true,
		podConfigStore:    store,
		rdmaCounterReader: &mockDriverCounterReader{err: fmt.Errorf("must not be called")},
		eventRecorder:     record.NewFakeRecorder(100),
	}
	np.nriConnected.Store(true)

	claim := newIBOnlyClaim("claim-1", "default", "c1", "pod-1", "pod-uid-1", "ib0")
	res, err := np.PrepareResourceClaims(ctx, []*resourcev1.ResourceClaim{claim})
	if err != nil || res["claim-1"].Err != nil {
		t.Fatalf("PrepareResourceClaims failed: err=%v res=%v", err, res["claim-1"].Err)
	}

	pod := &api.PodSandbox{
		Uid:       "pod-uid-1",
		Name:      "pod-1",
		Namespace: "default",
		Labels:    map[string]string{"jobset.sigs.k8s.io/jobset-name": "ignored"},
		Linux:     &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/var/run/netns/p1"}}},
	}
	if err := np.RunPodSandbox(ctx, pod); err != nil {
		t.Fatalf("RunPodSandbox failed: %v", err)
	}

	podCfg, ok := store.GetPodConfig("pod-uid-1")
	if !ok {
		t.Fatal("missing pod config")
	}
	if podCfg.WorkloadName != "" {
		t.Errorf("WorkloadName = %q, want empty when RDMAMetrics is disabled", podCfg.WorkloadName)
	}
	devCfg := podCfg.DeviceConfigs["ib0"]
	if devCfg.PodMeta != nil || devCfg.NICMeta != nil || devCfg.RDMABaseline != nil {
		t.Errorf("expected nil RDMA metrics fields when disabled, got podMeta=%v nicMeta=%v baseline=%v",
			devCfg.PodMeta, devCfg.NICMeta, devCfg.RDMABaseline)
	}
}

func TestRDMAMetrics_DriverHooksAndBoltRestart(t *testing.T) {
	setRDMAMetricsForTest(t, true)
	ctx := context.Background()

	sysfsRoot := t.TempDir()
	pciDir := filepath.Join(sysfsRoot, "devices", "pci0000:06", "0000:08:00.0")
	if err := os.MkdirAll(pciDir, 0755); err != nil {
		t.Fatal(err)
	}
	ibClassDir := filepath.Join(sysfsRoot, "class", "infiniband", "mlx5_0")
	if err := os.MkdirAll(ibClassDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pciDir, filepath.Join(ibClassDir, "device")); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(t.TempDir(), "dranet.db")
	store1, err := NewPodConfigStore(dbPath)
	if err != nil {
		t.Fatalf("NewPodConfigStore: %v", err)
	}

	fakeDB := newFakeInventoryDB()
	fakeDB.IsIBOnlyDeviceFunc = func(string) bool { return true }
	fakeDB.GetRDMADeviceNameFunc = func(string) (string, error) { return "mlx5_0", nil }
	fakeDB.GetDeviceFunc = func(deviceName string) (resourcev1.Device, bool) {
		return resourcev1.Device{
			Name: deviceName,
			Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
				apis.AttrRDMADevice: {StringValue: ptr.To("mlx5_0")},
			},
		}, true
	}

	reader := &mockDriverCounterReader{}
	reader.Set("mlx5_0", metrics.RawRDMACounters{
		TxBytes:        50_000,
		RxBytes:        80_000,
		TxPackets:      500,
		RxPackets:      800,
		RoCERetrans:    12,
		HasRoCERetrans: true,
		LinkActive:     true,
		HasLinkState:   true,
	})
	pfcReader := &mockDriverPFCReader{}

	np1 := &NetworkDriver{
		driverName:        "dra.net",
		nodeName:          "node-0",
		kubeClient:        fake.NewSimpleClientset(),
		netdb:             fakeDB,
		rdmaSharedMode:    true,
		podConfigStore:    store1,
		rdmaCounterReader: reader,
		rdmaPFCReader:     pfcReader,
		sysfsRoot:         sysfsRoot,
		eventRecorder:     record.NewFakeRecorder(100),
	}
	np1.nriConnected.Store(true)

	claim := newIBOnlyClaim("claim-uid-1", "ai-train", "rdma-claim-0", "trainer-0", "pod-uid-1", "0000-08-00-0")
	prepRes, err := np1.PrepareResourceClaims(ctx, []*resourcev1.ResourceClaim{claim})
	if err != nil || prepRes["claim-uid-1"].Err != nil {
		t.Fatalf("PrepareResourceClaims failed: err=%v, res=%v", err, prepRes["claim-uid-1"].Err)
	}
	if pfcReader.calls != 0 {
		t.Errorf("expected 0 PFC calls for IB-only device, got %d", pfcReader.calls)
	}

	podSandbox := &api.PodSandbox{
		Uid:       "pod-uid-1",
		Name:      "trainer-0",
		Namespace: "ai-train",
		Labels:    map[string]string{"jobset.sigs.k8s.io/jobset-name": "train-70b"},
		Linux:     &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/var/run/netns/trainer-0"}}},
	}
	if err := np1.RunPodSandbox(ctx, podSandbox); err != nil {
		t.Fatalf("RunPodSandbox failed: %v", err)
	}

	// Simulate daemon restart: close and reopen BoltDB, then run Synchronize.
	if err := store1.Close(); err != nil {
		t.Fatalf("store1.Close: %v", err)
	}
	store2, err := NewPodConfigStore(dbPath)
	if err != nil {
		t.Fatalf("reopen PodConfigStore: %v", err)
	}
	defer store2.Close()

	// Advance counters before Synchronize to confirm the persisted baseline is NOT overwritten.
	reader.Set("mlx5_0", metrics.RawRDMACounters{TxBytes: 99_000, RxBytes: 99_000, TxPackets: 999, RxPackets: 999})

	np2 := &NetworkDriver{
		driverName:        "dra.net",
		nodeName:          "node-0",
		kubeClient:        fake.NewSimpleClientset(),
		netdb:             fakeDB,
		rdmaSharedMode:    true,
		podConfigStore:    store2,
		rdmaCounterReader: reader,
		rdmaPFCReader:     pfcReader,
		sysfsRoot:         sysfsRoot,
		eventRecorder:     record.NewFakeRecorder(100),
	}
	if _, err := np2.Synchronize(ctx, []*api.PodSandbox{podSandbox}, nil); err != nil {
		t.Fatalf("Synchronize after restart failed: %v", err)
	}

	got := store2.GetAllocatedRDMADevices()
	want := []metrics.AllocatedRDMADevice{{
		PodUID:       "pod-uid-1",
		PodName:      "trainer-0",
		PodNamespace: "ai-train",
		WorkloadName: "train-70b",
		PodNetNS:     "/var/run/netns/trainer-0",
		DeviceName:   "0000-08-00-0",
		RDMADevice:   "mlx5_0",
		PCIAddress:   "0000:08:00.0",
		Baseline: &metrics.RDMABaseline{
			TxBytes:        50_000,
			RxBytes:        80_000,
			TxPackets:      500,
			RxPackets:      800,
			RoCERetrans:    12,
			HasRoCERetrans: true,
		},
	}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("GetAllocatedRDMADevices() after restart mismatch (-want +got):\n%s", diff)
	}

	unprepRes, err := np2.UnprepareResourceClaims(ctx, []kubeletplugin.NamespacedObject{
		{NamespacedName: types.NamespacedName{Namespace: "ai-train", Name: "rdma-claim-0"}, UID: "claim-uid-1"},
	})
	if err != nil || unprepRes["claim-uid-1"] != nil {
		t.Fatalf("UnprepareResourceClaims failed: err=%v, res=%v", err, unprepRes["claim-uid-1"])
	}
	if remaining := store2.GetAllocatedRDMADevices(); len(remaining) != 0 {
		t.Errorf("expected 0 allocated RDMA devices after unprepare, got %d", len(remaining))
	}
}

func TestRDMAMetrics_PopulateMetadataNetdevOnHostAndPFC(t *testing.T) {
	sysfsRoot := t.TempDir()
	pciDir := filepath.Join(sysfsRoot, "devices", "pci0000:00", "0000:08:00.0")
	if err := os.MkdirAll(pciDir, 0755); err != nil {
		t.Fatal(err)
	}
	physNet := filepath.Join(sysfsRoot, "class", "net", "gpu0rdma0")
	if err := os.MkdirAll(physNet, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pciDir, filepath.Join(physNet, "device")); err != nil {
		t.Fatal(err)
	}

	reader := &mockDriverCounterReader{}
	reader.Set("mlx5_0", metrics.RawRDMACounters{TxBytes: 100})
	pfc := &mockDriverPFCReader{byDev: map[string]map[int]uint64{"mlx5_0": {5: 1200, 6: 3400}}}
	np := &NetworkDriver{rdmaCounterReader: reader, rdmaPFCReader: pfc, sysfsRoot: sysfsRoot}
	claim := newIBOnlyClaim("c1", "ns", "claim", "pod", "p1", "dev")

	cases := []struct {
		name       string
		hostIf     string
		parentIf   string
		ifType     apis.InterfaceType
		wantIf     string
		wantOnHost bool
	}{
		{"pre-created virtual IPVLAN", "gpu0ipvlan0", "gpu0rdma0", apis.InterfaceTypePassthrough, "gpu0rdma0", true},
		{"DRANET-managed IPVLAN subinterface", "gpu0rdma0", "", apis.InterfaceTypeIPVLAN, "gpu0rdma0", true},
		{"passthrough physical NIC", "gpu0rdma0", "", apis.InterfaceTypePassthrough, "gpu0rdma0", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DeviceConfig{
				RDMADevice:                  RDMAConfig{LinkDev: "mlx5_0"},
				NetworkInterfaceConfigInPod: apis.NetworkConfig{Interface: apis.InterfaceConfig{Type: tc.ifType}},
			}
			np.populateRDMAMetricsMetadata(claim, "p1", tc.hostIf, tc.parentIf, &cfg)
			if cfg.NICMeta == nil || cfg.NICMeta.InterfaceName != tc.wantIf || cfg.NICMeta.NetdevOnHost != tc.wantOnHost {
				t.Fatalf("NICMeta = %+v, want InterfaceName=%q NetdevOnHost=%v", cfg.NICMeta, tc.wantIf, tc.wantOnHost)
			}
			if diff := cmp.Diff(map[int]uint64{5: 1200, 6: 3400}, cfg.RDMABaseline.PFCPauseDurationUs); diff != "" {
				t.Errorf("PFCPauseDurationUs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRDMAMetrics_FailOpenWhenCounterReadFails(t *testing.T) {
	setRDMAMetricsForTest(t, true)
	ctx := context.Background()

	fakeDB := newFakeInventoryDB()
	fakeDB.IsIBOnlyDeviceFunc = func(string) bool { return true }
	fakeDB.GetRDMADeviceNameFunc = func(string) (string, error) { return "mlx5_broken", nil }
	fakeDB.GetDeviceFunc = func(deviceName string) (resourcev1.Device, bool) {
		return resourcev1.Device{Name: deviceName}, true
	}

	store := mustNewPodConfigStore()
	np := &NetworkDriver{
		driverName:        "dra.net",
		nodeName:          "node-0",
		netdb:             fakeDB,
		rdmaSharedMode:    true,
		podConfigStore:    store,
		rdmaCounterReader: &mockDriverCounterReader{err: fmt.Errorf("simulated sysfs EIO")},
		sysfsRoot:         t.TempDir(),
		eventRecorder:     record.NewFakeRecorder(100),
	}
	np.nriConnected.Store(true)

	claim := newIBOnlyClaim("claim-failopen", "default", "claim-1", "pod-1", "pod-failopen", "ib0")
	res, err := np.PrepareResourceClaims(ctx, []*resourcev1.ResourceClaim{claim})
	if err != nil || res["claim-failopen"].Err != nil {
		t.Fatalf("PrepareResourceClaims must fail-open on metrics read error, got err=%v, res=%v", err, res["claim-failopen"].Err)
	}
	cfg, ok := store.GetDeviceConfig("pod-failopen", "ib0")
	if !ok {
		t.Fatal("expected DeviceConfig to be persisted despite baseline read error")
	}
	if cfg.RDMABaseline != nil {
		t.Errorf("expected nil RDMABaseline on read failure, got %#v", cfg.RDMABaseline)
	}
}

func TestBackfillRDMABaselineDoesNotResurrectDeletedPod(t *testing.T) {
	store := mustNewPodConfigStore()
	store.BackfillRDMABaselineIfPresent(
		"deleted-pod-uid",
		"dev0",
		&PodWorkloadMeta{PodName: "ghost", PodNamespace: "default"},
		&PhysicalNICMeta{RDMADevice: "mlx5_0"},
		&metrics.RDMABaseline{TxBytes: 100},
	)
	if len(store.ListPods()) != 0 {
		t.Fatalf("BackfillRDMABaselineIfPresent resurrected a deleted pod: %v", store.ListPods())
	}
}
