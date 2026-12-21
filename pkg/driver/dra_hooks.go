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
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/dranet/pkg/apis"
	"sigs.k8s.io/dranet/pkg/features"
	"sigs.k8s.io/dranet/pkg/filter"
	"sigs.k8s.io/dranet/pkg/inventory"
	"sigs.k8s.io/dranet/pkg/metrics"

	"github.com/Mellanox/rdmamap"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"sigs.k8s.io/dranet/internal/nlwrap"

	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

const (
	rdmaCmPath = "/dev/infiniband/rdma_cm"
)

// DRA hooks exposes Network Devices to Kubernetes, the Network devices and its attributes are
// obtained via the netdb to decouple the discovery of the interfaces with the execution.
// The exposed devices can be allocated to one or mod pods via Claim, the Claim lifecycle is
// the ones that defines the lifecycle of a device assigned to a Pod.
// The hooks NodePrepareResources and NodeUnprepareResources are needed to collect the necessary
// information so the NRI hooks can perform the configuration and attachment of Pods at runtime.

// PublishResources is the only goroutine that publishes the ResourceSlice, so
// the publications are in sequence and the last one has the latest state.
func (np *NetworkDriver) PublishResources(ctx context.Context) {
	klog.V(2).Infof("Publishing resources")
	// lastLive is the last inventory received. A request on republishCh
	// publishes it again without a new scan.
	var lastLive []resourceapi.Device
	hasLive := false
	for {
		select {
		// Wait for updates from the host-discovered (live) device inventory
		case live, ok := <-np.netdb.GetResources(ctx):
			if !ok {
				return
			}
			klog.V(3).Infof("Got %d devices from inventory: %s", len(live), formatDeviceNames(live, 15))
			lastLive, hasLive = live, true
			np.publishDevices(ctx, lastLive)
		case <-np.republishCh:
			if hasLive {
				np.publishDevices(ctx, lastLive)
			}
		case <-ctx.Done():
			klog.Error(ctx.Err(), "context canceled")
			return
		}
	}
}

// requestRepublish asks PublishResources to publish again from the last
// inventory, without a new scan. It does not block. A request that is already
// pending is sufficient, because PublishResources reads the device snapshots
// after it takes the request.
func (np *NetworkDriver) requestRepublish() {
	select {
	case np.republishCh <- struct{}{}:
	default:
	}
}

// publishDevices merges the live inventory with the snapshots of the allocated
// devices, applies the CEL filter, and gives the result to draPlugin. Only
// PublishResources calls it.
func (np *NetworkDriver) publishDevices(ctx context.Context, live []resourceapi.Device) {
	// Fetch device snapshots from BoltDB store and merge
	merged := live
	if features.DefaultFeatureGate.Enabled(features.PersistentResourceSliceAttributes) {
		snapshots := np.podConfigStore.GetAllocatedDeviceSnapshots()
		merged = mergeDevices(live, snapshots)
	}

	// Apply filtering on the merged set of devices
	filtered := filter.FilterDevices(np.celProgram, merged)

	klog.V(3).Infof("After database merging and filtering, publishing %d devices in ResourceSlice(s): %s", len(filtered), formatDeviceNames(filtered, 15))

	np.publishResourcesPrometheusMetrics(filtered)

	resources := resourceslice.DriverResources{
		Pools: map[string]resourceslice.Pool{
			np.nodeName: {Slices: []resourceslice.Slice{{Devices: filtered}}},
		},
	}
	err := np.draPlugin.PublishResources(ctx, resources)
	if err != nil {
		klog.Error(err, "unexpected error trying to publish resources")
	} else {
		lastPublishedTime.SetToCurrentTime()
	}
}

func (np *NetworkDriver) publishResourcesPrometheusMetrics(devices []resourceapi.Device) {
	rdmaCount := 0
	for _, device := range devices {
		if attr, ok := device.Attributes[apis.AttrRDMA]; ok && attr.BoolValue != nil && *attr.BoolValue {
			rdmaCount++
		}
	}
	publishedDevicesTotal.WithLabelValues("rdma").Set(float64(rdmaCount))
	publishedDevicesTotal.WithLabelValues("total").Set(float64(len(devices)))
}

func (np *NetworkDriver) PrepareResourceClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	klog.V(2).Infof("PrepareResourceClaims is called: number of claims: %d", len(claims))
	start := time.Now()
	defer func() {
		draPluginRequestsLatencySeconds.WithLabelValues(methodPrepareResourceClaims).Observe(time.Since(start).Seconds())
	}()
	result, err := np.prepareResourceClaims(ctx, claims)
	if err != nil {
		draPluginRequestsTotal.WithLabelValues(methodPrepareResourceClaims, statusFailed).Inc()
		return result, err
	}
	// identify errors and log metrics
	isError := false
	for _, res := range result {
		if res.Err != nil {
			isError = true
			break
		}
	}
	if isError {
		draPluginRequestsTotal.WithLabelValues(methodPrepareResourceClaims, statusFailed).Inc()
	} else {
		draPluginRequestsTotal.WithLabelValues(methodPrepareResourceClaims, statusSuccess).Inc()
	}
	return result, err
}

func (np *NetworkDriver) prepareResourceClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	if len(claims) == 0 {
		return nil, nil
	}
	if !np.nriConnected.Load() {
		return nil, fmt.Errorf("NRI plugin %s is not connected to container runtime", np.driverName)
	}
	result := make(map[types.UID]kubeletplugin.PrepareResult)

	for _, claim := range claims {
		klog.V(2).Infof("NodePrepareResources: Claim Request %s/%s", claim.Namespace, claim.Name)
		result[claim.UID] = np.prepareResourceClaim(ctx, claim)
	}
	return result, nil
}

