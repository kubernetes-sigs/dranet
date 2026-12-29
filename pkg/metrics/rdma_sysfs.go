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
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
)

const (
	defaultSysfsRoot = "/sys"
	defaultRDMAPort  = "1"
	// rdmaWordsToBytes converts InfiniBand/RoCE port_xmit_data and port_rcv_data
	// counters from 32-bit (4-byte) words into bytes per the IBTA specification.
	rdmaWordsToBytes = 4
)

// ErrExclusiveModeUnsupported is returned when SysfsReader is asked to read
// /sys/class/infiniband from a non-host network namespace. In Linux, sysfs
// binds its network namespace tag at mount time, so setns(CLONE_NEWNET) alone
// still observes the host's /sys mount; exclusive RDMA netns mode requires a
// netns-scoped sysfs mount or NETLINK_RDMA and is deferred to a follow-up.
var ErrExclusiveModeUnsupported = errors.New("reading RDMA sysfs counters in exclusive RDMA netns mode is not yet supported")

// pciBDFRegex matches PCI Bus:Device.Function strings like "0000:08:00.0" or "08:00.0".
var pciBDFRegex = regexp.MustCompile(`^(?:[0-9a-fA-F]{4}:)?[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9a-fA-F]$`)

// RawRDMACounters holds a point-in-time hardware counter snapshot read from
// /sys/class/infiniband/<dev>/ports/1/. Byte counters are already converted
// from 4-byte words to bytes.
type RawRDMACounters struct {
	TxBytes          uint64
	RxBytes          uint64
	TxPackets        uint64
	RxPackets        uint64
	RoCERetrans      uint64
	HasRoCERetrans   bool
	RxOutOfBuffer    uint64
	HasRxOutOfBuffer bool
	LinkActive       bool
	HasLinkState     bool
}

// RDMABaseline stores the hardware counter values captured when a Pod claims an
// RDMA device. It is checkpointed alongside DeviceConfig in BoltDB so Pod
// counter deltas survive DRANET daemon restarts without resetting or jumping.
type RDMABaseline struct {
	TxBytes            uint64         `json:"txBytes"`
	RxBytes            uint64         `json:"rxBytes"`
	TxPackets          uint64         `json:"txPackets"`
	RxPackets          uint64         `json:"rxPackets"`
	RoCERetrans        uint64         `json:"roceRetrans"`
	HasRoCERetrans     bool           `json:"hasRoceRetrans,omitempty"`
	RxOutOfBuffer      uint64         `json:"rxOutOfBuffer"`
	HasRxOutOfBuffer   bool           `json:"hasRxOutOfBuffer,omitempty"`
	PFCPauseDurationUs map[int]uint64 `json:"pfcPauseDurationUs,omitempty"`
}

// Clone returns a deep copy of b, or nil if b is nil.
func (b *RDMABaseline) Clone() *RDMABaseline {
	if b == nil {
		return nil
	}
	cp := *b
	if len(b.PFCPauseDurationUs) > 0 {
		cp.PFCPauseDurationUs = maps.Clone(b.PFCPauseDurationUs)
	}
	return &cp
}

// NewBaselineFromCounters constructs a checkpointable RDMABaseline from a raw
// sysfs counter snapshot and optional per-priority PFC pause durations (in µs).
func NewBaselineFromCounters(raw RawRDMACounters, pfcUs map[int]uint64) *RDMABaseline {
	b := &RDMABaseline{
		TxBytes:          raw.TxBytes,
		RxBytes:          raw.RxBytes,
		TxPackets:        raw.TxPackets,
		RxPackets:        raw.RxPackets,
		RoCERetrans:      raw.RoCERetrans,
		HasRoCERetrans:   raw.HasRoCERetrans,
		RxOutOfBuffer:    raw.RxOutOfBuffer,
		HasRxOutOfBuffer: raw.HasRxOutOfBuffer,
	}
	if len(pfcUs) > 0 {
		b.PFCPauseDurationUs = maps.Clone(pfcUs)
	}
	return b
}

// AllocatedRDMADevice represents an RDMA device currently allocated to a Pod,
// together with its resolved physical NIC identity and baseline snapshot.
type AllocatedRDMADevice struct {
	PodUID           types.UID
	PodName          string
	PodNamespace     string
	WorkloadName     string
	PodNetNS         string
	DeviceName       string
	RDMADevice       string
	InterfaceName    string
	PodInterfaceName string
	PCIAddress       string
	// NetdevOnHost is true when the physical network interface remains in the
	// host network namespace (for example, IPVLAN/MACVLAN subinterfaces).
	NetdevOnHost bool
	Shared       bool
	Baseline     *RDMABaseline
}

