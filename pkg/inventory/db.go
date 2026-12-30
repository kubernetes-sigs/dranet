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

package inventory

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"sigs.k8s.io/dranet/pkg/apis"
	"sigs.k8s.io/dranet/pkg/cloudprovider"
	"sigs.k8s.io/dranet/pkg/names"

	"github.com/Mellanox/rdmamap"
	"github.com/jaypipes/ghw"
	"github.com/vishvananda/netlink"
	"golang.org/x/time/rate"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/dranet/internal/nlwrap"
)

const (
	// defaultMinPollInterval is the default minimum interval between two
	// consecutive polls of the inventory.
	defaultMinPollInterval = 2 * time.Second
	// defaultMaxPollInterval is the default maximum interval between two
	// consecutive polls of the inventory.
	defaultMaxPollInterval = 1 * time.Minute
	// defaultPollBurst is the default number of polls that can be run in a
	// burst.
	defaultPollBurst = 5
)

var (
	// ignoredInterfaceNames is a set of network interface names that are typically
	// created by CNI plugins or are otherwise not relevant for DRA resource exposure.
	ignoredInterfaceNames = sets.New("cilium_net", "cilium_host", "docker0")

	// nonNetdevDrivers is the set of well-known kernel drivers that bind
	// to PCI network devices without creating a kernel netdev or RDMA link
	// (userspace I/O and passthrough drivers). See
	// isAllocatableNetworkDevice for why this list is used.
	nonNetdevDrivers = sets.New("vfio-pci", "uio_pci_generic", "igb_uio", "pci-stub")
)

type DB struct {
	instance cloudprovider.CloudInstance
	profProv cloudprovider.ProfileProvider

	mu sync.RWMutex
	// TODO: it is not common but may happen in edge cases that the default
	// gateway changes revisit once we have more evidence this can be a
	// potential problem or break some use cases.
	gwInterfaces sets.Set[string]
	// ipFamilies is the set of IP families used by the cluster on this node,
	// derived from the node addresses. Only the default-gateway uplinks of
	// these families are excluded from the inventory. Empty means unknown,
	// in which case the uplinks of both families are excluded.
	ipFamilies sets.Set[v1.IPFamily]
	// deviceStore is an in-memory cache of the available devices on the node.
	// It is keyed by the normalized PCI address of the device. The value is a
	// hostDevice that contains the device's attributes and node-local facts.
	// The deviceStore is periodically updated by the Run method.
	deviceStore map[string]hostDevice
	// deviceConfigStore caches cloud-provider network configuration per device.
	// This helps us avoid repeatedly querying the provider APIs. Keyed by device name.
	deviceConfigStore map[string]*apis.NetworkConfig

	rateLimiter     *rate.Limiter
	maxPollInterval time.Duration
	notifications   chan []resourceapi.Device
	rescanCh        chan struct{}
	hasDevices      bool

	// moveIBInterfaces controls whether IPoIB network interfaces are
	// associated with their PCI devices. When true (default), IPoIB interfaces
	// are treated like regular network interfaces and moved into pod namespaces.
	// When false, IPoIB interfaces are skipped and the underlying device is
	// exposed as an IB-only RDMA device.
	moveIBInterfaces bool

	// numaAttributeForm selects the representation of the standardized
	// resource.kubernetes.io/numaNode attribute. The legacy dra.net/numaNode
	// attribute remains a scalar for backwards compatibility.
	numaAttributeForm deviceattribute.AttributeForm
	// deviceAttributeMachineModifiers is used to redirect the upstream
	// topology helpers to a synthetic sysfs in unit tests.
	deviceAttributeMachineModifiers []deviceattribute.MachineModifier
}

// hostDevice is the published Device plus node-local facts the driver needs
// that are not part of the ResourceSlice. Only the embedded Device leaves
// this package.
type hostDevice struct {
	resourceapi.Device
	// parentPCIAddress identifies the underlying NIC for macvlan/ipvlan
	// topology enrichment without publishing a PCI identity on the child.
	parentPCIAddress string
	// pciClass is the PCI base class, pciBaseClassNetwork for a network
	// controller. Empty when the device is not a PCI device or ghw did not
	// report it.
	pciClass string
	// rdmaLinkLayers is the link layer of every port of the device's RDMA
	// device, in port order. Nil when the device has no RDMA device.
	rdmaLinkLayers []string
}

// publishedDevices projects hostDevices to the Devices published in the
// ResourceSlice.
func publishedDevices(devices []hostDevice) []resourceapi.Device {
	published := make([]resourceapi.Device, 0, len(devices))
	for _, device := range devices {
		published = append(published, device.Device)
	}
	return published
}

type Option func(*DB)

func WithRateLimiter(limiter *rate.Limiter) Option {
	return func(db *DB) {
		db.rateLimiter = limiter
	}
}

func WithMaxPollInterval(d time.Duration) Option {
	return func(db *DB) {
		db.maxPollInterval = d
	}
}

func WithMoveIBInterfaces(move bool) Option {
	return func(db *DB) {
		db.moveIBInterfaces = move
	}
}

// WithListNUMAAttributes publishes resource.kubernetes.io/numaNode as an
// integer list containing the physical NUMA node followed by equally local,
// same-socket NUMA nodes.
func WithListNUMAAttributes() Option {
	return func(db *DB) {
		db.numaAttributeForm = deviceattribute.ListAttribute
	}
}

func WithCloudInstance(instance cloudprovider.CloudInstance) Option {
	return func(db *DB) {
		db.instance = instance
	}
}

func WithProfileProvider(profProv cloudprovider.ProfileProvider) Option {
	return func(db *DB) {
		db.profProv = profProv
	}
}