// prepareResourceClaim gets all the configuration required to be applied at runtime and passes it downs to the handlers.
// This happens in the kubelet so it can be a "slow" operation, so we can execute fast in RunPodsandbox, that happens in the
// container runtime and has strong expectactions to be executed fast (default hook timeout is 2 seconds).
func (np *NetworkDriver) prepareResourceClaim(ctx context.Context, claim *resourceapi.ResourceClaim) kubeletplugin.PrepareResult {
	klog.V(2).Infof("PrepareResourceClaim Claim %s/%s", claim.Namespace, claim.Name)
	start := time.Now()
	defer func() {
		klog.V(2).Infof("PrepareResourceClaim Claim %s/%s  took %v", claim.Namespace, claim.Name, time.Since(start))
	}()
	if len(claim.Status.ReservedFor) == 0 {
		klog.Infof("no pods allocated to claim %s/%s", claim.Namespace, claim.Name)
		return kubeletplugin.PrepareResult{}
	}
	if len(claim.Status.ReservedFor) > 1 {
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("driver only supports one pod per claim, got %d", len(claim.Status.ReservedFor)),
		}
	}

	// One ResourceClaim is consumed by a single pod, regardless of whether the device is allocated in
	// exclusive or shared (e.g., ipvlan, macvlan) way, so we process the first and only consumer in ReservedFor.
	reserved := claim.Status.ReservedFor[0]
	if reserved.Resource != "pods" || reserved.APIGroup != "" {
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("driver only supports Pods, unsupported reference %#v", reserved),
		}
	}
	podUID := reserved.UID

	nlHandle, err := nlwrap.NewHandle()
	if err != nil {
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("error creating netlink handle %v", err),
		}
	}

	rulesByTable, err := getRuleInfo(nlHandle)
	if err != nil {
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("error getting rule info: %v", err),
		}
	}

	var errorList []error
	for _, result := range claim.Status.Allocation.Devices.Results {
		// A single ResourceClaim can have devices managed by distinct DRA
		// drivers. One common use case for this is device topology alignment
		// (think NIC and GPU alignment). In such cases, we should ignore the
		// devices which are not managed by our driver.
		//
		// TODO: Test running a different driver alongside DraNet in e2e. This
		//   requires an easy way to spin up a mock DRA driver.
		if result.Driver != np.driverName {
			continue
		}
		if err := np.prepareDevice(ctx, nlHandle, claim, podUID, result, rulesByTable); err != nil {
			errorList = append(errorList, err)
		}
	}

	if len(errorList) > 0 {
		joinedErr := errors.Join(errorList...)
		klog.Infof("claim %s contain errors: %v", claim.UID, joinedErr)
		np.eventRecorder.Eventf(claim, v1.EventTypeWarning, "ClaimPrepareFailed", "%v", joinedErr)
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("claim %s contain errors: %w", claim.UID, joinedErr),
		}
	}
	return kubeletplugin.PrepareResult{}
}

