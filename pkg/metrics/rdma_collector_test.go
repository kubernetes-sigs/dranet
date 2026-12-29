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
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type fakeAllocationSource struct {
	mu     sync.Mutex
	allocs []AllocatedRDMADevice
}

func (f *fakeAllocationSource) set(allocs ...AllocatedRDMADevice) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allocs = append([]AllocatedRDMADevice(nil), allocs...)
}

func (f *fakeAllocationSource) GetAllocatedRDMADevices() []AllocatedRDMADevice {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]AllocatedRDMADevice, len(f.allocs))
	copy(out, f.allocs)
	return out
}

type counterReadCall struct {
	rdmaDev   string
	netnsPath string
}

type fakeCounterReader struct {
	mu    sync.Mutex
	data  map[string]RawRDMACounters
	errs  map[string]error
	calls []counterReadCall
}

func (f *fakeCounterReader) set(dev string, raw RawRDMACounters) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data == nil {
		f.data = make(map[string]RawRDMACounters)
	}
	f.data[dev] = raw
}

func (f *fakeCounterReader) ReadCounters(rdmaDev, netnsPath string) (RawRDMACounters, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, counterReadCall{rdmaDev: rdmaDev, netnsPath: netnsPath})
	if err := f.errs[rdmaDev]; err != nil {
		return RawRDMACounters{}, err
	}
	return f.data[rdmaDev], nil
}

type pfcReadCall struct {
	deviceKey string
	ifName    string
	netnsPath string
}

type fakePFCReader struct {
	mu    sync.Mutex
	data  map[string]map[int]uint64
	errs  map[string]error
	calls []pfcReadCall
}

func (f *fakePFCReader) set(dev string, vals map[int]uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data == nil {
		f.data = make(map[string]map[int]uint64)
	}
	f.data[dev] = maps.Clone(vals)
}

func (f *fakePFCReader) ReadPFCPauseDurationUs(deviceKey, ifName, netnsPath string) (map[int]uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, pfcReadCall{deviceKey: deviceKey, ifName: ifName, netnsPath: netnsPath})
	if err := f.errs[deviceKey]; err != nil {
		return nil, err
	}
	return maps.Clone(f.data[deviceKey]), nil
}

type metricSample struct {
	labels  map[string]string
	counter float64
	gauge   float64
}

func gatherByName(t *testing.T, reg *prometheus.Registry) map[string][]metricSample {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() failed: %v", err)
	}
	out := make(map[string][]metricSample, len(mfs))
	for _, mf := range mfs {
		samples := make([]metricSample, 0, len(mf.GetMetric()))
		for _, m := range mf.GetMetric() {
			labels := make(map[string]string, len(m.GetLabel()))
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			samples = append(samples, metricSample{
				labels:  labels,
				counter: m.GetCounter().GetValue(),
				gauge:   m.GetGauge().GetValue(),
			})
		}
		out[mf.GetName()] = samples
	}
	return out
}

func findMetric(t *testing.T, mfs map[string][]metricSample, name string, wantLabels map[string]string) metricSample {
	t.Helper()
	samples, ok := mfs[name]
	if !ok {
		t.Fatalf("metric family %q not found", name)
	}
	for _, s := range samples {
		match := true
		for k, v := range wantLabels {
			if s.labels[k] != v {
				match = false
				break
			}
		}
		if match {
			return s
		}
	}
	t.Fatalf("metric %q with labels %v not found in %+v", name, wantLabels, samples)
	return metricSample{}
}

func assertCounter(t *testing.T, mfs map[string][]metricSample, name string, labels map[string]string, want float64) {
	t.Helper()
	got := findMetric(t, mfs, name, labels).counter
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s%v = %v, want %v", name, labels, got, want)
	}
}

func scrapeHTTP(t *testing.T, h http.Handler) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/metrics/workload", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics/workload status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}

