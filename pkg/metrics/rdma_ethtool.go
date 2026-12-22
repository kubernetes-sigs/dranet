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
	"fmt"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

const (
	// ethSSStats and ethGStringLen match ETH_SS_STATS and ETH_GSTRING_LEN in
	// <linux/ethtool.h>. Driver-private ETH_SS_STATS counters are not exposed
	// over ethtool Generic Netlink, so they must be queried via SIOCETHTOOL.
	ethSSStats      = 1
	ethGStringLen   = 32
	maxEthtoolStats = 65536

	pfcStatPrefix = "rx_prio"
	pfcStatSuffix = "_pause_duration"
)

// PFCReader reads per-priority RX PFC pause duration counters (in microseconds)
// from a network interface's driver statistics (rx_prio<0..7>_pause_duration).
//
// deviceKey uniquely identifies the underlying RDMA NIC across network namespace
// moves (e.g., "mlx5_0") for caching whether PFC stats are exposed; when empty,
// implementations fall back to keying on (netnsPath, ifName). When ifName is
// empty (IB-only devices), implementations return (nil, nil) without querying.
type PFCReader interface {
	ReadPFCPauseDurationUs(deviceKey, ifName, netnsPath string) (map[int]uint64, error)
}

// ethtoolStatsSession wraps a single netns-bound handle for querying
// ETH_SS_STATS count, string names, and counter values.
type ethtoolStatsSession interface {
	statCount(ifName string) (uint32, error)
	statStrings(ifName string, count uint32) ([]string, error)
	statValues(ifName string, count uint32) ([]uint64, error)
	close()
}

type pfcStatLayout struct {
	nStats    uint32
	prioIndex map[int]int // priority (0..7) -> index in ETH_SS_STATS
}

// EthtoolPFCReader reads rx_prio<0..7>_pause_duration via Linux SIOCETHTOOL
// (ETHTOOL_GSSET_INFO, ETHTOOL_GSTRINGS, ETHTOOL_GSTATS).
//
// It probes capability directly from ETHTOOL_GSTRINGS rather than checking
// whether a NIC is an SR-IOV VF, because guest-assigned VFs lack a
// device/physfn symlink. Interfaces without any rx_prio*_pause_duration entry
// (or returning EOPNOTSUPP) are cached as unsupported so subsequent scrapes
// issue zero syscalls and never enter a Pod network namespace.
type EthtoolPFCReader struct {
	openSession func(netnsPath string) (ethtoolStatsSession, error)

	mu    sync.RWMutex
	cache map[string]pfcStatLayout
}

// Compile-time interface check.
var _ PFCReader = (*EthtoolPFCReader)(nil)

// NewEthtoolPFCReader creates an EthtoolPFCReader backed by Linux SIOCETHTOOL.
func NewEthtoolPFCReader() *EthtoolPFCReader {
	return &EthtoolPFCReader{
		openSession: openIoctlSession,
		cache:       make(map[string]pfcStatLayout),
	}
}

