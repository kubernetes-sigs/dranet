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
	"fmt"
	"sync"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/dranet/pkg/apis"
	"sigs.k8s.io/dranet/pkg/metrics"
)

// PodConfig holds all the device configurations for a Pod, and can be extended
// with fields that are not specific to a single device.
type PodConfig struct {
	// DeviceConfigs maps the allocated network device names to their respective
	// configurations.
	DeviceConfigs map[string]DeviceConfig

	// LastNRIActivity timestamp is updated whenever an NRI hook processes
	// a container for this Pod. Used to track pod initialization progress.
	LastNRIActivity time.Time

	// NetNS is the path to the Pod's network namespace as observed by the
	// container runtime.
	NetNS string

	// WorkloadName is the logical higher-level workload name (e.g., JobSet,
	// LeaderWorkerSet, or Job name) extracted from Pod labels via NRI hooks.
	// Kept in-memory only and rebuilt via Synchronize() on restart.
	WorkloadName string
}

// PodWorkloadMeta stores the Pod's identifying metadata resolved at
// PrepareResourceClaims time for workload metric attribution.
type PodWorkloadMeta struct {
	PodName      string `json:"podName"`
	PodNamespace string `json:"podNamespace"`
}

// PhysicalNICMeta stores the resolved physical network interface and PCI BDF
// backing an RDMA device (for example, resolving a virtual IPVLAN child back to
// its physical parent interface and PCI address).
type PhysicalNICMeta struct {
	RDMADevice    string `json:"rdmaDevice"`
	InterfaceName string `json:"interfaceName,omitempty"`
	PCIAddress    string `json:"pciAddress,omitempty"`
	NetdevOnHost  bool   `json:"netdevOnHost,omitempty"`
	Shared        bool   `json:"shared,omitempty"`
}

// DeviceConfig holds the set of configurations to be applied for a single
// network device allocated to a Pod. This includes network interface settings,
// routes for the Pod's network namespace, and RDMA configurations.
type DeviceConfig struct {
	Claim types.NamespacedName `json:"claim"`

	// DeviceSnapshot contains the original discovered ResourceSlice Device structure,
	// which includes the device's identifying attributes and capacity.
	DeviceSnapshot *resourceapi.Device `json:"deviceSnapshot,omitempty"`

	// NetworkInterfaceConfigInHost is the config of the network interface as
	// seen in the host's network namespace BEFORE it was moved to the pod's
	// network namespace.
	NetworkInterfaceConfigInHost apis.NetworkConfig `json:"networkInterfaceConfigInHost"`

	// NetworkInterfaceConfigInPod contains all network-related configurations
	// (interface, routes, ethtool, sysctl) to be applied for this device in the
	// Pod's namespace.
	NetworkInterfaceConfigInPod apis.NetworkConfig `json:"networkInterfaceConfigInPod"`

	// NetworkInterfaceStateInPod holds runtime state the driver derived from
	// NetworkInterfaceConfigInPod at prepare time and needs back at unprepare
	// time. It is never part of the user claim schema (pkg/apis). Checkpointed
	// with the rest of the device config so a daemon restart mid-claim keeps it.
	NetworkInterfaceStateInPod *NetworkInterfaceState `json:"networkInterfaceStateInPod,omitempty"`

	// RDMADevice holds RDMA-specific configurations if the network device
	// has associated RDMA capabilities.
	RDMADevice RDMAConfig `json:"rdmaDevice,omitempty"`

	// PodMeta records the Pod's name and namespace when RDMAMetrics is enabled.
	PodMeta *PodWorkloadMeta `json:"podMeta,omitempty"`

	// NICMeta records the resolved physical NIC metadata when RDMAMetrics is enabled.
	NICMeta *PhysicalNICMeta `json:"nicMeta,omitempty"`

	// RDMABaseline holds the hardware RDMA counter snapshot taken at claim
	// preparation time when RDMAMetrics is enabled.
	RDMABaseline *metrics.RDMABaseline `json:"rdmaBaseline,omitempty"`
}

// NetworkInterfaceState is the driver-recorded runtime counterpart of an
// interface's apis.NetworkConfig: values that only exist once the config has
// been applied, so they cannot be expressed or rebuilt from the config itself.
type NetworkInterfaceState struct {
	// DHCPLease records the lease this claim took, so it can be released when
	// the claim goes away. The DHCP client is one-shot: without the release the
	// server keeps the address reserved for the whole valid-lifetime, and fast
	// claim churn can exhaust the pool long before that.
	DHCPLease *DHCPLeaseRecord `json:"dhcpLease,omitempty"`
}