// AllocationSource provides a point-in-time view of allocated RDMA devices.
type AllocationSource interface {
	GetAllocatedRDMADevices() []AllocatedRDMADevice
}

// CounterReader reads hardware RDMA sysfs counters for a given RDMA device.
// When netnsPath is empty (shared RDMA mode), implementations read from the
// host namespace; when non-empty (exclusive RDMA mode), they read from that
// network namespace.
type CounterReader interface {
	ReadCounters(rdmaDev string, netnsPath string) (RawRDMACounters, error)
}

// SysfsReader reads RDMA port counters from sysfs (<sysfsRoot>/class/infiniband).
type SysfsReader struct {
	sysfsRoot string
}

// Compile-time interface check.
var _ CounterReader = (*SysfsReader)(nil)

// NewSysfsReader creates a SysfsReader rooted at sysfsRoot (defaulting to "/sys"
// when sysfsRoot is empty).
func NewSysfsReader(sysfsRoot string) *SysfsReader {
	if sysfsRoot == "" {
		sysfsRoot = defaultSysfsRoot
	}
	return &SysfsReader{sysfsRoot: sysfsRoot}
}

// ReadCounters reads port 1 counters, optional hw_counters, and port link state
// for rdmaDev from the host sysfs. Optional counters are probed by file
// existence (missing files are skipped cleanly rather than inferring NIC/VF
// type, since guest-assigned SR-IOV VFs lack a device/physfn symlink).
func (r *SysfsReader) ReadCounters(rdmaDev string, netnsPath string) (RawRDMACounters, error) {
	if rdmaDev == "" {
		return RawRDMACounters{}, fmt.Errorf("empty RDMA device name")
	}
	if netnsPath != "" {
		return RawRDMACounters{}, fmt.Errorf("%w (device %s, netns %s)", ErrExclusiveModeUnsupported, rdmaDev, netnsPath)
	}
	return r.readFromHostSysfs(rdmaDev)
}

func (r *SysfsReader) readFromHostSysfs(rdmaDev string) (RawRDMACounters, error) {
	portDir := filepath.Join(r.sysfsRoot, "class", "infiniband", rdmaDev, "ports", defaultRDMAPort)
	if _, err := os.Stat(portDir); err != nil {
		return RawRDMACounters{}, fmt.Errorf("stat RDMA port dir %s: %w", portDir, err)
	}

	countersDir := filepath.Join(portDir, "counters")
	txWords, err := readUint64File(filepath.Join(countersDir, "port_xmit_data"))
	if err != nil {
		return RawRDMACounters{}, err
	}
	rxWords, err := readUint64File(filepath.Join(countersDir, "port_rcv_data"))
	if err != nil {
		return RawRDMACounters{}, err
	}
	txPackets, err := readUint64File(filepath.Join(countersDir, "port_xmit_packets"))
	if err != nil {
		return RawRDMACounters{}, err
	}
	rxPackets, err := readUint64File(filepath.Join(countersDir, "port_rcv_packets"))
	if err != nil {
		return RawRDMACounters{}, err
	}

	out := RawRDMACounters{
		TxBytes:   txWords * rdmaWordsToBytes,
		RxBytes:   rxWords * rdmaWordsToBytes,
		TxPackets: txPackets,
		RxPackets: rxPackets,
	}

	hwCountersDir := filepath.Join(portDir, "hw_counters")
	if v, ok, err := readOptionalUint64File(filepath.Join(hwCountersDir, "roce_adp_retrans")); err != nil {
		klog.V(4).Infof("Skipping optional hw_counter roce_adp_retrans for %s: %v", rdmaDev, err)
	} else if ok {
		out.RoCERetrans = v
		out.HasRoCERetrans = true
	}

	if v, ok, err := readOptionalUint64File(filepath.Join(hwCountersDir, "out_of_buffer")); err != nil {
		klog.V(4).Infof("Skipping optional hw_counter out_of_buffer for %s: %v", rdmaDev, err)
	} else if ok {
		out.RxOutOfBuffer = v
		out.HasRxOutOfBuffer = true
	}

	if stateRaw, err := os.ReadFile(filepath.Join(portDir, "state")); err == nil {
		stateStr := strings.TrimSpace(string(stateRaw))
		out.HasLinkState = true
		out.LinkActive = strings.HasPrefix(stateStr, "4:") || strings.EqualFold(stateStr, "ACTIVE")
	} else if !errors.Is(err, os.ErrNotExist) {
		klog.V(4).Infof("Skipping port state for %s: %v", rdmaDev, err)
	}

	return out, nil
}