// prepareDevice resolves, validates, and persists the configuration of an allocated
// device for a specific pod.
// If the device configuration has already been stored for the given pod, it reuses
// the existing configuration. If an error occurs after dynamic profile has been
// allocated but before the device is committed to the store, those resources are
// automatically rolled back.
//
// TODO(#290): This function has grown too large and needs to be split apart.
func (np *NetworkDriver) prepareDevice(ctx context.Context, nlHandle nlwrap.Handle, claim *resourceapi.ResourceClaim, podUID types.UID, result resourceapi.DeviceRequestAllocationResult, rulesByTable map[int][]apis.RuleConfig) error {
	// Idempotency check: reuse the device configuration if it already exists, as a
	// second resolution would allocate new profile resources and leak the stored ones.
	if _, ok := np.podConfigStore.GetDeviceConfig(podUID, result.Device); ok {
		klog.V(4).Infof("device %s of pod %s is already prepared, reusing the stored configuration", result.Device, podUID)
		return nil
	}

	requestName := result.Request
	userConf := &apis.NetworkConfig{}
	var configErrors []error
	for _, config := range claim.Status.Allocation.Devices.Config {
		// Check there is a config associated to this device
		if config.Opaque == nil ||
			config.Opaque.Driver != np.driverName ||
			len(config.Requests) > 0 && !slices.Contains(config.Requests, requestName) {
			continue
		}
		// Check if there is a custom configuration
		conf, errs := apis.ValidateConfig(&config.Opaque.Parameters)
		if len(errs) > 0 {
			configErrors = append(configErrors, errs...)
			continue
		}
		// TODO: define a strategy for multiple configs
		if conf != nil {
			userConf = conf
			break
		}
	}
	if len(configErrors) > 0 {
		return errors.Join(configErrors...)
	}

	mergedConf, err := np.getDeviceNetworkConfig(result.Device, claim, userConf)
	if err != nil {
		return err
	}

	netconf := *mergedConf

	// deviceCommitted tracks whether the device config reached maturity and was persisted
	// to the store. If the preparation fails in the middle, the deferred function will
	// release the profile config to avoid leakage.
	deviceCommitted := false
	defer func() {
		if !deviceCommitted && netconf.Profile != "" {
			if err := np.netdb.ReleaseProfileConfig(result.Device, claim.UID, &netconf); err != nil {
				klog.Errorf("failed to release profile config for claim %v device %v: %v", claim.UID, result.Device, err)
			}
		}
	}()

	klog.V(4).Infof("PrepareResourceClaim %s/%s final Configuration %#v", claim.Namespace, claim.Name, netconf)
	// Query the local discovery database (netdb) for the card's clean attributes
	var deviceSnapshot *resourceapi.Device
	if device, ok := np.netdb.GetDevice(result.Device); ok {
		deviceSnapshot = &device
	} else {
		klog.Warningf("Failed to find device %s in inventory for claim %s", result.Device, claim.UID)
	}

	deviceCfg := DeviceConfig{
		Claim: types.NamespacedName{
			Namespace: claim.Namespace,
			Name:      claim.Name,
		},
		NetworkInterfaceConfigInPod: netconf,
		DeviceSnapshot:              deviceSnapshot,
	}

	// IB-only path: device has RDMA capability but no netdev interface.
	if np.netdb.IsIBOnlyDevice(result.Device) {
		// Reject any network-specific config fields for RDMA-only devices.
		var rdmaConfigErrors []error
		for _, config := range claim.Status.Allocation.Devices.Config {
			if config.Opaque == nil ||
				config.Opaque.Driver != np.driverName ||
				len(config.Requests) > 0 && !slices.Contains(config.Requests, requestName) {
				continue
			}
			if errs := apis.ValidateRDMAOnlyConfig(&config.Opaque.Parameters); len(errs) > 0 {
				rdmaConfigErrors = append(rdmaConfigErrors, errs...)
			}
		}
		if len(rdmaConfigErrors) > 0 {
			return errors.Join(rdmaConfigErrors...)
		}
		rdmaDevName, err := np.netdb.GetRDMADeviceName(result.Device)
		if err != nil {
			return fmt.Errorf("failed to get RDMA device name for IB-only device %s: %v", result.Device, err)
		}
		deviceCfg.RDMADevice = buildRDMAConfig(rdmaDevName)
		if features.DefaultFeatureGate.Enabled(features.RDMAMetrics) {
			np.populateRDMAMetricsMetadata(claim, podUID, "", "", &deviceCfg)
		}
		if err := np.podConfigStore.SetDeviceConfig(podUID, result.Device, deviceCfg); err != nil {
			return fmt.Errorf("failed to persist device config for pod %s device %s: %v", podUID, result.Device, err)
		}
		deviceCommitted = true
		klog.V(4).Infof("IB-only claim resources for pod %s : %#v", podUID, deviceCfg)
		return nil
	}

	ifName, err := np.netdb.GetNetInterfaceName(result.Device)
	if err != nil {
		return fmt.Errorf("failed to get network interface name for device %s: %v", result.Device, err)
	}
	// Get Network configuration and merge it
	link, err := nlHandle.LinkByName(ifName)
	if err != nil {
		return fmt.Errorf("failed to get netlink to interface %s: %v", ifName, err)
	}
	deviceCfg.NetworkInterfaceConfigInHost.Interface.Name = ifName

	if deviceCfg.NetworkInterfaceConfigInPod.Interface.Name == "" {
		// If the interface name was not explicitly overridden, use the same
		// interface name within the pod's network namespace.
		deviceCfg.NetworkInterfaceConfigInPod.Interface.Name = ifName
	}

	// For SR-IOV VFs, the requested MTU must not exceed the parent PF's MTU.
	// Otherwise the claim is rejected so the Pod fails fast instead of being
	// created with an illegal MTU configuration.
	if deviceCfg.NetworkInterfaceConfigInPod.Interface.MTU != nil && inventory.IsSriovVf(ifName) {
		pfName, err := inventory.GetPFInterfaceName(ifName)
		if err != nil {
			return fmt.Errorf("failed to determine parent PF for SR-IOV VF %s: %v", ifName, err)
		}
		pfLink, err := nlHandle.LinkByName(pfName)
		if err != nil {
			return fmt.Errorf("failed to get netlink to parent PF %s of VF %s: %v", pfName, ifName, err)
		}
		requestedMTU := int(*deviceCfg.NetworkInterfaceConfigInPod.Interface.MTU)
		if err := validateVFMTU(ifName, pfName, requestedMTU, pfLink.Attrs().MTU); err != nil {
			return err
		}
	}

	// If DHCP is requested, do a DHCP request to gather the network parameters (IPs and Routes)
	// ... but we DO NOT apply them in the root namespace
	if deviceCfg.NetworkInterfaceConfigInPod.Interface.Addressing == apis.AddressingModeDHCP {
		klog.V(2).Infof("trying to get network configuration via DHCP")
		contextCancel, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ip, routes, lease, err := getDHCP(contextCancel, ifName)
		if err != nil {
			return fmt.Errorf("fail to get configuration via DHCP for %s: %w", ifName, err)
		}
		deviceCfg.NetworkInterfaceConfigInPod.Interface.Addresses = []string{ip}
		deviceCfg.NetworkInterfaceConfigInPod.Routes = append(deviceCfg.NetworkInterfaceConfigInPod.Routes, routes...)
		if lease != nil {
			deviceCfg.NetworkInterfaceStateInPod = &NetworkInterfaceState{DHCPLease: lease}
		}
	} else if !deviceCfg.NetworkInterfaceConfigInPod.Interface.IsSubinterface() && len(deviceCfg.NetworkInterfaceConfigInPod.Interface.Addresses) == 0 {
		// For a passthrough interface with no custom addresses and no DHCP, then use the existing ones
		// get the existing IP addresses
		nlAddresses, err := nlHandle.AddrList(link, netlink.FAMILY_ALL)
		if err != nil {
			return fmt.Errorf("fail to get ip addresses for interface %s : %w", ifName, err)
		}
		for _, address := range nlAddresses {
			// Only move IP addresses with global scope because those are not host-specific, auto-configured,
			// or have limited network scope, making them unsuitable inside the container namespace.
			// Ref: https://www.ietf.org/rfc/rfc3549.txt
			if address.Scope != unix.RT_SCOPE_UNIVERSE {
				continue
			}
			deviceCfg.NetworkInterfaceConfigInPod.Interface.Addresses = append(deviceCfg.NetworkInterfaceConfigInPod.Interface.Addresses, address.IPNet.String())
		}
	}

	// Obtain the existing supported ethtool features and validate the config
	if deviceCfg.NetworkInterfaceConfigInPod.Ethtool != nil {
		client, err := newEthtoolClient(0)
		if err != nil {
			return fmt.Errorf("fail to create ethtool client %v", err)
		}
		defer client.Close()

		ifFeatures, err := client.GetFeatures(ifName)
		if err != nil {
			return fmt.Errorf("fail to get ethtool features %v", err)
		}

		// translate features to the actual kernel names
		ethtoolFeatures := map[string]bool{}
		var featureErrors []error
		for feature, value := range deviceCfg.NetworkInterfaceConfigInPod.Ethtool.Features {
			aliases := ifFeatures.Get(feature)
			if len(aliases) == 0 {
				featureErrors = append(featureErrors, fmt.Errorf("feature %s not supported by interface", feature))
				continue
			}
			for _, alias := range aliases {
				ethtoolFeatures[alias] = value
			}
		}
		if len(featureErrors) > 0 {
			return errors.Join(featureErrors...)
		}
		deviceCfg.NetworkInterfaceConfigInPod.Ethtool.Features = ethtoolFeatures
	}

	// For non-subinterface type, obtain the routes and rules associated with the interface.
	if !deviceCfg.NetworkInterfaceConfigInPod.Interface.IsSubinterface() {
		routes, tables, err := getRouteInfo(nlHandle, ifName, link)
		if err != nil {
			return err
		}
		clearStaleRouteSources(routes, deviceCfg.NetworkInterfaceConfigInPod.Interface.Addresses)
		deviceCfg.NetworkInterfaceConfigInPod.Routes = append(deviceCfg.NetworkInterfaceConfigInPod.Routes, routes...)

		// If VRF is enabled, we do not need to copy the rules from the host
		// because the VRF handles the routing table lookup.
		if deviceCfg.NetworkInterfaceConfigInPod.Interface.VRF == nil {
			for _, table := range tables.UnsortedList() {
				if rules, ok := rulesByTable[table]; ok {
					klog.V(5).Infof("Adding %d rules for table %d associated with interface %s", len(rules), table, ifName)
					deviceCfg.NetworkInterfaceConfigInPod.Rules = append(deviceCfg.NetworkInterfaceConfigInPod.Rules, rules...)
					// Avoid adding the same rule twice
					delete(rulesByTable, table)
				}
			}
		}
	}

	// Obtain the neighbors associated to the interface
	neighs, err := nlHandle.NeighList(link.Attrs().Index, netlink.FAMILY_ALL)
	if err != nil {
		klog.Infof("failed to get neighbors for interface %s: %v", ifName, err)
	}
	for _, neigh := range neighs {
		if neigh.IP == nil || neigh.HardwareAddr == nil {
			continue
		}
		// We are only interested in permanent neighbor entries
		if neigh.State != netlink.NUD_PERMANENT {
			continue
		}
		neighCfg := apis.NeighborConfig{
			Destination:  neigh.IP.String(),
			HardwareAddr: neigh.HardwareAddr.String(),
		}
		deviceCfg.NetworkInterfaceConfigInPod.Neighbors = append(deviceCfg.NetworkInterfaceConfigInPod.Neighbors, neighCfg)
	}

	// A subinterface has no host addresses to inherit, so its addresses must
	// come from the user config, a profile, or be explicitly waived via
	// Addressing: Unnumbered. Routing (including any policy based routing) is
	// owned by the user or the provider profile; the driver never synthesizes
	// routes or rules.
	if deviceCfg.NetworkInterfaceConfigInPod.Interface.IsSubinterface() {
		iface := &deviceCfg.NetworkInterfaceConfigInPod.Interface
		if len(iface.Addresses) == 0 && iface.Addressing != apis.AddressingModeUnnumbered {
			return fmt.Errorf("device %s: interface type %q resolved with no addresses; set interface.addresses, reference a profile that allocates them, or set interface.addressing: Unnumbered", result.Device, iface.Type)
		}
		if iface.Addressing == apis.AddressingModeUnnumbered {
			klog.V(2).Infof("device %s: unnumbered %s interface requested; skipping address and route configuration", result.Device, iface.Type)
		}
	}

	// Get RDMA configuration: link and char devices
	if rdmaDev, err := inventory.GetRdmaDevice(ifName); err == nil && rdmaDev != "" {
		if deviceCfg.NetworkInterfaceConfigInPod.Interface.IsSubinterface() && !np.rdmaSharedMode {
			return fmt.Errorf("device %s: interface type %q (subinterface) is not supported with exclusive RDMA mode; use shared RDMA mode", result.Device, deviceCfg.NetworkInterfaceConfigInPod.Interface.Type)
		}
		klog.V(2).Infof("RunPodSandbox processing RDMA device: %s", rdmaDev)
		deviceCfg.RDMADevice = buildRDMAConfig(rdmaDev)
		if features.DefaultFeatureGate.Enabled(features.RDMAMetrics) {
			parentIfName := resolveParentLinkName(nlHandle, link)
			np.populateRDMAMetricsMetadata(claim, podUID, ifName, parentIfName, &deviceCfg)
		}
	}

	// Remove the pinned programs before the NRI hooks since it
	// has to walk the entire bpf virtual filesystem and is slow
	// TODO: check if there is some other way to do this
	if deviceCfg.NetworkInterfaceConfigInPod.Interface.DisableEBPFPrograms != nil &&
		*deviceCfg.NetworkInterfaceConfigInPod.Interface.DisableEBPFPrograms {
		err := unpinBPFPrograms(ifName)
		if err != nil {
			klog.Infof("error unpinning ebpf programs for %s : %v", ifName, err)
		}
	}

	if err := np.podConfigStore.SetDeviceConfig(podUID, result.Device, deviceCfg); err != nil {
		return fmt.Errorf("failed to persist device config for pod %s device %s: %v", podUID, result.Device, err)
	}
	deviceCommitted = true
	klog.V(4).Infof("Claim Resources for pod %s : %#v", podUID, deviceCfg)
	return nil
}