func TestRDMACollector_Lifecycle(t *testing.T) {
	src := &fakeAllocationSource{}
	reader := &fakeCounterReader{}
	pfc := &fakePFCReader{}

	collector := NewRDMACollector("node-1", src, true, reader, pfc)
	reg := prometheus.NewRegistry()
	reg.MustRegister(collector)
	handler := promhttp.HandlerFor(reg, promhttp.HandlerOpts{})

	// 1. Empty registry produces no RDMA series and no default Go/process metrics.
	if body := scrapeHTTP(t, handler); strings.Contains(body, "network_rdma_") || strings.Contains(body, "go_goroutines") {
		t.Fatalf("expected empty isolated scrape, got:\n%s", body)
	}

	// 2. Pod A claims mlx5_0; initial scrape starts at 0 for all counters (incl. PFC).
	baseRaw := RawRDMACounters{
		TxBytes:          1000,
		RxBytes:          2000,
		TxPackets:        10,
		RxPackets:        20,
		RoCERetrans:      math.MaxUint32 - 5,
		HasRoCERetrans:   true,
		RxOutOfBuffer:    100,
		HasRxOutOfBuffer: true,
		LinkActive:       true,
		HasLinkState:     true,
	}
	basePFC := map[int]uint64{5: 1_000_000, 7: 500_000}
	reader.set("mlx5_0", baseRaw)
	pfc.set("mlx5_0", basePFC)

	podALabels := map[string]string{
		"node":             "node-1",
		"pod":              "pod-a",
		"namespace":        "ml",
		"workload_name":    "train-job",
		"rdma_device":      "mlx5_0",
		"interface_name":   "eth1",
		"rdma_pci_address": "0000:08:00.0",
	}
	src.set(AllocatedRDMADevice{
		PodUID:        "uid-a",
		PodName:       "pod-a",
		PodNamespace:  "ml",
		WorkloadName:  "train-job",
		RDMADevice:    "mlx5_0",
		InterfaceName: "eth1",
		PCIAddress:    "0000:08:00.0",
		NetdevOnHost:  true,
		Baseline:      NewBaselineFromCounters(baseRaw, basePFC),
	})

	mfs := gatherByName(t, reg)
	assertCounter(t, mfs, "network_rdma_tx_bytes_total", podALabels, 0)
	assertCounter(t, mfs, "network_rdma_rx_bytes_total", podALabels, 0)
	assertCounter(t, mfs, "network_rdma_tx_packets_total", podALabels, 0)
	assertCounter(t, mfs, "network_rdma_rx_packets_total", podALabels, 0)
	assertCounter(t, mfs, "network_rdma_roce_retransmissions_total", podALabels, 0)
	assertCounter(t, mfs, "network_rdma_errors_rx_out_of_buffer_total", podALabels, 0)
	assertCounter(t, mfs, "network_rdma_pfc_pause_duration_seconds_total", map[string]string{"pod": "pod-a", "priority": "5"}, 0)
	assertCounter(t, mfs, "network_rdma_pfc_pause_duration_seconds_total", map[string]string{"pod": "pod-a", "priority": "7"}, 0)
	if got := findMetric(t, mfs, "network_rdma_link_status", podALabels).gauge; got != 1 {
		t.Errorf("link_status = %v, want 1", got)
	}

	// 3. Traffic advances, roce_adp_retrans wraps past uint32 max (+10: 5 to max, +1 to 0, +4 to 4),
	//    and PFC advances (+2.5s on prio 5, +0.25s on prio 7).
	reader.set("mlx5_0", RawRDMACounters{
		TxBytes:          5000,
		RxBytes:          10000,
		TxPackets:        50,
		RxPackets:        100,
		RoCERetrans:      4,
		HasRoCERetrans:   true,
		RxOutOfBuffer:    107,
		HasRxOutOfBuffer: true,
		LinkActive:       true,
		HasLinkState:     true,
	})
	pfc.set("mlx5_0", map[int]uint64{5: 3_500_000, 7: 750_000})

	mfs = gatherByName(t, reg)
	assertCounter(t, mfs, "network_rdma_tx_bytes_total", podALabels, 4000)
	assertCounter(t, mfs, "network_rdma_rx_bytes_total", podALabels, 8000)
	assertCounter(t, mfs, "network_rdma_tx_packets_total", podALabels, 40)
	assertCounter(t, mfs, "network_rdma_rx_packets_total", podALabels, 80)
	assertCounter(t, mfs, "network_rdma_roce_retransmissions_total", podALabels, 10)
	assertCounter(t, mfs, "network_rdma_errors_rx_out_of_buffer_total", podALabels, 7)
	assertCounter(t, mfs, "network_rdma_pfc_pause_duration_seconds_total", map[string]string{"pod": "pod-a", "priority": "5"}, 2.5)
	assertCounter(t, mfs, "network_rdma_pfc_pause_duration_seconds_total", map[string]string{"pod": "pod-a", "priority": "7"}, 0.25)

	// 4. NIC hardware reset (64-bit counters drop): add new raw values monotonically
	//    instead of underflowing or misclassifying a high hw_counter as a uint32 wrap.
	reader.set("mlx5_0", RawRDMACounters{
		TxBytes:          300,
		RxBytes:          400,
		TxPackets:        3,
		RxPackets:        4,
		RoCERetrans:      2,
		HasRoCERetrans:   true,
		RxOutOfBuffer:    1,
		HasRxOutOfBuffer: true,
		LinkActive:       false,
		HasLinkState:     true,
	})
	pfc.set("mlx5_0", map[int]uint64{5: 100_000, 7: 0})

	mfs = gatherByName(t, reg)
	assertCounter(t, mfs, "network_rdma_tx_bytes_total", podALabels, 4300)
	assertCounter(t, mfs, "network_rdma_rx_bytes_total", podALabels, 8400)
	assertCounter(t, mfs, "network_rdma_tx_packets_total", podALabels, 43)
	assertCounter(t, mfs, "network_rdma_rx_packets_total", podALabels, 84)
	assertCounter(t, mfs, "network_rdma_roce_retransmissions_total", podALabels, 12)
	assertCounter(t, mfs, "network_rdma_errors_rx_out_of_buffer_total", podALabels, 8)
	assertCounter(t, mfs, "network_rdma_pfc_pause_duration_seconds_total", map[string]string{"pod": "pod-a", "priority": "5"}, 2.6)
	assertCounter(t, mfs, "network_rdma_pfc_pause_duration_seconds_total", map[string]string{"pod": "pod-a", "priority": "7"}, 0.25)
	if got := findMetric(t, mfs, "network_rdma_link_status", podALabels).gauge; got != 0 {
		t.Errorf("link_status = %v, want 0", got)
	}

	// 5. Pod A releases mlx5_0; series disappear and tracker state is pruned.
	src.set()
	if mfs := gatherByName(t, reg); len(mfs) != 0 {
		t.Fatalf("expected no metric families after release, got %d", len(mfs))
	}
	collector.mu.Lock()
	numTrackers := len(collector.trackers)
	collector.mu.Unlock()
	if numTrackers != 0 {
		t.Fatalf("expected 0 trackers after release, got %d", numTrackers)
	}

	// 6. Pod B claims the same NIC and starts cleanly at 0 (even without optional hw_counters).
	podBRaw := RawRDMACounters{
		TxBytes:      900,
		RxBytes:      1200,
		TxPackets:    9,
		RxPackets:    12,
		LinkActive:   true,
		HasLinkState: true,
	}
	reader.set("mlx5_0", podBRaw)
	pfc.set("mlx5_0", nil)
	src.set(AllocatedRDMADevice{
		PodUID:        "uid-b",
		PodName:       "pod-b",
		PodNamespace:  "ml",
		WorkloadName:  "eval-job",
		RDMADevice:    "mlx5_0",
		InterfaceName: "eth1",
		PCIAddress:    "0000:08:00.0",
		NetdevOnHost:  true,
		Baseline:      NewBaselineFromCounters(podBRaw, nil),
	})

	mfs = gatherByName(t, reg)
	assertCounter(t, mfs, "network_rdma_tx_bytes_total", map[string]string{"pod": "pod-b"}, 0)
	if _, ok := mfs["network_rdma_roce_retransmissions_total"]; ok {
		t.Errorf("expected absent roce_retransmissions when counter is not exposed")
	}
	if _, ok := mfs["network_rdma_pfc_pause_duration_seconds_total"]; ok {
		t.Errorf("expected absent pfc_pause_duration when counter is not exposed")
	}
	if body := scrapeHTTP(t, handler); !strings.Contains(body, `pod="pod-b"`) || strings.Contains(body, `pod="pod-a"`) {
		t.Errorf("unexpected HTTP scrape output:\n%s", body)
	}
}