func New(opts ...Option) *DB {
	db := &DB{

		deviceStore:       map[string]hostDevice{},
		deviceConfigStore: map[string]*apis.NetworkConfig{},
		rateLimiter:       rate.NewLimiter(rate.Every(defaultMinPollInterval), defaultPollBurst),
		notifications:     make(chan []resourceapi.Device),
		rescanCh:          make(chan struct{}, 1),
		maxPollInterval:   defaultMaxPollInterval,
		moveIBInterfaces:  true,
	}
	for _, o := range opts {
		o(db)
	}
	return db
}

// SetIPFamilies restricts the default-gateway uplink exclusion to the given IP
// families (typically the families of the node IPs), recomputes the excluded
// uplink interfaces, and queues an inventory rescan if the inventory has
// already initialized its excluded uplink set.
func (db *DB) SetIPFamilies(families sets.Set[v1.IPFamily]) {
	db.mu.Lock()
	if db.ipFamilies.Equal(families) && db.gwInterfaces != nil {
		db.mu.Unlock()
		return
	}
	wasInitialized := db.gwInterfaces != nil
	db.ipFamilies = families.Clone()
	db.gwInterfaces = getExcludedUplinkInterfaces(db.ipFamilies)
	klog.V(2).Infof("Excluded uplink interfaces and children for IP families %v: %v", sets.List(db.ipFamilies), db.gwInterfaces.UnsortedList())
	db.mu.Unlock()

	if wasInitialized {
		db.RequestRescan()
	}
}