func (np *NetworkDriver) UnprepareResourceClaims(ctx context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	klog.V(2).Infof("UnprepareResourceClaims is called: number of claims: %d", len(claims))
	start := time.Now()
	defer func() {
		draPluginRequestsLatencySeconds.WithLabelValues(methodUnprepareResourceClaims).Observe(time.Since(start).Seconds())
	}()
	result, err := np.unprepareResourceClaims(ctx, claims)
	if err != nil {
		draPluginRequestsTotal.WithLabelValues(methodUnprepareResourceClaims, statusFailed).Inc()
		return result, err
	}
	// identify errors and log metrics
	isError := false
	for _, res := range result {
		if res != nil {
			isError = true
			break
		}
	}
	if isError {
		draPluginRequestsTotal.WithLabelValues(methodUnprepareResourceClaims, statusFailed).Inc()
	} else {
		draPluginRequestsTotal.WithLabelValues(methodUnprepareResourceClaims, statusSuccess).Inc()
	}
	return result, err
}

func (np *NetworkDriver) unprepareResourceClaims(ctx context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	if len(claims) == 0 {
		return nil, nil
	}

	result := make(map[types.UID]error)
	for _, claim := range claims {
		err := np.unprepareResourceClaim(ctx, claim)
		result[claim.UID] = err
		if err != nil {
			klog.Infof("error unpreparing ressources for claim %s/%s : %v", claim.Namespace, claim.Name, err)
		}
	}

	// The claims' device snapshots are gone. When PersistentResourceSliceAttributes
	// is enabled, publish again from the last inventory so the ResourceSlice
	// drops the deleted snapshots without the delay of an inventory scan. Also
	// queue an async rescan for devices that returned without a netlink event.
	if features.DefaultFeatureGate.Enabled(features.PersistentResourceSliceAttributes) {
		np.requestRepublish()
	}
	np.netdb.RequestRescan()

	return result, nil
}