func TestRDMACollector_HardwareResetDoesNotTriggerUint32Wrap(t *testing.T) {
	src := &fakeAllocationSource{}
	reader := &fakeCounterReader{}
	pfc := &fakePFCReader{}

	reg := prometheus.NewRegistry()
	reg.MustRegister(NewRDMACollector("node-1", src, true, reader, pfc))

	base := RawRDMACounters{
		TxBytes:        10_000,
		RoCERetrans:    math.MaxUint32 - 10,
		HasRoCERetrans: true,
	}
	src.set(AllocatedRDMADevice{
		PodUID:     "uid-1",
		PodName:    "pod-1",
		RDMADevice: "mlx5_0",
		Baseline:   NewBaselineFromCounters(base, nil),
	})
	// Both 64-bit txBytes and high-valued roce_adp_retrans drop -> hardware reset, not wrap.
	reader.set("mlx5_0", RawRDMACounters{
		TxBytes:        50,
		RoCERetrans:    3,
		HasRoCERetrans: true,
	})

	mfs := gatherByName(t, reg)
	assertCounter(t, mfs, "network_rdma_roce_retransmissions_total", map[string]string{"pod": "pod-1"}, 3)
}

func TestRDMACollector_SharedNICEmitsOnceWithoutPodLabels(t *testing.T) {
	src := &fakeAllocationSource{}
	reader := &fakeCounterReader{}
	pfc := &fakePFCReader{}

	reg := prometheus.NewRegistry()
	reg.MustRegister(NewRDMACollector("node-1", src, true, reader, pfc))

	base := RawRDMACounters{TxBytes: 100}
	reader.set("mlx5_0", RawRDMACounters{TxBytes: 250})
	reader.set("mlx5_1", RawRDMACounters{TxBytes: 400})

	src.set(
		// Two Pods sharing mlx5_0.
		AllocatedRDMADevice{
			PodUID: "uid-2", PodName: "pod-2", PodNamespace: "ns", WorkloadName: "job-2",
			RDMADevice: "mlx5_0", InterfaceName: "eth1", NetdevOnHost: true,
			Baseline: NewBaselineFromCounters(RawRDMACounters{TxBytes: 200}, nil),
		},
		AllocatedRDMADevice{
			PodUID: "uid-1", PodName: "pod-1", PodNamespace: "ns", WorkloadName: "job-1",
			RDMADevice: "mlx5_0", InterfaceName: "eth1", NetdevOnHost: true,
			Baseline: NewBaselineFromCounters(base, nil),
		},
		// Single Pod with Shared=true (AllowMultipleAllocations).
		AllocatedRDMADevice{
			PodUID: "uid-3", PodName: "pod-3", PodNamespace: "ns", WorkloadName: "job-3",
			RDMADevice: "mlx5_1", InterfaceName: "eth2", NetdevOnHost: true, Shared: true,
			Baseline: NewBaselineFromCounters(RawRDMACounters{TxBytes: 300}, nil),
		},
	)

	mfs := gatherByName(t, reg)
	if got := len(mfs["network_rdma_tx_bytes_total"]); got != 2 {
		t.Fatalf("expected 2 tx_bytes series (one per shared NIC), got %d", got)
	}
	assertCounter(t, mfs, "network_rdma_tx_bytes_total", map[string]string{
		"rdma_device": "mlx5_0", "pod": "", "namespace": "", "workload_name": "",
	}, 150)
	assertCounter(t, mfs, "network_rdma_tx_bytes_total", map[string]string{
		"rdma_device": "mlx5_1", "pod": "", "namespace": "", "workload_name": "",
	}, 100)
}