// ReadPFCPauseDurationUs returns a map of PFC priority (0..7) to cumulative RX
// pause duration in microseconds. It returns (nil, nil) when ifName is empty or
// when the interface does not expose any rx_prio<0..7>_pause_duration counter.
func (r *EthtoolPFCReader) ReadPFCPauseDurationUs(deviceKey, ifName, netnsPath string) (map[int]uint64, error) {
	if ifName == "" {
		return nil, nil
	}
	if len(ifName) >= unix.IFNAMSIZ {
		return nil, fmt.Errorf("interface name %q exceeds IFNAMSIZ-1", ifName)
	}

	key := deviceKey
	if key == "" {
		key = netnsPath + "\x00" + ifName
	}

	r.mu.RLock()
	layout, cached := r.cache[key]
	r.mu.RUnlock()
	if cached && len(layout.prioIndex) == 0 {
		return nil, nil
	}

	sess, err := r.openSession(netnsPath)
	if err != nil {
		return nil, err
	}
	defer sess.close()

	// Always verify the current stat count before ETHTOOL_GSTATS so a runtime
	// queue-count change (e.g., ethtool -L) cannot overflow the output buffer
	// or shift cached stat indices.
	count, err := sess.statCount(ifName)
	if err != nil {
		if isEthtoolUnsupported(err) {
			r.storeLayout(key, pfcStatLayout{})
			return nil, nil
		}
		return nil, err
	}
	if count == 0 {
		r.storeLayout(key, pfcStatLayout{})
		return nil, nil
	}
	if count > maxEthtoolStats {
		return nil, fmt.Errorf("ethtool stat count %d for %s exceeds limit %d", count, ifName, maxEthtoolStats)
	}

	if !cached || layout.nStats != count {
		names, err := sess.statStrings(ifName, count)
		if err != nil {
			if isEthtoolUnsupported(err) {
				r.storeLayout(key, pfcStatLayout{})
				return nil, nil
			}
			return nil, err
		}
		layout = pfcStatLayout{
			nStats:    count,
			prioIndex: extractPFCPrioIndices(names),
		}
		r.storeLayout(key, layout)
		if len(layout.prioIndex) == 0 {
			return nil, nil
		}
	}

	values, err := sess.statValues(ifName, count)
	if err != nil {
		return nil, err
	}
	out := make(map[int]uint64, len(layout.prioIndex))
	for prio, idx := range layout.prioIndex {
		if idx < len(values) {
			out[prio] = values[idx]
		}
	}
	return out, nil
}

func (r *EthtoolPFCReader) storeLayout(key string, layout pfcStatLayout) {
	r.mu.Lock()
	r.cache[key] = layout
	r.mu.Unlock()
}

func isEthtoolUnsupported(err error) bool {
	return errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTSUP)
}

func extractPFCPrioIndices(names []string) map[int]int {
	var indices map[int]int
	for i, name := range names {
		prio, ok := parsePFCPausePriority(name)
		if !ok {
			continue
		}
		if indices == nil {
			indices = make(map[int]int)
		}
		indices[prio] = i
	}
	return indices
}

// parsePFCPausePriority extracts the priority (0..7) from a stat name matching
// "rx_prio<P>_pause_duration".
func parsePFCPausePriority(name string) (int, bool) {
	if len(name) != len(pfcStatPrefix)+1+len(pfcStatSuffix) {
		return 0, false
	}
	if !strings.HasPrefix(name, pfcStatPrefix) || !strings.HasSuffix(name, pfcStatSuffix) {
		return 0, false
	}
	ch := name[len(pfcStatPrefix)]
	if ch < '0' || ch > '7' {
		return 0, false
	}
	return int(ch - '0'), true
}

// ifreqData mirrors Linux struct ifreq with ifr_data populated at offset 16.
// Keeping data as unsafe.Pointer (rather than uintptr) ensures the Go GC keeps
// the pointed-to buffer visible across the syscall.
type ifreqData struct {
	name [unix.IFNAMSIZ]byte
	data unsafe.Pointer
	_    [24 - unsafe.Sizeof(unsafe.Pointer(nil))]byte
}

// ethtoolSsetInfo mirrors struct ethtool_sset_info for a single-bit sset_mask.
type ethtoolSsetInfo struct {
	cmd      uint32
	reserved uint32
	ssetMask uint64
	data     [1]uint32
	_        uint32
}

type ioctlSession struct {
	fd int
}