// DHCPLeaseRecord is what a DHCPRELEASE has to carry, taken from the DHCPACK
// that granted the lease: the server keys the lease by the address and the
// hardware address, and the release is unicast to the server identifier
// (RFC 2131 Table 5, §4.4.4).
type DHCPLeaseRecord struct {
	// ClientIP is the address the server assigned (yiaddr of the ACK).
	ClientIP string `json:"clientIP"`

	// ClientMAC is the hardware address the lease was granted to (chaddr of
	// the ACK). It is recorded rather than read back from the interface at
	// release time, because the interface's MAC may have changed since.
	ClientMAC string `json:"clientMAC"`

	// ServerID is the server identifier from the ACK, the address the release
	// is unicast to.
	ServerID string `json:"serverID"`
}

// RDMAConfig contains parameters for setting up an RDMA device associated
// with a network interface.
type RDMAConfig struct {
	// LinkDev is the name of the RDMA link device (e.g., "mlx5_0").
	// Depending on the type of device (RoCE, IB) it may have a network device
	// associated. For IB-only devices there is no associated network interface.
	LinkDev string `json:"linkDev,omitempty"`

	// DevChars is a list of user-space RDMA character
	// devices (e.g., "/dev/infiniband/uverbs0", "/dev/infiniband/rdma_cm")
	// that should be made available to the Pod.
	DevChars []LinuxDevice `json:"devChars,omitempty"`
}

type LinuxDevice struct {
	Path     string `json:"path"`
	Type     string `json:"type"`
	Major    int64  `json:"major"`
	Minor    int64  `json:"minor"`
	FileMode uint32 `json:"fileMode"`
	UID      uint32 `json:"uid"`
	GID      uint32 `json:"gid"`
}

// Checkpointer is the persistence interface for the PodConfigStore.
// It provides durable storage so that pod device configurations survive
// daemon restarts. Following the kubelet DRA checkpoint pattern
// (pkg/kubelet/cm/dra/state), the in-memory PodConfigStore is the source
// of truth and the Checkpointer is a write-through backend.
// Note: Pod-level metadata like NetNS is not persisted (rebuilt on restart
// via Synchronize() which queries the container runtime).
type Checkpointer interface {
	// GetOrCreate returns all persisted pod device configs, or an empty map
	// if the checkpoint does not yet exist. Used at startup to restore state.
	GetOrCreate() (map[types.UID]map[string]DeviceConfig, error)
	// Store persists the device config for a single pod/device pair.
	Store(podUID types.UID, deviceName string, config DeviceConfig) error
	// DeletePod removes all persisted state for the given pod.
	DeletePod(podUID types.UID) error
	// Close releases any resources held by the checkpointer.
	Close() error
}

// PodConfigStore provides a thread-safe, centralized store for all network
// device configurations across multiple Pods. It is indexed by the Pod's UID.
// All reads are served from memory. If a Checkpointer is provided, mutations
// are written through to durable storage.
type PodConfigStore struct {
	mu           sync.RWMutex
	configs      map[types.UID]PodConfig
	checkpointer Checkpointer // nil when no persistence is configured
}

// NewPodConfigStore creates a new PodConfigStore. If dbPath is non-empty, it
// initializes a bbolt checkpoint backend at that path; otherwise the store is
// in-memory only.
func NewPodConfigStore(dbPath string) (*PodConfigStore, error) {
	var checkpointer Checkpointer
	if dbPath != "" {
		cp, err := newBoltCheckpointer(dbPath)
		if err != nil {
			return nil, fmt.Errorf("failed to open pod config database at %s: %w", dbPath, err)
		}
		checkpointer = cp
	}

	s, err := newPodConfigStoreWithCheckpointer(checkpointer)
	if err != nil {
		if checkpointer != nil {
			checkpointer.Close()
		}
		return nil, err
	}
	return s, nil
}