func (np *NetworkDriver) unprepareResourceClaim(_ context.Context, claim kubeletplugin.NamespacedObject) error {
	for _, podUID := range np.podConfigStore.ListPods() {
		podCfg, ok := np.podConfigStore.GetPodConfig(podUID)
		if !ok {
			continue
		}
		for deviceName, devCfg := range podCfg.DeviceConfigs {
			if devCfg.Claim.Namespace == claim.Namespace && devCfg.Claim.Name == claim.Name {
				// Give the address back: the client is one-shot, so without
				// this the server holds it for the whole valid-lifetime even
				// though nothing uses it any more.
				if state := devCfg.NetworkInterfaceStateInPod; state != nil && state.DHCPLease != nil {
					releaseCtx, cancel := context.WithTimeout(context.Background(), dhcpReleaseTimeout)
					ifName := devCfg.NetworkInterfaceConfigInHost.Interface.Name
					if err := releaseDHCP(releaseCtx, ifName, state.DHCPLease); err != nil {
						// Non-fatal: the lease expires on its own, which is the
						// behaviour without this release. Failing here would
						// instead block the pod's teardown.
						klog.Infof("failed to release DHCP lease for claim %v device %s: %v", claim.NamespacedName, deviceName, err)
					}
					cancel()
				}
				if devCfg.NetworkInterfaceConfigInPod.Profile != "" {
					if err := np.netdb.ReleaseProfileConfig(deviceName, claim.UID, &devCfg.NetworkInterfaceConfigInPod); err != nil {
						klog.Errorf("failed to release profile config for claim %v: %v", claim.NamespacedName, err)
					}
				}
			}
		}
	}

	np.podConfigStore.DeleteClaim(claim.NamespacedName)
	return nil
}

func (np *NetworkDriver) HandleError(ctx context.Context, err error, msg string) {
	// For now we just follow the advice documented in the DRAPlugin API docs.
	// See: https://pkg.go.dev/k8s.io/apimachinery/pkg/util/runtime#HandleErrorWithContext
	runtime.HandleErrorWithContext(ctx, err, msg)
}

// WatchHealthStatus implements the DRAPlugin contract, which requires this
// method as of Kubernetes 1.37:
// https://github.com/kubernetes/kubernetes/pull/139477
// DRANET disables the optional health service, so this method is not called.
// TODO: This function should be implemented as part of https://github.com/kubernetes-sigs/dranet/issues/293
func (np *NetworkDriver) WatchHealthStatus(context.Context, chan<- kubeletplugin.DeviceHealthReport) error {
	return kubeletplugin.ErrHealthNotSupported
}

func formatDeviceNames(devices []resourceapi.Device, max int) string {
	deviceNames := make([]string, len(devices))
	for i := range devices {
		deviceNames[i] = devices[i].Name
	}

	if len(deviceNames) <= max {
		return strings.Join(deviceNames, ", ")
	}

	return fmt.Sprintf("%s, and %d more", strings.Join(deviceNames[:max], ", "), len(deviceNames)-max)
}