func openIoctlSession(netnsPath string) (ethtoolStatsSession, error) {
	if netnsPath == "" {
		fd, err := openDatagramSocket()
		if err != nil {
			return nil, err
		}
		return &ioctlSession{fd: fd}, nil
	}

	targetNs, err := netns.GetFromPath(netnsPath)
	if err != nil {
		return nil, fmt.Errorf("open target netns %s: %w", netnsPath, err)
	}
	defer func() {
		_ = targetNs.Close()
	}()

	// In Linux, a socket stays bound to the network namespace active at
	// socket(2) creation time, so we only join targetNs to create the fd.
	type sockResult struct {
		fd  int
		err error
	}
	resCh := make(chan sockResult, 1)
	go func() {
		runtime.LockOSThread()
		unlockThread := true
		defer func() {
			if unlockThread {
				runtime.UnlockOSThread()
			}
		}()

		originalNs, err := netns.Get()
		if err != nil {
			resCh <- sockResult{err: fmt.Errorf("get current netns: %w", err)}
			return
		}
		defer func() {
			_ = originalNs.Close()
		}()

		if err := netns.Set(targetNs); err != nil {
			resCh <- sockResult{err: fmt.Errorf("join target netns %s: %w", netnsPath, err)}
			return
		}

		fd, sockErr := openDatagramSocket()
		if err := netns.Set(originalNs); err != nil {
			// Keep this thread locked so the runtime destroys it instead of
			// reusing it in the wrong network namespace.
			unlockThread = false
			if sockErr == nil {
				_ = unix.Close(fd)
			}
			resCh <- sockResult{err: errors.Join(sockErr, fmt.Errorf("restore original netns: %w", err))}
			return
		}
		resCh <- sockResult{fd: fd, err: sockErr}
	}()

	res := <-resCh
	if res.err != nil {
		return nil, res.err
	}
	return &ioctlSession{fd: res.fd}, nil
}

func openDatagramSocket() (int, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if errors.Is(err, unix.EAFNOSUPPORT) {
		fd, err = unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	}
	if err != nil {
		return -1, fmt.Errorf("open ethtool ioctl socket: %w", err)
	}
	return fd, nil
}

func (s *ioctlSession) close() {
	_ = unix.Close(s.fd)
}

func (s *ioctlSession) ioctl(ifName string, data unsafe.Pointer) error {
	var ifr ifreqData
	copy(ifr.name[:], ifName)
	ifr.data = data
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(s.fd), unix.SIOCETHTOOL, uintptr(unsafe.Pointer(&ifr)))
	runtime.KeepAlive(&ifr)
	if errno != 0 {
		return errno
	}
	return nil
}

func (s *ioctlSession) statCount(ifName string) (uint32, error) {
	info := ethtoolSsetInfo{
		cmd:      unix.ETHTOOL_GSSET_INFO,
		ssetMask: 1 << ethSSStats,
	}
	if err := s.ioctl(ifName, unsafe.Pointer(&info)); err != nil {
		return 0, fmt.Errorf("ETHTOOL_GSSET_INFO on %s: %w", ifName, err)
	}
	runtime.KeepAlive(&info)
	if info.ssetMask&(1<<ethSSStats) == 0 {
		return 0, nil
	}
	return info.data[0], nil
}

func (s *ioctlSession) statStrings(ifName string, count uint32) ([]string, error) {
	// struct ethtool_gstrings: { u32 cmd; u32 string_set; u32 len; u8 data[len*32]; }
	buf := make([]uint32, 3+int(count)*(ethGStringLen/4))
	buf[0] = unix.ETHTOOL_GSTRINGS
	buf[1] = ethSSStats
	buf[2] = count
	if err := s.ioctl(ifName, unsafe.Pointer(&buf[0])); err != nil {
		return nil, fmt.Errorf("ETHTOOL_GSTRINGS on %s: %w", ifName, err)
	}
	raw := unsafe.Slice((*byte)(unsafe.Pointer(&buf[3])), int(count)*ethGStringLen)
	names := make([]string, count)
	for i := range int(count) {
		names[i] = unix.ByteSliceToString(raw[i*ethGStringLen : (i+1)*ethGStringLen])
	}
	runtime.KeepAlive(buf)
	return names, nil
}

func (s *ioctlSession) statValues(ifName string, count uint32) ([]uint64, error) {
	// struct ethtool_stats: { u32 cmd; u32 n_stats; u64 data[n_stats]; }
	buf := make([]uint64, 1+int(count))
	hdr := (*[2]uint32)(unsafe.Pointer(&buf[0]))
	hdr[0] = unix.ETHTOOL_GSTATS
	hdr[1] = count
	if err := s.ioctl(ifName, unsafe.Pointer(&buf[0])); err != nil {
		return nil, fmt.Errorf("ETHTOOL_GSTATS on %s: %w", ifName, err)
	}
	runtime.KeepAlive(buf)
	return buf[1:], nil
}