// newPodConfigStoreWithCheckpointer creates a PodConfigStore backed by the given
// checkpointer, useful for injecting a fake in tests. If a checkpointer is provided,
// existing device configs are loaded from the checkpoint into memory. Pod-level state
// is not persisted; NetNS is rebuilt through Synchronize() on driver startup, while
// LastNRIActivity resets to its zero value.
func newPodConfigStoreWithCheckpointer(checkpointer Checkpointer) (*PodConfigStore, error) {
	s := &PodConfigStore{
		configs:      make(map[types.UID]PodConfig),
		checkpointer: checkpointer,
	}

	if checkpointer != nil {
		saved, err := checkpointer.GetOrCreate()
		if err != nil {
			return nil, err
		}
		for podUID, devices := range saved {
			klog.Infof("PodConfigStore: loaded checkpoint for pod %s (%d devices)", podUID, len(devices))
			s.configs[podUID] = PodConfig{
				DeviceConfigs: devices,
			}
		}
	}

	return s, nil
}

// Close closes the underlying checkpointer, if any.
func (s *PodConfigStore) Close() error {
	if s.checkpointer != nil {
		return s.checkpointer.Close()
	}
	return nil
}

// UpdateLastNRIActivity updates the LastNRIActivity timestamp for a given Pod UID.
// If the PodConfig doesn't exist, it does nothing.
func (s *PodConfigStore) UpdateLastNRIActivity(podUID types.UID, timestamp time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if podConfig, ok := s.configs[podUID]; ok {
		podConfig.LastNRIActivity = timestamp
		s.configs[podUID] = podConfig
	}
}

// GetPodNRIActivities returns a map of Pod UIDs to their last NRI activity timestamp.
func (s *PodConfigStore) GetPodNRIActivities() map[types.UID]time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	activities := make(map[types.UID]time.Time, len(s.configs))
	for uid, config := range s.configs {
		activities[uid] = config.LastNRIActivity
	}
	return activities
}

// SetDeviceConfig stores the configuration for a specific device under a given Pod UID.
// If a configuration for the Pod UID or device name already exists, it will be overwritten.
// The write is persisted through the checkpointer if one is configured.
// Persistence is attempted before updating in-memory state to ensure RAM and
// disk don't diverge if the checkpoint write fails.
func (s *PodConfigStore) SetDeviceConfig(podUID types.UID, deviceName string, config DeviceConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.checkpointer != nil {
		if err := s.checkpointer.Store(podUID, deviceName, config); err != nil {
			klog.Errorf("failed to checkpoint device config for pod %s device %s: %v", podUID, deviceName, err)
			return err
		}
	}

	podConfig, ok := s.configs[podUID]
	if !ok {
		podConfig = PodConfig{
			DeviceConfigs: make(map[string]DeviceConfig),
		}
		s.configs[podUID] = podConfig
	}
	podConfig.DeviceConfigs[deviceName] = config
	return nil
}

// GetDeviceConfig retrieves the configuration for a specific device under a given Pod UID.
// It returns the Config and true if found, otherwise an empty Config and false.
func (s *PodConfigStore) GetDeviceConfig(podUID types.UID, deviceName string) (DeviceConfig, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if podConfig, ok := s.configs[podUID]; ok {
		config, found := podConfig.DeviceConfigs[deviceName]
		return config, found
	}
	return DeviceConfig{}, false
}

// DeletePod removes all configurations associated with a given Pod UID.
// Checkpoint deletion is attempted first, but the in-memory entry is removed
// regardless of checkpoint outcome. This asymmetry with SetDeviceConfig
// (which aborts on checkpoint failure) is intentional:
//   - A failed Set leaving stale RAM would silently lose config on restart (#89).
//   - A failed Delete leaving a stale checkpoint is harmless: Kubelet's DRA manager
//     is guaranteed to retry UnprepareResourceClaims (which triggers DeletePod)
//     until it succeeds, ensuring that the checkpoint is eventually cleaned up.
//
// Skipping the RAM delete would be worse — the driver would keep processing
// a pod that the runtime has already removed.
func (s *PodConfigStore) DeletePod(podUID types.UID) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.checkpointer != nil {
		if err := s.checkpointer.DeletePod(podUID); err != nil {
			klog.Errorf("failed to delete checkpoint for pod %s: %v", podUID, err)
		}
	}
	delete(s.configs, podUID)
}

// ListPods returns the UIDs of all pods in the store.
func (s *PodConfigStore) ListPods() []types.UID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	uids := make([]types.UID, 0, len(s.configs))
	for uid := range s.configs {
		uids = append(uids, uid)
	}
	return uids
}