// buildRDMAConfig populates an RDMAConfig for the given rdma device name.
// It resolves the rdma_cm and per-device character device paths to LinuxDevice entries.
func buildRDMAConfig(rdmaDevName string) RDMAConfig {
	cfg := RDMAConfig{LinkDev: rdmaDevName}
	charDevices := sets.New[string]()
	charDevices.Insert(rdmaCmPath)
	charDevices.Insert(rdmamap.GetRdmaCharDevices(rdmaDevName)...)
	for _, devpath := range charDevices.UnsortedList() {
		dev, err := GetDeviceInfo(devpath)
		if err != nil {
			klog.Infof("fail to get device info for %s : %v", devpath, err)
		} else {
			cfg.DevChars = append(cfg.DevChars, dev)
		}
	}
	return cfg
}

// validateVFMTU returns an error if the MTU requested for an SR-IOV VF exceeds
// the parent PF's MTU, which is an illegal configuration. vfName and pfName are
// only used to build a descriptive error message.
func validateVFMTU(vfName, pfName string, requestedMTU, pfMTU int) error {
	if requestedMTU > pfMTU {
		return fmt.Errorf("requested MTU %d for SR-IOV VF %s exceeds parent PF %s MTU %d",
			requestedMTU, vfName, pfName, pfMTU)
	}
	return nil
}

// getRuleInfo lists all IP rules in the host network namespace and groups them
// by the route table they are associated with. It returns a map where keys are
// table IDs and values are slices of RuleConfig. Rules associated with the
// main or local tables are ignored.
func getRuleInfo(nlHandle nlwrap.Handle) (map[int][]apis.RuleConfig, error) {
	rulesByTable := make(map[int][]apis.RuleConfig)
	rules, err := nlHandle.RuleList(netlink.FAMILY_ALL)
	if err != nil {
		return nil, fmt.Errorf("failed to get ip rules: %w", err)
	}
	for _, rule := range rules {
		ruleCfg := apis.RuleConfig{
			Priority: rule.Priority,
			Table:    rule.Table,
		}
		if rule.Src != nil {
			ruleCfg.Source = rule.Src.String()
		}
		if rule.Dst != nil {
			ruleCfg.Destination = rule.Dst.String()
		}
		// Only care about rules with route tables associated, and exclude main and local tables.
		if rule.Table > 0 && rule.Table != unix.RT_TABLE_MAIN && rule.Table != unix.RT_TABLE_LOCAL {
			klog.V(5).Infof("Found rule %s for table %d", rule.String(), rule.Table)
			rulesByTable[rule.Table] = append(rulesByTable[rule.Table], ruleCfg)
		}
	}
	return rulesByTable, nil
}

// getRouteInfo retrieves all routes associated with a given network interface.
// It filters out routes that are not suitable for pod namespaces, such as
// routes in the local table. It returns the list of suitable routes and a set
// of the route table IDs to which they belong.
func getRouteInfo(nlHandle nlwrap.Handle, ifName string, link netlink.Link) ([]apis.RouteConfig, sets.Set[int], error) {
	routes := []apis.RouteConfig{}
	tables := sets.Set[int]{}
	filter := &netlink.Route{
		LinkIndex: link.Attrs().Index,
	}
	rl, err := nlHandle.RouteListFiltered(netlink.FAMILY_ALL, filter, netlink.RT_FILTER_OIF|netlink.RT_FILTER_TABLE)
	if err != nil {
		return nil, nil, fmt.Errorf("fail to get ip routes for interface %s : %w", ifName, err)
	}
	for _, route := range rl {
		routeCfg := apis.RouteConfig{}
		// routes need a destination
		if route.Dst == nil {
			klog.V(5).Infof("Skipping route %s for interface %s because it has no destination", route.String(), ifName)
			continue
		}
		// Do not copy routes from the local table because they are specific
		// to the host and the kernel will manage the local routing
		// table within the pod's network namespace.
		if route.Table == unix.RT_TABLE_LOCAL {
			klog.V(5).Infof("Skipping route %s for interface %s because it is in the local table", route.String(), ifName)
			continue
		}
		// Discard IPv6 link-local routes, but allow IPv4 link-local.
		if route.Dst.IP.To4() == nil {
			if route.Dst.IP.IsLinkLocalUnicast() {
				klog.V(5).Infof("Skipping IPv6 link-local route %s for interface %s", route.String(), ifName)
				continue
			}
			// Discard IPv6 proto=kernel routes
			if route.Protocol == unix.RTPROT_KERNEL {
				klog.V(5).Infof("Skipping IPv6 proto=kernel route %s for interface %s", route.String(), ifName)
				continue
			}
		}
		routeCfg.Destination = route.Dst.String()
		if route.Gw != nil {
			routeCfg.Gateway = route.Gw.String()
		}
		if route.Src != nil {
			routeCfg.Source = route.Src.String()
		}
		routeCfg.Scope = uint8(route.Scope)
		routeCfg.Table = route.Table
		routes = append(routes, routeCfg)
		// Collect table IDs for rules lookup later.
		if route.Table > 0 {
			klog.V(5).Infof("Found route table %d for interface %s", route.Table, ifName)
			tables.Insert(route.Table)
		}
	}
	return routes, tables, nil
}

// clearStaleRouteSources drops the preferred source of copied host routes when
// that address is not among the addresses the interface gets in the Pod. The
// kernel rejects a route whose prefsrc is not a local address with EINVAL, and
// the Pod may get different addresses than the host had (DHCP, or addresses
// set in the claim). Without a source the kernel picks one itself.
func clearStaleRouteSources(routes []apis.RouteConfig, addresses []string) {
	podIPs := sets.New[string]()
	for _, addr := range addresses {
		if ip, _, err := net.ParseCIDR(addr); err == nil {
			podIPs.Insert(ip.String())
		}
	}
	for i := range routes {
		if routes[i].Source != "" && !podIPs.Has(routes[i].Source) {
			klog.V(4).Infof("Clearing source %s of route %s: address not assigned in the Pod", routes[i].Source, routes[i].Destination)
			routes[i].Source = ""
		}
	}
}