func TestRDMACollector_PFCRoutingAndIBOnly(t *testing.T) {
	src := &fakeAllocationSource{}
	reader := &fakeCounterReader{}
	pfc := &fakePFCReader{
		errs: map[string]error{"mlx5_2": errors.New("transient ethtool error")},
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(NewRDMACollector("node-1", src, true, reader, pfc))

	for _, dev := range []string{"mlx5_0", "mlx5_1", "mlx5_2", "mlx5_3"} {
		reader.set(dev, RawRDMACounters{TxBytes: 100})
	}
	pfc.set("mlx5_0", map[int]uint64{3: 500_000})
	pfc.set("mlx5_1", map[int]uint64{3: 250_000})

	src.set(
		// NetdevOnHost=true (e.g. IPVLAN parent PF): query host interface in host netns.
		AllocatedRDMADevice{
			PodUID: "uid-0", PodName: "pod-0", PodNetNS: "/proc/100/ns/net",
			RDMADevice: "mlx5_0", InterfaceName: "eth1", PodInterfaceName: "net1",
			NetdevOnHost: true,
		},
		// Passthrough netdev moved into Pod netns: query PodInterfaceName in PodNetNS.
		AllocatedRDMADevice{
			PodUID: "uid-1", PodName: "pod-1", PodNetNS: "/proc/200/ns/net",
			RDMADevice: "mlx5_1", InterfaceName: "eth2", PodInterfaceName: "net2",
			NetdevOnHost: false,
		},
		// Passthrough netdev before RunPodSandbox (PodNetNS == ""): query host interface on host;
		// also verifies PFC error is fail-open and sysfs metrics are still emitted.
		AllocatedRDMADevice{
			PodUID: "uid-2", PodName: "pod-2", PodNetNS: "",
			RDMADevice: "mlx5_2", InterfaceName: "eth3", PodInterfaceName: "net3",
			NetdevOnHost: false,
		},
		// IB-only device (InterfaceName == ""): must not call PFCReader.
		AllocatedRDMADevice{
			PodUID: "uid-3", PodName: "pod-3", PodNetNS: "/proc/300/ns/net",
			RDMADevice: "mlx5_3", InterfaceName: "",
		},
	)

	mfs := gatherByName(t, reg)
	if got := len(mfs["network_rdma_tx_bytes_total"]); got != 4 {
		t.Fatalf("expected 4 tx_bytes series (including fail-open mlx5_2 and IB-only mlx5_3), got %d", got)
	}
	assertCounter(t, mfs, "network_rdma_tx_bytes_total", map[string]string{
		"rdma_device": "mlx5_3", "interface_name": "", "pod": "pod-3",
	}, 0)

	wantCalls := []pfcReadCall{
		{deviceKey: "mlx5_0", ifName: "eth1", netnsPath: ""},
		{deviceKey: "mlx5_1", ifName: "net2", netnsPath: "/proc/200/ns/net"},
		{deviceKey: "mlx5_2", ifName: "eth3", netnsPath: ""},
	}
	if len(pfc.calls) != len(wantCalls) {
		t.Fatalf("PFC calls = %+v, want %+v", pfc.calls, wantCalls)
	}
	for i, want := range wantCalls {
		if pfc.calls[i] != want {
			t.Errorf("PFC call[%d] = %+v, want %+v", i, pfc.calls[i], want)
		}
	}
}

func TestRDMACollector_ExclusiveMode(t *testing.T) {
	alloc := AllocatedRDMADevice{
		PodUID:        "uid-1",
		PodName:       "pod-1",
		PodNetNS:      "/proc/1234/ns/net",
		RDMADevice:    "mlx5_0",
		InterfaceName: "eth1",
	}

	t.Run("SysfsReader skips cleanly", func(t *testing.T) {
		src := &fakeAllocationSource{}
		src.set(alloc)
		pfc := &fakePFCReader{}

		reg := prometheus.NewRegistry()
		reg.MustRegister(NewRDMACollector("node-1", src, false, NewSysfsReader(t.TempDir()), pfc))

		mfs := gatherByName(t, reg)
		if len(mfs) != 0 {
			t.Fatalf("expected no metrics in unsupported exclusive mode, got %v", mfs)
		}
		if len(pfc.calls) != 0 {
			t.Errorf("expected no PFC calls when sysfs read is skipped, got %+v", pfc.calls)
		}
	})

	t.Run("passes PodNetNS to CounterReader", func(t *testing.T) {
		src := &fakeAllocationSource{}
		src.set(alloc)
		reader := &fakeCounterReader{}
		reader.set("mlx5_0", RawRDMACounters{TxBytes: 42})
		pfc := &fakePFCReader{}

		reg := prometheus.NewRegistry()
		reg.MustRegister(NewRDMACollector("node-1", src, false, reader, pfc))

		mfs := gatherByName(t, reg)
		assertCounter(t, mfs, "network_rdma_tx_bytes_total", map[string]string{"pod": "pod-1"}, 0)
		if len(reader.calls) != 1 || reader.calls[0].netnsPath != "/proc/1234/ns/net" {
			t.Fatalf("reader calls = %+v, want netnsPath /proc/1234/ns/net", reader.calls)
		}
	})
}
