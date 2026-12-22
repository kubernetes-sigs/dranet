//go:build linux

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
	"testing"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/sys/unix"
)

type fakeEthtoolSession struct {
	names        []string
	values       []uint64
	countErr     error
	stringsErr   error
	valuesErr    error
	openCalls    int
	stringsCalls int
	valuesCalls  int
	lastNetNS    string
}

func (f *fakeEthtoolSession) statCount(string) (uint32, error) {
	if f.countErr != nil {
		return 0, f.countErr
	}
	return uint32(len(f.names)), nil
}

func (f *fakeEthtoolSession) statStrings(string, uint32) ([]string, error) {
	f.stringsCalls++
	if f.stringsErr != nil {
		return nil, f.stringsErr
	}
	return f.names, nil
}

func (f *fakeEthtoolSession) statValues(string, uint32) ([]uint64, error) {
	f.valuesCalls++
	if f.valuesErr != nil {
		return nil, f.valuesErr
	}
	return f.values, nil
}

func (f *fakeEthtoolSession) close() {}

func newTestPFCReader(sess *fakeEthtoolSession) *EthtoolPFCReader {
	return &EthtoolPFCReader{
		openSession: func(netnsPath string) (ethtoolStatsSession, error) {
			sess.openCalls++
			sess.lastNetNS = netnsPath
			return sess, nil
		},
		cache: make(map[string]pfcStatLayout),
	}
}