func readUint64File(path string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	val, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse uint64 from %s: %w", path, err)
	}
	return val, nil
}

func readOptionalUint64File(path string) (uint64, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	val, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("parse uint64 from %s: %w", path, err)
	}
	return val, true, nil
}

// ResolvePhysicalNIC resolves the physical network interface name (e.g., "eth1"
// or "gpu0rdma0") and PCI BDF address (e.g., "0000:08:00.0") backing an
// allocated RDMA device.
//
// When DRANET allocates a pre-created virtual IPVLAN/MACVLAN child interface
// (e.g., "gpu0ipvlan0"), its DeviceSnapshot does not publish a PCI address or
// the physical parent NIC name. ResolvePhysicalNIC inspects:
//  1. Whether hostIfName itself is backed by a hardware device symlink
//     (<sysfsRoot>/class/net/<hostIfName>/device); if so, hostIfName is already
//     the physical PF or SR-IOV VF interface.
//  2. Otherwise (virtual interface), parentIfName (from netlink ParentIndex) or
//     <sysfsRoot>/class/infiniband/<rdmaDev>/device/net/*, falling back to hostIfName.
//  3. snapshotPCIAddr if present, else the resolved symlink target of
//     <sysfsRoot>/class/infiniband/<rdmaDev>/device (or the netdev's device symlink),
//     walking upward so auxiliary-bus RDMA devices also resolve to their parent PCI BDF.
//
// For IB-only devices (hostIfName == ""), physicalIfName is returned as "".
func ResolvePhysicalNIC(sysfsRoot, hostIfName, rdmaDev, parentIfName, snapshotPCIAddr string) (physicalIfName, pciAddress string) {
	if sysfsRoot == "" {
		sysfsRoot = defaultSysfsRoot
	}

	physicalIfName = resolvePhysicalIfName(sysfsRoot, hostIfName, rdmaDev, parentIfName)
	pciAddress = resolvePCIAddress(sysfsRoot, physicalIfName, rdmaDev, snapshotPCIAddr)
	return physicalIfName, pciAddress
}

func resolvePhysicalIfName(sysfsRoot, hostIfName, rdmaDev, parentIfName string) string {
	if hostIfName == "" {
		return ""
	}
	// If hostIfName has a /device symlink in sysfs, it is already a physical PF or SR-IOV VF.
	netDevLink := filepath.Join(sysfsRoot, "class", "net", hostIfName, "device")
	if _, err := os.Lstat(netDevLink); err == nil {
		return hostIfName
	}
	if parentIfName != "" {
		return parentIfName
	}
	if rdmaDev != "" {
		ibNetDir := filepath.Join(sysfsRoot, "class", "infiniband", rdmaDev, "device", "net")
		if entries, err := os.ReadDir(ibNetDir); err == nil && len(entries) > 0 {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			sort.Strings(names)
			return names[0]
		}
	}
	return hostIfName
}

func resolvePCIAddress(sysfsRoot, physicalIfName, rdmaDev, snapshotPCIAddr string) string {
	if snapshotPCIAddr != "" {
		return snapshotPCIAddr
	}
	if rdmaDev != "" {
		if bdf := pciBDFFromDeviceLink(filepath.Join(sysfsRoot, "class", "infiniband", rdmaDev, "device")); bdf != "" {
			return bdf
		}
	}
	if physicalIfName != "" {
		if bdf := pciBDFFromDeviceLink(filepath.Join(sysfsRoot, "class", "net", physicalIfName, "device")); bdf != "" {
			return bdf
		}
	}
	return ""
}

func pciBDFFromDeviceLink(deviceLink string) string {
	resolved, err := filepath.EvalSymlinks(deviceLink)
	if err != nil {
		// Fall back to os.Readlink in case intermediate directories do not exist.
		dst, linkErr := os.Readlink(deviceLink)
		if linkErr != nil {
			return ""
		}
		if filepath.IsAbs(dst) {
			resolved = filepath.Clean(dst)
		} else {
			resolved = filepath.Clean(filepath.Join(filepath.Dir(deviceLink), dst))
		}
	}
	parts := strings.Split(resolved, string(filepath.Separator))
	for i := len(parts) - 1; i >= 0; i-- {
		if pciBDFRegex.MatchString(parts[i]) {
			return parts[i]
		}
	}
	return ""
}