// GetPodConfig retrieves all configurations for a given Pod UID.
// It is indexed by the Pod's UID.
func (s *PodConfigStore) GetPodConfig(podUID types.UID) (PodConfig, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	podConfig, found := s.configs[podUID]
	if !found {
		return PodConfig{}, false
	}
	// Return a copy to prevent external modification of the internal map
	configsCopy := make(map[string]DeviceConfig, len(podConfig.DeviceConfigs))
	for k, v := range podConfig.DeviceConfigs {
		configsCopy[k] = v
	}
	return PodConfig{
		DeviceConfigs:   configsCopy,
		LastNRIActivity: podConfig.LastNRIActivity,
		NetNS:           podConfig.NetNS,
		WorkloadName:    podConfig.WorkloadName,
	}, true
}

// SetPodNetNs stores the Pod's network namespace path in the pod-level config.
// This is in-memory only; pod NetNS is rebuilt from the container runtime on
// driver restart via Synchronize().
func (s *PodConfigStore) SetPodNetNs(podUID types.UID, netns string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	podCfg, ok := s.configs[podUID]
	if !ok {
		klog.Errorf("SetPodNetNs: pod UID %s not found in store; skipping NetNS update", podUID)
		return
	}
	klog.V(3).Infof("SetPodNetNs: setting NetNS for pod %s to %q", podUID, netns)
	podCfg.NetNS = netns
	s.configs[podUID] = podCfg
}

// SetPodWorkloadName stores the logical workload name for the Pod in memory.
// Like SetPodNetNs, this performs zero disk writes so NRI hooks stay fast, and
// is rebuilt from container runtime pod labels on restart via Synchronize().
func (s *PodConfigStore) SetPodWorkloadName(podUID types.UID, workloadName string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	podCfg, ok := s.configs[podUID]
	if !ok {
		return
	}
	podCfg.WorkloadName = workloadName
	s.configs[podUID] = podCfg
}

// Compile-time check that *PodConfigStore satisfies metrics.AllocationSource.
var _ metrics.AllocationSource = (*PodConfigStore)(nil)

// GetAllocatedRDMADevices returns a point-in-time snapshot of all RDMA devices
// currently allocated to Pods. It performs an in-memory copy under RLock with
// zero hardware or disk I/O.
func (s *PodConfigStore) GetAllocatedRDMADevices() []metrics.AllocatedRDMADevice {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []metrics.AllocatedRDMADevice
	for podUID, podCfg := range s.configs {
		for devName, devCfg := range podCfg.DeviceConfigs {
			rdmaDev := devCfg.RDMADevice.LinkDev
			if rdmaDev == "" && devCfg.NICMeta != nil {
				rdmaDev = devCfg.NICMeta.RDMADevice
			}
			if rdmaDev == "" {
				continue
			}

			var podName, podNamespace string
			if devCfg.PodMeta != nil {
				podName = devCfg.PodMeta.PodName
				podNamespace = devCfg.PodMeta.PodNamespace
			} else {
				podNamespace = devCfg.Claim.Namespace
			}

			ifName := devCfg.NetworkInterfaceConfigInHost.Interface.Name
			podIfName := devCfg.NetworkInterfaceConfigInPod.Interface.Name
			var pciAddr string
			var netdevOnHost, shared bool
			if devCfg.NICMeta != nil {
				if devCfg.NICMeta.InterfaceName != "" {
					ifName = devCfg.NICMeta.InterfaceName
				}
				pciAddr = devCfg.NICMeta.PCIAddress
				netdevOnHost = devCfg.NICMeta.NetdevOnHost
				shared = devCfg.NICMeta.Shared
			} else {
				netdevOnHost = devCfg.NetworkInterfaceConfigInPod.Interface.IsSubinterface()
				if devCfg.DeviceSnapshot != nil {
					if attr, ok := devCfg.DeviceSnapshot.Attributes[apis.AttrPCIAddress]; ok && attr.StringValue != nil {
						pciAddr = *attr.StringValue
					}
					if devCfg.DeviceSnapshot.AllowMultipleAllocations != nil && *devCfg.DeviceSnapshot.AllowMultipleAllocations {
						shared = true
					}
				}
			}

			out = append(out, metrics.AllocatedRDMADevice{
				PodUID:           podUID,
				PodName:          podName,
				PodNamespace:     podNamespace,
				WorkloadName:     podCfg.WorkloadName,
				PodNetNS:         podCfg.NetNS,
				DeviceName:       devName,
				RDMADevice:       rdmaDev,
				InterfaceName:    ifName,
				PodInterfaceName: podIfName,
				PCIAddress:       pciAddr,
				NetdevOnHost:     netdevOnHost,
				Shared:           shared,
				Baseline:         devCfg.RDMABaseline.Clone(),
			})
		}
	}
	return out
}

