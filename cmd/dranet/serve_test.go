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

package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sigs.k8s.io/dranet/pkg/metrics"
)

func healthzMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux
}

// TestStartMetricsServer_HeldPortFailsThenReleasedPortServes: while another
// listener holds the address, startup returns an error at once; after the
// port is released, startup succeeds and /healthz answers.
func TestStartMetricsServer_HeldPortFailsThenReleasedPortServes(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := held.Addr().String()
	start := time.Now()
	if ln, err := startMetricsServer(addr, healthzMux(), func(error) {}); err == nil {
		ln.Close()
		t.Fatalf("startup succeeded on %s while another listener holds it", addr)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("startup took %s to fail on a held port; it must fail at once", elapsed)
	}

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	ln, err := startMetricsServer(addr, healthzMux(), func(error) {})
	if err != nil {
		t.Fatalf("startup failed after the port was released: %v", err)
	}
	defer ln.Close()
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz returned %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

// TestStartMetricsServer_ServeErrorReachesTheCallback: when http.Serve
// returns, its error is handed to onServeError rather than dropped.
func TestStartMetricsServer_ServeErrorReachesTheCallback(t *testing.T) {
	got := make(chan error, 1)
	ln, err := startMetricsServer("127.0.0.1:0", healthzMux(), func(err error) { got <- err })
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	select {
	case err := <-got:
		if err == nil {
			t.Error("onServeError received a nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("onServeError was not called after the listener closed")
	}
}

type stubAllocationSource struct {
	allocs []metrics.AllocatedRDMADevice
}

func (s stubAllocationSource) GetAllocatedRDMADevices() []metrics.AllocatedRDMADevice {
	return s.allocs
}

type stubCounterReader struct {
	raw metrics.RawRDMACounters
}

func (s stubCounterReader) ReadCounters(string, string) (metrics.RawRDMACounters, error) {
	return s.raw, nil
}

type stubPFCReader struct {
	pfc map[int]uint64
}

func (s stubPFCReader) ReadPFCPauseDurationUs(string, string, string) (map[int]uint64, error) {
	return s.pfc, nil
}

func TestWorkloadMetricsEndpointLifecycle(t *testing.T) {
	var started atomic.Bool
	src := stubAllocationSource{
		allocs: []metrics.AllocatedRDMADevice{{
			PodUID:        "uid-1",
			PodName:       "pod-1",
			PodNamespace:  "default",
			WorkloadName:  "job-1",
			RDMADevice:    "mlx5_0",
			InterfaceName: "eth1",
			PCIAddress:    "0000:08:00.0",
			NetdevOnHost:  true,
			Baseline: metrics.NewBaselineFromCounters(
				metrics.RawRDMACounters{TxBytes: 100},
				map[int]uint64{5: 1_000_000},
			),
		}},
	}
	reader := stubCounterReader{raw: metrics.RawRDMACounters{TxBytes: 500, LinkActive: true, HasLinkState: true}}
	pfc := stubPFCReader{pfc: map[int]uint64{5: 2_500_000}}

	handler := newWorkloadMetricsHandler("node-1", src, true, reader, pfc, &started)

	// Before driver.Start completes, return 503 so scrapes do not race NRI Synchronize.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics/workload", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("before start: status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}

	// After driver.Start completes, serve isolated RDMA metrics only.
	started.Store(true)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics/workload", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("after start: status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	bodyBytes, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	body := string(bodyBytes)
	for _, want := range []string{
		"network_rdma_tx_bytes_total",
		"network_rdma_pfc_pause_duration_seconds_total",
		`pod="pod-1"`,
		`priority="5"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("response missing %q:\n%s", want, body)
		}
	}
	for _, forbidden := range []string{"go_goroutines", "dranet_driver_"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("isolated /metrics/workload leaked %q:\n%s", forbidden, body)
		}
	}
}