func (db *DB) getGwInterfaces() sets.Set[string] {
	db.mu.RLock()
	gw := db.gwInterfaces
	db.mu.RUnlock()
	if gw != nil {
		return gw
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	if db.gwInterfaces == nil {
		db.gwInterfaces = getExcludedUplinkInterfaces(db.ipFamilies)
		klog.V(2).Infof("Excluded uplink interfaces and children for IP families %v: %v", sets.List(db.ipFamilies), db.gwInterfaces.UnsortedList())
	}
	return db.gwInterfaces
}

// Run discovers devices and publishes updates to the notifications channel
// until ctx is canceled. It does not close the notifications channel, so a
// caller can retry Run on the same DB without panicking on a closed channel
// or terminating consumers.
func (db *DB) Run(ctx context.Context) error {
	// Resources are published periodically or if there is a netlink notification
	// indicating a new interface was added or changed. Buffer both channels so a
	// burst of link or address events is drained below and triggers a single scan.
	const netlinkSubscribeBufSize = 64
	nlChannel := make(chan netlink.LinkUpdate, netlinkSubscribeBufSize)
	doneCh := make(chan struct{})
	defer close(doneCh)
	if err := netlink.LinkSubscribe(nlChannel, doneCh); err != nil {
		klog.Error(err, "error subscribing to netlink interfaces, only syncing periodically", "interval", db.maxPollInterval.String())
	}
	// Address changes do not produce link notifications, so without this
	// subscription an address added to or removed from an interface that is
	// already up is only reflected in the ipv4 and ipv6 attributes on the
	// next periodic poll.
	addrChannel := make(chan netlink.AddrUpdate, netlinkSubscribeBufSize)
	if err := netlink.AddrSubscribeWithOptions(addrChannel, doneCh, netlink.AddrSubscribeOptions{
		ErrorCallback: func(err error) {
			select {
			case <-doneCh:
				// Closing the socket on return makes the pending receive fail.
				return
			default:
			}
			klog.ErrorS(err, "netlink address subscription error")
		},
	}); err != nil {
		klog.ErrorS(err, "error subscribing to netlink addresses, address changes are only synced periodically", "interval", db.maxPollInterval.String())
		addrChannel = nil
	}

	_ = db.getGwInterfaces()

	rescanRequested := false
	for {
		if err := db.rateLimiter.Wait(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			klog.Error(err, "unexpected rate limited error trying to get system interfaces")
		}

		filteredDevices := db.scan()
		if len(filteredDevices) > 0 || db.hasDevices || rescanRequested {
			select {
			case db.notifications <- filteredDevices:
				db.hasDevices = len(filteredDevices) > 0
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		rescanRequested = false

		select {
		// trigger a reconcile
		case <-nlChannel:
			// drain the channel so we only sync once
			for len(nlChannel) > 0 {
				<-nlChannel
			}
		case _, ok := <-addrChannel:
			if !ok {
				// The subscription stopped after a receive error. Stop
				// selecting on the closed channel so it does not trigger a
				// scan on every iteration.
				klog.Errorf("netlink address subscription closed, address changes are only synced periodically every %s", db.maxPollInterval)
				addrChannel = nil
				break
			}
			// drain the channel so we only sync once
			for len(addrChannel) > 0 {
				<-addrChannel
			}
		case <-db.rescanCh:
			klog.V(3).Infof("Triggering inventory rescan due to manual request")
			rescanRequested = true
		case <-time.After(db.maxPollInterval):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// scan discovers the available devices on the node.
// It discovers PCI, network, and RDMA devices, adds cloud attributes,
// filters out default interfaces, and updates the device store.
func (db *DB) scan() []resourceapi.Device {
	pciInfo, err := ghw.PCI(
		ghw.WithDisableTools(),
	)
	if err != nil {
		klog.Errorf("Could not get PCI devices: %v", err)
	}

	// Phase 1: Discovery — find devices, set identity attributes only
	// (PCIAddress, RDMADevice, ifName, MAC, …).
	devices := db.discoverPCIDevices(pciInfo)
	devices = db.discoverStandaloneRDMADevices(devices)
	devices = db.discoverNetworkInterfaces(devices)

	// Phase 2: Enrichment — set derived PCI and RDMA attributes uniformly
	// for all devices, regardless of which discovery path found them.
	devices = db.addPCIAttributes(devices, pciInfo)
	devices = db.addRDMAAttributes(devices)
	devices = db.addCloudAttributes(devices)
	dropBondMemberOverLimit(devices)

	// Remove default interface.
	gwInterfaces := db.getGwInterfaces()
	filteredDevices := []hostDevice{}
	for _, device := range devices {
		ifName := device.Attributes[apis.AttrInterfaceName].StringValue
		if ifName != nil && gwInterfaces.Has(string(*ifName)) {
			klog.V(4).Infof("Ignoring interface %s from discovery since it is an uplink interface or a child of one", *ifName)
			continue
		}
		filteredDevices = append(filteredDevices, device)
	}

	sort.Slice(filteredDevices, func(i, j int) bool {
		return filteredDevices[i].Name < filteredDevices[j].Name
	})

	klog.V(4).Infof("Found %d devices", len(filteredDevices))
	db.updateDeviceStore(filteredDevices)
	return publishedDevices(filteredDevices)
}

func (db *DB) GetResources(ctx context.Context) <-chan []resourceapi.Device {
	return db.notifications
}

// RequestRescan queues a non-blocking rescan of the inventory. If a rescan is
// already pending the call is a no-op. This is used when RDMA devices may have
// returned to the host namespace via kernel namespace cleanup rather than an
// explicit move, so there is no NEWLINK event to trigger the normal path.
func (db *DB) RequestRescan() {
	select {
	case db.rescanCh <- struct{}{}:
	default:
	}
}

func (db *DB) discoverPCIDevices(pciInfo *ghw.PCIInfo) []hostDevice {
	devices := []hostDevice{}

	if pciInfo == nil {
		return devices
	}

	for _, pciDev := range pciInfo.Devices {
		if !isNetworkDevice(pciDev) {
			continue
		}
		if !isAllocatableNetworkDevice(pciDev) {
			klog.Warningf("PCI network device %s is bound to driver %q which does not provide a netdev; not publishing it", pciDev.Address, pciDev.Driver)
			continue
		}
		device := hostDevice{Device: resourceapi.Device{
			Name:       names.NormalizePCIAddress(pciDev.Address),
			Attributes: make(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute),
			Capacity:   make(map[resourceapi.QualifiedName]resourceapi.DeviceCapacity),
		}}
		device.Attributes[apis.AttrPCIAddress] = resourceapi.DeviceAttribute{StringValue: &pciDev.Address}
		devices = append(devices, device)
	}
	return devices
}

// discoveryNetworkInterfaces updates the devices based on information retried
// from network interfaces. For each network interface, the two possible
// outcomes are:
//   - If the network interface is associated with some parent PCI device, the
//     existing PCI device is modified with additional attributes related to the
//     network interface.
//   - For Network interfaces which are not associated with a PCI Device (like
//     virtual interfaces), they are added as their own device.
func (db *DB) discoverNetworkInterfaces(pciDevices []hostDevice) []hostDevice {
	links, err := nlwrap.LinkList()
	if err != nil {
		klog.Errorf("Could not list network interfaces: %v", err)
		return pciDevices
	}

	pciDeviceMap := make(map[string]*hostDevice)
	for i := range pciDevices {
		pciDeviceMap[pciDevices[i].Name] = &pciDevices[i]
	}

	linksByIndex := make(map[int]netlink.Link, len(links))
	for _, link := range links {
		linksByIndex[link.Attrs().Index] = link
	}

	otherDevices := []hostDevice{}
	// Several netdevs can share a PCI function (a PF in switchdev mode and its
	// VF representors), so bond membership is set once all of them are known.
	pciLinks := make(map[string][]netlink.Link)

	for _, link := range links {
		ifName := link.Attrs().Name
		if ignoredInterfaceNames.Has(ifName) {
			klog.V(4).Infof("Network Interface %s is in the list of ignored interfaces, excluding it from discovery", ifName)
			continue
		}

		// skip loopback interfaces
		if link.Attrs().Flags&net.FlagLoopback != 0 {
			klog.V(4).Infof("Network Interface %s is a loopback interface, excluding it from discovery", ifName)
			continue
		}

		// When moveIBInterfaces is false, skip IPoIB interfaces.
		// The underlying PCI device will be discovered as an IB-only RDMA
		// device (no netdev) via addRDMAAttributes. Associating the IPoIB
		// netdev with the PCI device would mask the IB-only nature of the
		// device and prevent correct RDMA char device injection into pods.
		// When moveIBInterfaces is true (default), IPoIB interfaces
		// are associated with their PCI device so they can be moved into pod namespace.
		if link.Type() == "ipoib" && !db.moveIBInterfaces {
			klog.V(4).Infof("Network Interface %s is IPoIB, skipping netdev association (will be discovered as IB-only RDMA device)", ifName)
			continue
		}

		pciAddr, err := pciAddressForNetInterface(ifName)
		if err == nil {
			// It's a PCI device.

			normalizedAddress := names.NormalizePCIAddress(pciAddr.String())
			var exists bool
			device, exists := pciDeviceMap[normalizedAddress]
			if !exists {
				// We don't expect this to happen.
				klog.Errorf("Network interface %s has PCI address %q, but it was not found in initial PCI scan.", ifName, pciAddr)
				continue
			}
			addLinkAttributes(&device.Device, link)
			pciLinks[normalizedAddress] = append(pciLinks[normalizedAddress], link)
		} else {
			// Not a PCI device.

			if !isVirtual(ifName, sysnetPath) {
				// If we failed to identify the PCI address of the network
				// interface and the network interface is also not a virtual
				// device, use a best-effort strategy where the network
				// interface is assumed to be virtual.
				klog.Warningf("PCI address not found for non-virtual interface %s, proceeding as if it were virtual. Error: %v", ifName, err)
			}
			newDevice := &resourceapi.Device{
				Name:       names.NormalizeInterfaceName(ifName),
				Attributes: make(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute),
			}
			addLinkAttributes(newDevice, link)
			addBondMemberAttribute(newDevice, []netlink.Link{link}, linksByIndex)
			otherDevices = append(otherDevices, hostDevice{
				Device:           *newDevice,
				parentPCIAddress: resolveParentPCIAddress(link, linksByIndex, pciAddressForNetInterface),
			})
		}
	}

	for address, functionLinks := range pciLinks {
		addBondMemberAttribute(&pciDeviceMap[address].Device, functionLinks, linksByIndex)
	}

	return append(pciDevices, otherDevices...)
}

// joinWithinLimit joins values with commas, stopping before any value that
// would push the result past maxBytes. It returns the (possibly truncated)
// joined string and the number of values that were included.
func joinWithinLimit(values []string, maxBytes int) (string, int) {
	if len(values) == 0 {
		return "", 0
	}

	var builder strings.Builder
	kept := 0

	for i, value := range values {
		addedLength := len(value)
		if i > 0 {
			addedLength++ // comma separator
		}

		if builder.Len()+addedLength > maxBytes {
			break
		}

		if i > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(value)
		kept++
	}

	return builder.String(), kept
}

// truncateAttributeValue cuts value to DRA's per-attribute string limit
// (resourceapi.DeviceAttributeMaxValueLength). A longer value makes the API
// server reject the whole ResourceSlice, so no device of the node would be
// published. The cut is made on a UTF-8 rune boundary.
func truncateAttributeValue(attr resourceapi.QualifiedName, ifName, value string) string {
	if len(value) <= resourceapi.DeviceAttributeMaxValueLength {
		return value
	}
	end := resourceapi.DeviceAttributeMaxValueLength
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	klog.V(4).Infof("Truncated %s attribute on %s from %d to %d bytes to stay within DRA's %d-byte limit",
		attr, ifName, len(value), end, resourceapi.DeviceAttributeMaxValueLength)
	return value[:end]
}

// joinAttributeValues sorts names and joins them with commas, keeping only
// the names that fit within DRA's per-attribute string limit. Sorting makes
// both the published value and the truncation deterministic: the names come
// from sets, and a value that changes order between scans would republish
// the ResourceSlice for no reason.
func joinAttributeValues(attr resourceapi.QualifiedName, ifName string, names []string) string {
	sorted := slices.Clone(names)
	sort.Strings(sorted)
	joined, kept := joinWithinLimit(sorted, resourceapi.DeviceAttributeMaxValueLength)
	if kept < len(sorted) {
		klog.V(4).Infof("Truncated %s attribute on %s: kept %d of %d names to stay within DRA's %d-byte limit",
			attr, ifName, kept, len(sorted), resourceapi.DeviceAttributeMaxValueLength)
	}
	return joined
}

func addBondMemberAttribute(device *resourceapi.Device, links []netlink.Link, linksByIndex map[int]netlink.Link) {
	member, known := bondMembership(links, linksByIndex)
	if !known {
		delete(device.Attributes, apis.AttrBondMember)
		return
	}
	device.Attributes[apis.AttrBondMember] = resourceapi.DeviceAttribute{BoolValue: ptr.To(member)}
}

// dropBondMemberOverLimit removes the bond membership of a device that exceeds
// the DRA limit of attributes and capacities per device. The API server rejects
// the whole ResourceSlice for one such device, while a selector that requires
// the attribute to be present only skips a device without it.
func dropBondMemberOverLimit(devices []hostDevice) {
	for i := range devices {
		device := &devices[i].Device
		if _, ok := device.Attributes[apis.AttrBondMember]; !ok {
			continue
		}
		count := len(device.Attributes) + len(device.Capacity)
		if count <= resourceapi.ResourceSliceMaxAttributesAndCapacitiesPerDevice {
			continue
		}
		klog.Warningf("Not publishing %s on device %s: %d attributes and capacities exceed the DRA limit of %d",
			apis.AttrBondMember, device.Name, count, resourceapi.ResourceSliceMaxAttributesAndCapacitiesPerDevice)
		delete(device.Attributes, apis.AttrBondMember)
	}
}

func addLinkAttributes(device *resourceapi.Device, link netlink.Link) {
	ifName := link.Attrs().Name
	device.Attributes[apis.AttrInterfaceName] = resourceapi.DeviceAttribute{StringValue: &ifName}
	device.Attributes[apis.AttrMac] = resourceapi.DeviceAttribute{StringValue: ptr.To(link.Attrs().HardwareAddr.String())}
	device.Attributes[apis.AttrMTU] = resourceapi.DeviceAttribute{IntValue: ptr.To(int64(link.Attrs().MTU))}
	device.Attributes[apis.AttrEncapsulation] = resourceapi.DeviceAttribute{StringValue: ptr.To(link.Attrs().EncapType)}
	// The kernel accepts an interface alias of up to 255 bytes (IFALIASZ),
	// far more than DRA allows in a single attribute value.
	device.Attributes[apis.AttrAlias] = resourceapi.DeviceAttribute{StringValue: ptr.To(truncateAttributeValue(apis.AttrAlias, ifName, link.Attrs().Alias))}
	device.Attributes[apis.AttrState] = resourceapi.DeviceAttribute{StringValue: ptr.To(link.Attrs().OperState.String())}
	device.Attributes[apis.AttrType] = resourceapi.DeviceAttribute{StringValue: ptr.To(link.Type())}

	v4 := sets.Set[string]{}
	v6 := sets.Set[string]{}
	if ips, err := nlwrap.AddrList(link, netlink.FAMILY_ALL); err == nil && len(ips) > 0 {
		for _, address := range ips {
			if !address.IP.IsGlobalUnicast() {
				continue
			}

			if address.IP.To4() == nil && address.IP.To16() != nil {
				v6.Insert(address.IPNet.String())
			} else if address.IP.To4() != nil {
				v4.Insert(address.IPNet.String())
			}
		}
		// DRA enforces a per-attribute string limit (see
		// resourceapi.DeviceAttributeMaxValueLength). Interfaces like the
		// kube-proxy IPVS dummy (kube-ipvs0) accumulate every cluster
		// ServiceIP and would overflow this limit, causing the whole slice to
		// be rejected. Build the attribute incrementally and stop once the
		// next address would push us past the cap. Until List-typed device
		// attributes land (kubernetes/enhancements#5491) this prefix is the
		// best we can publish; sort first so the truncation is deterministic.
		if v4.Len() > 0 {
			ips := v4.UnsortedList()
			sort.Strings(ips)
			joined, kept := joinWithinLimit(ips, resourceapi.DeviceAttributeMaxValueLength)
			if joined != "" {
				device.Attributes[apis.AttrIPv4] = resourceapi.DeviceAttribute{StringValue: ptr.To(joined)}
			}
			if kept < len(ips) {
				klog.V(4).Infof("Truncated %s attribute on %s: kept %d of %d addresses to stay within DRA's %d-byte limit",
					apis.AttrIPv4, ifName, kept, len(ips), resourceapi.DeviceAttributeMaxValueLength)
			}
		}
		if v6.Len() > 0 {
			ips := v6.UnsortedList()
			sort.Strings(ips)
			joined, kept := joinWithinLimit(ips, resourceapi.DeviceAttributeMaxValueLength)
			if joined != "" {
				device.Attributes[apis.AttrIPv6] = resourceapi.DeviceAttribute{StringValue: ptr.To(joined)}
			}
			if kept < len(ips) {
				klog.V(4).Infof("Truncated %s attribute on %s: kept %d of %d addresses to stay within DRA's %d-byte limit",
					apis.AttrIPv6, ifName, kept, len(ips), resourceapi.DeviceAttributeMaxValueLength)
			}
		}
	}

	isEbpf := false
	filterNames, ok := getTcFilters(link)
	if ok {
		isEbpf = true
		if joined := joinAttributeValues(apis.AttrTCFilterNames, ifName, filterNames); joined != "" {
			device.Attributes[apis.AttrTCFilterNames] = resourceapi.DeviceAttribute{StringValue: ptr.To(joined)}
		}
	}

	programNames, ok := getTcxFilters(link)
	if ok {
		isEbpf = true
		if joined := joinAttributeValues(apis.AttrTCXProgramNames, ifName, programNames); joined != "" {
			device.Attributes[apis.AttrTCXProgramNames] = resourceapi.DeviceAttribute{StringValue: ptr.To(joined)}
		}
	}
	device.Attributes[apis.AttrEBPF] = resourceapi.DeviceAttribute{BoolValue: &isEbpf}

	isSRIOV := sriovTotalVFs(ifName) > 0
	device.Attributes[apis.AttrSRIOV] = resourceapi.DeviceAttribute{BoolValue: &isSRIOV}
	if isSRIOV {
		vfs := int64(sriovNumVFs(ifName))
		device.Attributes[apis.AttrSRIOVVfs] = resourceapi.DeviceAttribute{IntValue: &vfs}
	}

	isSriovVirtualFunction := isSriovVf(ifName, sysnetPath)
	if isSriovVirtualFunction {
		device.Attributes[apis.AttrIsSriovVf] = resourceapi.DeviceAttribute{BoolValue: &isSriovVirtualFunction}
	}

	if isVirtual(ifName, sysnetPath) {
		device.Attributes[apis.AttrVirtual] = resourceapi.DeviceAttribute{BoolValue: ptr.To(true)}
	} else {
		device.Attributes[apis.AttrVirtual] = resourceapi.DeviceAttribute{BoolValue: ptr.To(false)}
	}
}

func (db *DB) addRDMAAttributes(devices []hostDevice) []hostDevice {
	for i := range devices {
		isRDMA := false
		if ifName := devices[i].Attributes[apis.AttrInterfaceName].StringValue; ifName != nil && *ifName != "" {
			// Netdev-linked device (RoCE or IPoIB): if AttrRDMADevice was already
			// set, trust it; otherwise resolve and publish the kernel RDMA link name.
			if rdmaDevAttr, ok := devices[i].Attributes[apis.AttrRDMADevice]; ok && rdmaDevAttr.StringValue != nil && *rdmaDevAttr.StringValue != "" {
				isRDMA = true
			} else if rdmaDevName, err := GetRdmaDevice(*ifName); err == nil && rdmaDevName != "" {
				isRDMA = true
				devices[i].Attributes[apis.AttrRDMADevice] = resourceapi.DeviceAttribute{StringValue: ptr.To(rdmaDevName)}
			}
		} else if pciAddr := devices[i].Attributes[apis.AttrPCIAddress].StringValue; pciAddr != nil && *pciAddr != "" {
			// IB-only device: has RDMA capability but no netdev interface.
			// If AttrRDMADevice was already set (e.g., by discoverStandaloneRDMADevices),
			// trust it directly; otherwise look it up via rdmamap.
			if rdmaDevAttr, ok := devices[i].Attributes[apis.AttrRDMADevice]; ok && rdmaDevAttr.StringValue != nil && *rdmaDevAttr.StringValue != "" {
				isRDMA = true
			} else {
				rdmaDevices := rdmamap.GetRdmaDevicesForPcidev(*pciAddr)
				isRDMA = len(rdmaDevices) != 0
				if isRDMA {
					rdmaDevName := rdmaDevices[0]
					devices[i].Attributes[apis.AttrRDMADevice] = resourceapi.DeviceAttribute{StringValue: &rdmaDevName}
				}
			}
		}
		devices[i].Attributes[apis.AttrRDMA] = resourceapi.DeviceAttribute{BoolValue: &isRDMA}
		if isRDMA {
			devices[i].rdmaLinkLayers = rdmaPortLinkLayers(sysInfinibandPath, *devices[i].Attributes[apis.AttrRDMADevice].StringValue)
		}
	}
	return devices
}

func (db *DB) addCloudAttributes(devices []hostDevice) []hostDevice {
	for i := range devices {
		device := &devices[i]
		maps.Copy(device.Attributes, db.getProviderAttributes(&device.Device, db.instance))
	}
	return devices
}

// getDeviceIdentifiers extracts provider identifiers from device attributes.
func getDeviceIdentifiers(device *resourceapi.Device) cloudprovider.DeviceIdentifiers {
	id := cloudprovider.DeviceIdentifiers{}
	if device == nil {
		return id
	}
	if ifaceNameAttr, ok := device.Attributes[apis.AttrInterfaceName]; ok && ifaceNameAttr.StringValue != nil {
		id.Name = *ifaceNameAttr.StringValue
	}
	if macAttr, ok := device.Attributes[apis.AttrMac]; ok && macAttr.StringValue != nil {
		id.MAC = *macAttr.StringValue
	}
	if pciAttr, ok := device.Attributes[apis.AttrPCIAddress]; ok && pciAttr.StringValue != nil {
		id.PCIAddress = *pciAttr.StringValue
	}
	return id
}

func (db *DB) getProviderAttributes(device *resourceapi.Device, instance cloudprovider.CloudInstance) map[resourceapi.QualifiedName]resourceapi.DeviceAttribute {
	if instance == nil {
		klog.Warningf("instance metadata is nil, cannot get provider attributes.")
		return nil
	}

	if device == nil {
		klog.Warningf("device is nil, cannot get provider attributes.")
		return nil
	}

	id := getDeviceIdentifiers(device)
	if id.Name == "" && id.MAC == "" && id.PCIAddress == "" {
		klog.Warningf("device %s has no identifiers, cannot get provider attributes.", device.Name)
		return nil
	}

	return instance.GetDeviceAttributes(id)
}

func (db *DB) updateDeviceStore(devices []hostDevice) {
	deviceStore := map[string]hostDevice{}
	deviceConfigStore := map[string]*apis.NetworkConfig{}

	for _, device := range devices {
		deviceStore[device.Name] = device

		// Cache the configuration if the provider returns one.
		if db.instance != nil {
			id := getDeviceIdentifiers(&device.Device)

			if conf := db.instance.GetDeviceConfig(id); conf != nil {
				// A provider-advertised profile is only honored when a profile
				// provider is wired (e.g. --profile-provider=cloud); drop it
				// otherwise so claims don't fail resolving it. A user-specified
				// profile is still a hard requirement.
				if conf.Profile != "" && db.getProfileProvider() == nil {
					confCopy := *conf
					confCopy.Profile = ""
					conf = &confCopy
				}
				deviceConfigStore[device.Name] = conf
			}
		}
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	db.deviceStore = deviceStore
	db.deviceConfigStore = deviceConfigStore
}

func (db *DB) GetDevice(deviceName string) (resourceapi.Device, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	device, exists := db.deviceStore[deviceName]
	return device.Device, exists
}

func (db *DB) getProfileProvider() cloudprovider.ProfileProvider {
	return db.profProv
}

// GetProfileConfig resolves a dynamic profile by querying the underlying cloud provider.
func (db *DB) GetProfileConfig(deviceName string, claim *resourceapi.ResourceClaim, config *apis.NetworkConfig) (*apis.NetworkConfig, error) {
	p := db.getProfileProvider()
	if p == nil {
		return nil, fmt.Errorf("current cloud provider does not support dynamic profiles")
	}

	db.mu.RLock()
	device, exists := db.deviceStore[deviceName]
	db.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("device %s not found in inventory", deviceName)
	}

	id := getDeviceIdentifiers(&device.Device)

	return p.GetProfileConfig(id, claim, config)
}

// ReleaseProfileConfig delegates the teardown of a dynamic profile to the cloud provider.
func (db *DB) ReleaseProfileConfig(deviceName string, claimUID types.UID, config *apis.NetworkConfig) error {
	p := db.getProfileProvider()
	if p == nil {
		return nil // Provider doesn't support profiles, nothing to release
	}

	db.mu.RLock()
	device, exists := db.deviceStore[deviceName]
	db.mu.RUnlock()

	id := cloudprovider.DeviceIdentifiers{}
	if exists {
		// Device might have been removed from the node during teardown,
		// but we populate identifiers if we still have them to aid cleanup.
		id = getDeviceIdentifiers(&device.Device)
	}

	return p.ReleaseProfileConfig(id, claimUID, config)
}

// GetDeviceConfig returns the network configuration associated with the device, if any.
func (db *DB) GetDeviceConfig(deviceName string) (*apis.NetworkConfig, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	conf, exists := db.deviceConfigStore[deviceName]
	return conf, exists
}

// GetNetInterfaceName returns the network interface name for a given device. It
// first attempts to retrieve the name from the local device store. If the
// device is not found, it triggers a rescan of the system's devices and retries
// the lookup. This can happen when a device was recently released by a previous
// pod and a scan had not happened yet. This ensures that the function can find
// newly added devices that were not present in the store at the time of the
// initial call.
func (db *DB) GetNetInterfaceName(deviceName string) (string, error) {
	name, err := db.getNetInterfaceNameWithoutRescan(deviceName)
	if err != nil {
		klog.V(3).Infof("Device %q not found in local store, rescanning.", deviceName)
		db.scan()
		name, err = db.getNetInterfaceNameWithoutRescan(deviceName)
	}
	return name, err
}

// getNetInterfaceNameWithoutRescan returns the network interface name for a
// given device from the local device store without triggering a rescan if the
// device is not found.
func (db *DB) getNetInterfaceNameWithoutRescan(deviceName string) (string, error) {
	device, exists := db.GetDevice(deviceName)
	if !exists {
		return "", fmt.Errorf("device %s not found in store", deviceName)
	}
	if device.Attributes[apis.AttrInterfaceName].StringValue == nil {
		return "", fmt.Errorf("device %s has no interface name in local store", deviceName)
	}
	return *device.Attributes[apis.AttrInterfaceName].StringValue, nil
}

// IsIBOnlyDevice returns true if the device has RDMA capability and no netdev
// of its own (i.e. an InfiniBand-only device).
//
// An absent ifName alone does not prove that: /sys/class/net is netns-tagged,
// so a RoCE NIC loses its ifName for as long as its netdev sits in a pod's
// namespace (the same trap isAllocatableNetworkDevice describes). The scan
// records two facts that do not depend on where the netdev currently is: the
// PCI base class and the link layers of the RDMA device's ports. A network
// controller with an Ethernet RDMA port owns a netdev somewhere, so it is not
// IB-only. Anything that is not a network controller (eRDMA) has no netdev.
func (db *DB) IsIBOnlyDevice(deviceName string) bool {
	db.mu.RLock()
	device, exists := db.deviceStore[deviceName]
	db.mu.RUnlock()
	if !exists {
		return false
	}
	rdmaAttr := device.Attributes[apis.AttrRDMADevice]
	if rdmaAttr.StringValue == nil || *rdmaAttr.StringValue == "" {
		return false
	}
	if ifAttr := device.Attributes[apis.AttrInterfaceName]; ifAttr.StringValue != nil && *ifAttr.StringValue != "" {
		return false
	}
	return device.pciClass != pciBaseClassNetwork || !slices.Contains(device.rdmaLinkLayers, linkLayerEthernet)
}

// GetRDMADeviceName returns the RDMA link name (e.g. "mlx5_0") for an IB-only
// device. It returns an error if the device is not found or has no RDMA device
// name recorded.
func (db *DB) GetRDMADeviceName(deviceName string) (string, error) {
	device, exists := db.GetDevice(deviceName)
	if !exists {
		return "", fmt.Errorf("device %s not found in store", deviceName)
	}
	attr, ok := device.Attributes[apis.AttrRDMADevice]
	if !ok || attr.StringValue == nil {
		return "", fmt.Errorf("device %s has no RDMA device name in local store", deviceName)
	}
	return *attr.StringValue, nil
}

// isNetworkDevice checks the class is 0x2, defined for all types of network controllers
// https://pcisig.com/sites/default/files/files/PCI_Code-ID_r_1_11__v24_Jan_2019.pdf
func isNetworkDevice(dev *ghw.PCIDevice) bool {
	return dev.Class.ID == pciBaseClassNetwork
}

// isAllocatableNetworkDevice reports whether dranet can ever prepare this
// PCI network device for a pod. A device that is allocatable is either
// providing a kernel netdev or RDMA link in some namespace; a device that is
// not has nothing dranet can move and would trap any pod allocated to it in
// FailedPrepareDynamicResources.
//
// The natural test would be "does /sys/bus/pci/devices/$BDF/net have any
// entries", but those entries are netns-tagged and only visible from the
// namespace the netdev currently lives in (see the kernel's
// Documentation/networking/sysfs-tagging.rst). A device whose netdev has
// already been moved into a pod's namespace therefore looks identical from
// the host to a device whose driver creates no netdev at all, and we must
// keep publishing the former so Cluster Autoscaler can size new nodes from
// the running ResourceSlice.
//
// The kernel driver bound at /sys/bus/pci/devices/$BDF/driver is the one
// signal that distinguishes the two: it is not namespaced and stays bound
// while the netdev is in another namespace. We treat the device as not
// allocatable if no driver is bound, or if the bound driver is one of the
// well-known userspace/passthrough drivers that never create a netdev or
// RDMA link.
func isAllocatableNetworkDevice(dev *ghw.PCIDevice) bool {
	if dev.Driver == "" {
		return false
	}
	return !nonNetdevDrivers.Has(dev.Driver)
}

// discoverStandaloneRDMADevices finds RDMA devices in /sys/class/infiniband/
// that were not already discovered through the PCI class 0x02 scan. This
// handles devices like eRDMA (PCI class 0x00ff) whose PCI class does not match
// the standard network device class. Each standalone RDMA device is exposed as
// an IB-only device (no netdev) with its RDMA device name.
//
// Only identity attributes (PCIAddress, RDMADevice) are set here; PCI
// attributes like NUMA node, vendor, and product are populated uniformly by
// enrichPCIDeviceAttributes in the enrichment phase.
//
// Like /sys/class/net, /sys/class/infiniband is netns-tagged, but in the
// default shared RDMA netns mode an RDMA device stays bound to the host
// namespace, so this scan is stable across the full device lifecycle.
func (db *DB) discoverStandaloneRDMADevices(devices []hostDevice) []hostDevice {
	knownPCIAddresses := sets.New[string]()
	for _, device := range devices {
		if pciAttr, ok := device.Attributes[apis.AttrPCIAddress]; ok && pciAttr.StringValue != nil {
			knownPCIAddresses.Insert(names.NormalizePCIAddress(*pciAttr.StringValue))
		}
	}

	rdmaDevNames := rdmamap.GetRdmaDeviceList()
	for _, rdmaDevName := range rdmaDevNames {
		pciAddr, err := pciAddressForRDMADevice(sysInfinibandPath, rdmaDevName)
		if err != nil {
			klog.Warningf("Skipping RDMA device %s: %v", rdmaDevName, err)
			continue
		}
		normalizedAddr := names.NormalizePCIAddress(pciAddr.String())
		if knownPCIAddresses.Has(normalizedAddr) {
			continue
		}

		klog.V(2).Infof("Found standalone RDMA device %s at PCI %s", rdmaDevName, pciAddr)
		device := hostDevice{Device: resourceapi.Device{
			Name:       normalizedAddr,
			Attributes: make(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute),
			Capacity:   make(map[resourceapi.QualifiedName]resourceapi.DeviceCapacity),
		}}
		device.Attributes[apis.AttrPCIAddress] = resourceapi.DeviceAttribute{StringValue: ptr.To(pciAddr.String())}
		device.Attributes[apis.AttrRDMADevice] = resourceapi.DeviceAttribute{StringValue: ptr.To(rdmaDevName)}

		devices = append(devices, device)
		knownPCIAddresses.Insert(normalizedAddr)
	}

	return devices
}

// addPCIAttributes sets PCI-related attributes (NUMA node, vendor, product,
// subsystem, PCIe root) for every device that has a PCI address. This runs
// after all discovery steps so that attributes are populated uniformly
// regardless of which discovery path found the device.
//
// The Kubernetes deviceattribute helpers derive standardized topology
// attributes directly from sysfs. ghw supplies the legacy NUMA attribute and
// vendor/product metadata. If a device is not found in ghw (e.g., modalias
// parsing failure), the standardized NUMA attribute can still be published
// from its PCI address.
func (db *DB) addPCIAttributes(devices []hostDevice, pciInfo *ghw.PCIInfo) []hostDevice {
	pciMap := make(map[string]*ghw.PCIDevice)
	if pciInfo != nil {
		for _, d := range pciInfo.Devices {
			pciMap[names.NormalizePCIAddress(d.Address)] = d
		}
	}

	for i := range devices {
		var pciAddr string
		isDirectPCI := false
		if pciAddrAttr, ok := devices[i].Attributes[apis.AttrPCIAddress]; ok && pciAddrAttr.StringValue != nil {
			pciAddr = *pciAddrAttr.StringValue
			isDirectPCI = true
		} else if devices[i].parentPCIAddress != "" {
			pciAddr = devices[i].parentPCIAddress
		} else {
			continue
		}
		normalizedAddr := names.NormalizePCIAddress(pciAddr)

		if _, hasAttr := devices[i].Attributes[deviceattribute.StandardDeviceAttributeNUMANode]; !hasAttr {
			numaAttr, err := deviceattribute.GetNUMANodeAttributeByPCIBusID(
				pciAddr,
				db.numaAttributeForm,
				db.deviceAttributeMachineModifiers...,
			)
			if err != nil {
				klog.V(4).Infof("Not publishing standardized NUMA attribute for PCI device %s: %v", normalizedAddr, err)
			} else {
				devices[i].Attributes[numaAttr.Name] = numaAttr.Value
			}
		}

		if _, hasAttr := devices[i].Attributes[deviceattribute.StandardDeviceAttributePCIeRoot]; !hasAttr {
			pcieRootAttr, err := deviceattribute.GetPCIeRootAttributeByPCIBusID(pciAddr, db.deviceAttributeMachineModifiers...)
			if err != nil {
				klog.Errorf("Could not get PCIe root for PCI device %s: %v", normalizedAddr, err)
			} else {
				devices[i].Attributes[pcieRootAttr.Name] = pcieRootAttr.Value
			}
		}

		pciDev, inGhw := pciMap[normalizedAddr]
		if !inGhw {
			continue
		}
		if isDirectPCI && pciDev.Class != nil {
			devices[i].pciClass = pciDev.Class.ID
		}

		if _, hasAttr := devices[i].Attributes[apis.AttrNUMANode]; !hasAttr && pciDev.Node != nil {
			devices[i].Attributes[apis.AttrNUMANode] = resourceapi.DeviceAttribute{IntValue: ptr.To(int64(pciDev.Node.ID))}
		}
		if _, hasAttr := devices[i].Attributes[apis.AttrPCIVendor]; !hasAttr && pciDev.Vendor != nil {
			vendorName := pciDev.Vendor.Name

			if len(vendorName) > resourceapi.DeviceAttributeMaxValueLength {
				klog.V(4).Infof(
					"Truncating PCI vendor name %q from %d to %d bytes",
					vendorName,
					len(vendorName),
					resourceapi.DeviceAttributeMaxValueLength,
				)

				vendorName = vendorName[:resourceapi.DeviceAttributeMaxValueLength]
			}

			devices[i].Attributes[apis.AttrPCIVendor] = resourceapi.DeviceAttribute{
				StringValue: &vendorName,
			}
		}
		if _, hasAttr := devices[i].Attributes[apis.AttrPCIDevice]; !hasAttr && pciDev.Product != nil {
			productName := pciDev.Product.Name

			if len(productName) > resourceapi.DeviceAttributeMaxValueLength {
				klog.V(4).Infof(
					"Truncating PCI device name %q from %d to %d bytes",
					productName,
					len(productName),
					resourceapi.DeviceAttributeMaxValueLength,
				)

				productName = productName[:resourceapi.DeviceAttributeMaxValueLength]
			}

			devices[i].Attributes[apis.AttrPCIDevice] = resourceapi.DeviceAttribute{
				StringValue: &productName,
			}
		}
		if _, hasAttr := devices[i].Attributes[apis.AttrPCISubsystem]; !hasAttr && pciDev.Subsystem != nil {
			devices[i].Attributes[apis.AttrPCISubsystem] = resourceapi.DeviceAttribute{StringValue: &pciDev.Subsystem.ID}
		}
	}
	return devices
}