// BackfillRDMABaselineIfPresent populates PodMeta, NICMeta, and RDMABaseline
// for an existing device entry only if the Pod and device are still present in
// the store and RDMABaseline is still nil. This prevents a startup Synchronize
// backfill from resurrecting a Pod that was concurrently unprepared.
func (s *PodConfigStore) BackfillRDMABaselineIfPresent(
	podUID types.UID,
	deviceName string,
	podMeta *PodWorkloadMeta,
	nicMeta *PhysicalNICMeta,
	baseline *metrics.RDMABaseline,
) {
	s.mu.Lock()
	defer s.mu.Unlock()

	podCfg, ok := s.configs[podUID]
	if !ok {
		return
	}
	devCfg, ok := podCfg.DeviceConfigs[deviceName]
	if !ok || devCfg.RDMABaseline != nil {
		return
	}
	if podMeta != nil && devCfg.PodMeta == nil {
		devCfg.PodMeta = podMeta
	}
	if nicMeta != nil && devCfg.NICMeta == nil {
		devCfg.NICMeta = nicMeta
	}
	devCfg.RDMABaseline = baseline

	if s.checkpointer != nil {
		if err := s.checkpointer.Store(podUID, deviceName, devCfg); err != nil {
			klog.Warningf("failed to checkpoint backfilled RDMA baseline for pod %s device %s: %v", podUID, deviceName, err)
			return
		}
	}
	podCfg.DeviceConfigs[deviceName] = devCfg
}

// DeleteClaim removes all configurations and allocated IPs associated with a given
// claim and returns the list of Pod UIDs that were associated with it.
// Like DeletePod, checkpoint failures do not prevent in-memory cleanup.
// See DeletePod for rationale on this intentional asymmetry with SetDeviceConfig.
func (s *PodConfigStore) DeleteClaim(claim types.NamespacedName) []types.UID {
	s.mu.Lock()
	defer s.mu.Unlock()
	podsToDelete := []types.UID{}
	for uid, podConfig := range s.configs {
		for _, config := range podConfig.DeviceConfigs {
			if config.Claim == claim {
				podsToDelete = append(podsToDelete, uid)
				break // Found a match for this pod, no need to check other devices for the same pod
			}
		}
	}

	for _, uid := range podsToDelete {
		if s.checkpointer != nil {
			if err := s.checkpointer.DeletePod(uid); err != nil {
				klog.Errorf("failed to delete checkpoint for pod %s: %v", uid, err)
			}
		}
		delete(s.configs, uid)
	}
	return podsToDelete
}

// GetAllocatedDeviceSnapshots returns all devices currently allocated to active pods
// that have a valid device attributes snapshot stored in BoltDB.
func (s *PodConfigStore) GetAllocatedDeviceSnapshots() []resourceapi.Device {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var allocated []resourceapi.Device
	for _, podConfig := range s.configs {
		for _, config := range podConfig.DeviceConfigs {
			if config.DeviceSnapshot != nil {
				allocated = append(allocated, *config.DeviceSnapshot)
			}
		}
	}
	return allocated
}

// GetInUseSubinterfaceIPs returns all subinterface IP addresses
// that are in use, collected from the stored pod configs.
// When the node-local IPAM is initialized, this seeding ensures
// that in-use addresses will not be reallocated again.
func (s *PodConfigStore) GetInUseSubinterfaceIPs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var ips []string
	for _, podCfg := range s.configs {
		for _, devCfg := range podCfg.DeviceConfigs {
			if devCfg.NetworkInterfaceConfigInPod.Interface.IsSubinterface() {
				ips = append(ips, devCfg.NetworkInterfaceConfigInPod.Interface.Addresses...)
			}
		}
	}
	return ips
}