// getDeviceNetworkConfig merges the user configuration with the cloud provider configuration and resolves the dynamic profile.
// User configuration always takes precedence in case of conflicts.
// The merged result is defaulted and validated before it is returned.
func (np *NetworkDriver) getDeviceNetworkConfig(device string, claim *resourceapi.ResourceClaim, userConf *apis.NetworkConfig) (*apis.NetworkConfig, error) {
	cloudConf, ok := np.netdb.GetDeviceConfig(device)
	if ok && cloudConf != nil {
		klog.V(4).Infof("Found cloud provider configuration for device %s: %#v", device, cloudConf)
	}
	mergedConf := apis.MergeNetworkConfig(userConf, cloudConf)

	profileAllocated := false
	if mergedConf.Profile != "" {
		profileConf, err := np.netdb.GetProfileConfig(device, claim, mergedConf)
		if err != nil {
			return nil, fmt.Errorf("failed to get profile config: %v", err)
		}
		mergedConf = apis.MergeNetworkConfig(mergedConf, profileConf)
		profileAllocated = true
	}

	// The user configuration was already validated when the claim was parsed, but
	// the cloud provider and profile configurations are unvalidated external input
	// and some invariants only become checkable once everything is merged. Default
	// and validate the configuration that is actually going to be applied, so a bad
	// provider config fails here with a clear error instead of partially applying.
	if errs := mergedConf.Validate(); len(errs) > 0 {
		err := fmt.Errorf("merged network config for device %s is invalid: %v", device, errs)
		// The profile allocated state before validation ran. Release it now so a
		// retried Prepare does not leak it.
		if profileAllocated {
			if relErr := np.netdb.ReleaseProfileConfig(device, claim.UID, mergedConf); relErr != nil {
				err = errors.Join(err, fmt.Errorf("failed to release profile config: %w", relErr))
			}
		}
		return nil, err
	}
	return mergedConf, nil
}