func TestParsePFCPausePriority(t *testing.T) {
	tests := []struct {
		name   string
		want   int
		wantOK bool
	}{
		{"rx_prio0_pause_duration", 0, true},
		{"rx_prio5_pause_duration", 5, true},
		{"rx_prio7_pause_duration", 7, true},
		{"rx_prio8_pause_duration", 0, false},
		{"rx_prio10_pause_duration", 0, false},
		{"tx_prio5_pause_duration", 0, false},
		{"rx_prio5_pause", 0, false},
		{"rx_prio5_pause_duration_extra", 0, false},
		{"", 0, false},
	}
	for _, tc := range tests {
		got, ok := parsePFCPausePriority(tc.name)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("parsePFCPausePriority(%q) = (%d, %v), want (%d, %v)", tc.name, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestEthtoolPFCReader_CachesLayoutAndRefreshesOnCountChange(t *testing.T) {
	sess := &fakeEthtoolSession{
		names:  []string{"rx_packets", "rx_prio5_pause_duration", "tx_prio5_pause_duration", "rx_prio7_pause_duration"},
		values: []uint64{999, 1_500_000, 777, 250_000},
	}
	reader := newTestPFCReader(sess)

	got1, err := reader.ReadPFCPauseDurationUs("mlx5_0", "gpu0rdma0", "")
	if err != nil {
		t.Fatalf("first read error: %v", err)
	}
	want1 := map[int]uint64{5: 1_500_000, 7: 250_000}
	if diff := cmp.Diff(want1, got1); diff != "" {
		t.Fatalf("first read mismatch (-want +got):\n%s", diff)
	}
	if sess.stringsCalls != 1 || sess.valuesCalls != 1 {
		t.Fatalf("calls after first read: strings=%d values=%d, want 1, 1", sess.stringsCalls, sess.valuesCalls)
	}

	// Second read reuses cached string indices without calling ETHTOOL_GSTRINGS.
	sess.values = []uint64{1000, 2_000_000, 777, 500_000}
	got2, err := reader.ReadPFCPauseDurationUs("mlx5_0", "gpu0rdma0", "")
	if err != nil {
		t.Fatalf("second read error: %v", err)
	}
	want2 := map[int]uint64{5: 2_000_000, 7: 500_000}
	if diff := cmp.Diff(want2, got2); diff != "" {
		t.Fatalf("second read mismatch (-want +got):\n%s", diff)
	}
	if sess.stringsCalls != 1 {
		t.Errorf("expected cached string layout (1 call), got %d", sess.stringsCalls)
	}

	// Simulate runtime queue-count change shifting stat indices.
	sess.names = []string{"rx_packets", "rx_queue_extra", "rx_prio5_pause_duration", "tx_prio5_pause_duration", "rx_prio7_pause_duration"}
	sess.values = []uint64{1000, 12, 3_000_000, 777, 750_000}
	got3, err := reader.ReadPFCPauseDurationUs("mlx5_0", "gpu0rdma0", "")
	if err != nil {
		t.Fatalf("third read error: %v", err)
	}
	want3 := map[int]uint64{5: 3_000_000, 7: 750_000}
	if diff := cmp.Diff(want3, got3); diff != "" {
		t.Fatalf("third read mismatch (-want +got):\n%s", diff)
	}
	if sess.stringsCalls != 2 {
		t.Errorf("expected string layout refresh (2 calls), got %d", sess.stringsCalls)
	}
}

func TestEthtoolPFCReader_SkipsEmptyIfNameAndCachesUnsupported(t *testing.T) {
	sess := &fakeEthtoolSession{
		names:  []string{"rx_packets", "tx_packets"}, // no rx_prio*_pause_duration (e.g., SR-IOV VF)
		values: []uint64{10, 20},
	}
	reader := newTestPFCReader(sess)

	// IB-only: empty ifName skips without opening a socket.
	got, err := reader.ReadPFCPauseDurationUs("mlx5_ib", "", "")
	if err != nil || got != nil || sess.openCalls != 0 {
		t.Fatalf("IB-only read = (%v, %v), openCalls=%d; want (nil, nil), 0", got, err, sess.openCalls)
	}

	// First probe on host finds no PFC stats; does not call ETHTOOL_GSTATS.
	got, err = reader.ReadPFCPauseDurationUs("mlx5_vf", "gpu0rdma0", "")
	if err != nil || got != nil {
		t.Fatalf("VF first read = (%v, %v), want (nil, nil)", got, err)
	}
	if sess.openCalls != 1 || sess.valuesCalls != 0 {
		t.Fatalf("VF first read calls: open=%d values=%d, want 1, 0", sess.openCalls, sess.valuesCalls)
	}

	// Subsequent scrape after passthrough into Pod netns hits negative cache (0 new opens).
	got, err = reader.ReadPFCPauseDurationUs("mlx5_vf", "net0", "/var/run/netns/pod-1")
	if err != nil || got != nil {
		t.Fatalf("VF cached read = (%v, %v), want (nil, nil)", got, err)
	}
	if sess.openCalls != 1 {
		t.Errorf("expected negative cache hit with 0 new socket opens, got openCalls=%d", sess.openCalls)
	}

	// EOPNOTSUPP is also cached as unsupported.
	sess.countErr = unix.EOPNOTSUPP
	got, err = reader.ReadPFCPauseDurationUs("mlx5_nosupp", "eth9", "")
	if err != nil || got != nil {
		t.Fatalf("EOPNOTSUPP read = (%v, %v), want (nil, nil)", got, err)
	}
	if _, err := reader.ReadPFCPauseDurationUs("mlx5_nosupp", "eth9", ""); err != nil {
		t.Fatalf("EOPNOTSUPP cached read error: %v", err)
	}
	if sess.openCalls != 2 {
		t.Errorf("expected EOPNOTSUPP to be cached, got openCalls=%d", sess.openCalls)
	}

	// Transient errors (e.g., ENODEV) are returned and not cached.
	sess.countErr = unix.ENODEV
	if _, err := reader.ReadPFCPauseDurationUs("mlx5_transient", "eth8", ""); !errors.Is(err, unix.ENODEV) {
		t.Fatalf("expected ENODEV, got %v", err)
	}
	if _, err := reader.ReadPFCPauseDurationUs("mlx5_transient", "eth8", ""); !errors.Is(err, unix.ENODEV) {
		t.Fatalf("expected ENODEV on retry (not cached), got %v", err)
	}
}