// mergeDevices merges live host devices with database snapshots,
// giving precedence to live attributes and capacities where they overlap.
func mergeDevices(live, snapshot []resourceapi.Device) []resourceapi.Device {
	merged := make(map[string]resourceapi.Device)

	// 1. Initial Load from Host Scan (Live devices)
	liveAddresses := sets.New[string]()
	for _, dev := range live {
		merged[dev.Name] = dev
		for _, attr := range addressAttributes {
			for _, address := range splitAddresses(dev.Attributes[attr]) {
				liveAddresses.Insert(addressKey(address))
			}
		}
	}

	// 2. Merge database snapshots
	for _, dev := range snapshot {
		// An address that a live device publishes now belongs to that device.
		// Keeping it in a snapshot as well would publish it twice, for
		// example after a host agent moved it to another interface while
		// the snapshot's netdev was in a pod.
		dev = dropLiveAddresses(dev, liveAddresses)

		liveDev, exists := merged[dev.Name]
		if !exists {
			// Device is completely missing from host (e.g. virtual interface in pod namespace).
			// Use the snapshot as-is.
			merged[dev.Name] = dev
			continue
		}

		// Device is in both (e.g. physical device). Merge them, giving precedence to liveDev.
		merged[dev.Name] = mergeDeviceStructs(liveDev, dev)
	}

	// 3. Convert map to sorted slice
	result := make([]resourceapi.Device, 0, len(merged))
	for _, dev := range merged {
		result = append(result, dev)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

func mergeDeviceStructs(live, snap resourceapi.Device) resourceapi.Device {
	merged := *live.DeepCopy()

	// When the live scan sees the netdev, it is back in the host namespace
	// and the scan reports every attribute it has. An attribute missing from
	// the live device, such as dra.net/ipv4 on an interface without a global
	// address, is absent on the host right now, so filling it from the
	// snapshot taken at prepare time would publish stale data. Treat the
	// netdev as present only when dra.net/ifName is set to a non-empty
	// value; otherwise keep merging the snapshot.
	if attr, ok := live.Attributes[apis.AttrInterfaceName]; ok && attr.StringValue != nil && *attr.StringValue != "" {
		return merged
	}

	if merged.Attributes == nil {
		merged.Attributes = make(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute)
	}
	for k, v := range snap.Attributes {
		if _, exists := merged.Attributes[k]; !exists {
			merged.Attributes[k] = *v.DeepCopy()
		}
	}

	if merged.Capacity == nil {
		merged.Capacity = make(map[resourceapi.QualifiedName]resourceapi.DeviceCapacity)
	}
	for k, v := range snap.Capacity {
		if _, exists := merged.Capacity[k]; !exists {
			merged.Capacity[k] = *v.DeepCopy()
		}
	}

	return merged
}

// addressAttributes are the device attributes that hold comma separated
// lists of interface addresses.
var addressAttributes = []resourceapi.QualifiedName{apis.AttrIPv4, apis.AttrIPv6}

// splitAddresses returns the addresses in a comma separated address
// attribute.
func splitAddresses(attr resourceapi.DeviceAttribute) []string {
	if attr.StringValue == nil || *attr.StringValue == "" {
		return nil
	}
	return strings.Split(*attr.StringValue, ",")
}

// addressKey identifies an address by its IP, so the same IP published with
// a different prefix length still counts as the same address.
func addressKey(address string) string {
	if prefix, err := netip.ParsePrefix(address); err == nil {
		return prefix.Addr().String()
	}
	if addr, err := netip.ParseAddr(address); err == nil {
		return addr.String()
	}
	return address
}

// dropLiveAddresses returns dev without the addresses in liveAddresses. An
// address attribute left with no addresses is removed. dev is not modified.
func dropLiveAddresses(dev resourceapi.Device, liveAddresses sets.Set[string]) resourceapi.Device {
	if liveAddresses.Len() == 0 {
		return dev
	}
	var out *resourceapi.Device
	for _, attr := range addressAttributes {
		addresses := splitAddresses(dev.Attributes[attr])
		kept := make([]string, 0, len(addresses))
		for _, address := range addresses {
			if !liveAddresses.Has(addressKey(address)) {
				kept = append(kept, address)
			}
		}
		if len(kept) == len(addresses) {
			continue
		}
		if out == nil {
			out = dev.DeepCopy()
		}
		if len(kept) == 0 {
			delete(out.Attributes, attr)
		} else {
			out.Attributes[attr] = resourceapi.DeviceAttribute{StringValue: ptr.To(strings.Join(kept, ","))}
		}
	}
	if out == nil {
		return dev
	}
	return *out
}

func (np *NetworkDriver) getRDMACounterReader() metrics.CounterReader {
	if np.rdmaCounterReader != nil {
		return np.rdmaCounterReader
	}
	return metrics.NewSysfsReader(np.sysfsRoot)
}

func (np *NetworkDriver) getRDMAPFCReader() metrics.PFCReader {
	if np.rdmaPFCReader != nil {
		return np.rdmaPFCReader
	}
	return metrics.NewEthtoolPFCReader()
}

func resolveParentLinkName(nlHandle nlwrap.Handle, link netlink.Link) string {
	if link == nil || nlHandle.Handle == nil {
		return ""
	}
	parentIdx := link.Attrs().ParentIndex
	if parentIdx <= 0 {
		return ""
	}
	parentLink, err := nlHandle.LinkByIndex(parentIdx)
	if err != nil || parentLink == nil {
		return ""
	}
	return parentLink.Attrs().Name
}

func podMetaFromClaim(claim *resourceapi.ResourceClaim, podUID types.UID) *PodWorkloadMeta {
	if claim == nil {
		return nil
	}
	var podName string
	for _, ref := range claim.Status.ReservedFor {
		if ref.UID == podUID {
			podName = ref.Name
			break
		}
	}
	if podName == "" && len(claim.Status.ReservedFor) == 1 {
		podName = claim.Status.ReservedFor[0].Name
	}
	if podName == "" && claim.Namespace == "" {
		return nil
	}
	return &PodWorkloadMeta{
		PodName:      podName,
		PodNamespace: claim.Namespace,
	}
}

// populateRDMAMetricsMetadata resolves physical NIC identity and snapshots the
// initial hardware RDMA and PFC counters onto deviceCfg. All reads are strictly
// fail-open so a telemetry error never blocks Pod claim preparation, and all
// fields are persisted in the single existing SetDeviceConfig BoltDB write.
func (np *NetworkDriver) populateRDMAMetricsMetadata(
	claim *resourceapi.ResourceClaim,
	podUID types.UID,
	hostIfName string,
	parentIfName string,
	deviceCfg *DeviceConfig,
) {
	rdmaDev := deviceCfg.RDMADevice.LinkDev
	if rdmaDev == "" {
		return
	}

	deviceCfg.PodMeta = podMetaFromClaim(claim, podUID)

	var snapshotPCI string
	var shared bool
	if deviceCfg.DeviceSnapshot != nil {
		if attr, ok := deviceCfg.DeviceSnapshot.Attributes[apis.AttrPCIAddress]; ok && attr.StringValue != nil {
			snapshotPCI = *attr.StringValue
		}
		if deviceCfg.DeviceSnapshot.AllowMultipleAllocations != nil && *deviceCfg.DeviceSnapshot.AllowMultipleAllocations {
			shared = true
		}
	}

	physIf, pciAddr := metrics.ResolvePhysicalNIC(np.sysfsRoot, hostIfName, rdmaDev, parentIfName, snapshotPCI)
	// The physical netdev stays on the host for DRANET-managed subinterfaces
	// and for pre-created virtual subinterfaces (where physIf is the parent).
	netdevOnHost := deviceCfg.NetworkInterfaceConfigInPod.Interface.IsSubinterface() || (physIf != "" && physIf != hostIfName)
	deviceCfg.NICMeta = &PhysicalNICMeta{
		RDMADevice:    rdmaDev,
		InterfaceName: physIf,
		PCIAddress:    pciAddr,
		NetdevOnHost:  netdevOnHost,
		Shared:        shared,
	}

	// At PrepareResourceClaims time, neither the RDMA device nor the netdev has
	// been moved into the Pod network namespace yet, so read from the host ("").
	raw, err := np.getRDMACounterReader().ReadCounters(rdmaDev, "")
	if err != nil {
		klog.Warningf("PrepareResourceClaim: failed to snapshot RDMA baseline for pod %s device %s: %v (continuing fail-open)",
			podUID, rdmaDev, err)
		return
	}

	var pfcUs map[int]uint64
	if physIf != "" {
		pfcUs, err = np.getRDMAPFCReader().ReadPFCPauseDurationUs(rdmaDev, physIf, "")
		if err != nil {
			klog.Warningf("PrepareResourceClaim: failed to snapshot PFC baseline for pod %s interface %s (%s): %v (continuing fail-open)",
				podUID, physIf, rdmaDev, err)
		}
	}
	deviceCfg.RDMABaseline = metrics.NewBaselineFromCounters(raw, pfcUs)
}
