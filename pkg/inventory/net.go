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
	"math"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"sigs.k8s.io/dranet/internal/nlwrap"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
)

// getDefaultGwInterfaces returns a set of interface names that are configured
// as active default gateways in the main routing table, respecting route metrics.
// It identifies defaults as routes where Dst is nil (kernel default) or where
// Dst is exactly 0.0.0.0/0 (IPv4) or ::/0 (IPv6).
//
// Only the routes of the given IP families are considered. The families
// come from the node IPs: a dual-stack node has an uplink for each family
// and pods must not take either of them, so both are excluded. A
// single-stack node may still have a default route for the other family
// (for example an RA-learned ::/0 on an RDMA NIC in an IPv4 cluster); that
// NIC is not used by Kubernetes, so it stays allocatable and the admin can
// filter it with the --filter CEL expression if needed. An empty set means
// the families are unknown and the uplinks of both families are excluded.
func getDefaultGwInterfaces(families sets.Set[v1.IPFamily]) sets.Set[string] {
	interfaces := make(sets.Set[string])

	filter := &netlink.Route{
		Table: unix.RT_TABLE_MAIN,
	}
	routes, err := nlwrap.RouteListFiltered(netlink.FAMILY_ALL, filter, netlink.RT_FILTER_TABLE)
	if err != nil {
		klog.Errorf("Failed to list routes: %v", err)
		return interfaces
	}

	wantV4 := families.Len() == 0 || families.Has(v1.IPv4Protocol)
	wantV6 := families.Len() == 0 || families.Has(v1.IPv6Protocol)

	minMetricV4 := math.MaxInt32
	minMetricV6 := math.MaxInt32

	v4Interfaces := make(sets.Set[string])
	v6Interfaces := make(sets.Set[string])

	for _, r := range routes {
		switch r.Family {
		case netlink.FAMILY_V4:
			if !wantV4 {
				continue
			}
		case netlink.FAMILY_V6:
			if !wantV6 {
				continue
			}
		default:
			continue
		}

		if r.Dst != nil {
			ones, bits := r.Dst.Mask.Size()
			if !r.Dst.IP.IsUnspecified() || ones != 0 || (bits != 32 && bits != 128) {
				continue
			}
		}

		metric := r.Priority

		// 1. Gather all relevant link indices for this route
		var linkIndices []int
		if len(r.MultiPath) > 0 {
			for _, nh := range r.MultiPath {
				linkIndices = append(linkIndices, nh.LinkIndex)
			}
		} else {
			linkIndices = append(linkIndices, r.LinkIndex)
		}

		// 2. Evaluate each link index against our metric trackers
		for _, linkIndex := range linkIndices {
			intfLink, err := netlink.LinkByIndex(linkIndex)
			if err != nil {
				klog.Infof("Failed to get interface link for index %d: %v", linkIndex, err)
				continue
			}
			name := intfLink.Attrs().Name

			if r.Family == netlink.FAMILY_V4 {
				if metric < minMetricV4 {
					minMetricV4 = metric
					v4Interfaces = make(sets.Set[string]) // Clear previous losers
					v4Interfaces.Insert(name)
				} else if metric == minMetricV4 {
					v4Interfaces.Insert(name) // ECMP tie: keep both
				}
			} else {
				if metric < minMetricV6 {
					minMetricV6 = metric
					v6Interfaces = make(sets.Set[string]) // Clear previous losers
					v6Interfaces.Insert(name)
				} else if metric == minMetricV6 {
					v6Interfaces.Insert(name) // ECMP tie: keep both
				}
			}
		}
	}

	// Merge the winning IPv4 and IPv6 interfaces into the final set
	for k := range v4Interfaces {
		interfaces.Insert(k)
	}
	for k := range v6Interfaces {
		interfaces.Insert(k)
	}

	return interfaces
}

// getExcludedUplinkInterfaces returns the set of interface names that must be
// excluded from the inventory: the active default-gateway uplinks plus every
// netdev that is a descendant of one of those uplinks. A child tied to a
// parent through MasterIndex (bond/team slave, bridge port, VF enslaved to
// its PF, ...) shares its forwarding state with that parent, so moving just
// the child into a pod netns strands it from the parent that owns that
// state; when the parent is the host's default-gw uplink this also degrades
// host connectivity. There is no scenario where relocating only the child of
// a default-gw uplink is correct, so the entire MasterIndex-linked subtree
// rooted at each uplink should be excluded.
//
// families selects which address families are considered when looking for
// the default-gateway uplinks; see getDefaultGwInterfaces.
func getExcludedUplinkInterfaces(families sets.Set[v1.IPFamily]) sets.Set[string] {
	excluded := getDefaultGwInterfaces(families)

	links, err := nlwrap.LinkList()
	if err != nil {
		klog.Errorf("Failed to list links for uplink child exclusion: %v", err)
		return excluded
	}

	// Build a parent-index -> children adjacency map in a single pass so we
	// can cull whole families in one mutating walk instead of re-scanning the
	// link list per level of nesting.
	childrenOf := make(map[int][]netlink.Link)
	var seeds []int
	for _, l := range links {
		attrs := l.Attrs()
		if attrs.MasterIndex != 0 {
			childrenOf[attrs.MasterIndex] = append(childrenOf[attrs.MasterIndex], l)
		}
		if excluded.Has(attrs.Name) {
			seeds = append(seeds, attrs.Index)
		}
	}

	// BFS from each excluded uplink through the adjacency map. Deleting the
	// entry after visiting guarantees each child is processed at most once
	// even if the hierarchy is deep (vf -> vf-child -> uplink).
	for i := 0; i < len(seeds); i++ {
		children, found := childrenOf[seeds[i]]
		if !found {
			continue
		}
		delete(childrenOf, seeds[i])
		for _, child := range children {
			attrs := child.Attrs()
			excluded.Insert(attrs.Name)
			seeds = append(seeds, attrs.Index)
		}
	}

	return excluded
}

// resolveParentPCIAddress walks the netlink ParentIndex (IFLA_LINK) chain for
// stacked virtual interfaces (macvlan, ipvlan, and intermediate 802.1Q vlans)
// to return the PCI BDF of the underlying physical NIC.
//
// Linux RTNetlink exposes three distinct interface indices on netlink.LinkAttrs:
//   - Index (ifi_index): this interface's own kernel ifindex.
//   - MasterIndex (IFLA_MASTER): the upper aggregating device (bridge, bond,
//     vrf) that owns port forwarding state; walked by getExcludedUplinkInterfaces.
//   - ParentIndex (IFLA_LINK, shown as <name>@<lower> in iproute2): for stacked
//     sub-interfaces (*netlink.Macvlan, *netlink.IPVlan, *netlink.Vlan), the
//     ifindex of the lower link whose hardware datapath they transmit through.
//
// Two IFLA_LINK subtleties require care:
//  1. Other link kinds reuse IFLA_LINK for non-parent relationships (for
//     example, *netlink.Veth stores its peer ifindex, forming a 2-cycle when
//     both peers share a netns), so only stacked sub-interface types are
//     traversed.
//  2. ifindex numbers are scoped per network namespace. When the lower link
//     lives in another netns, the kernel sets IFLA_LINK_NETNSID
//     (Attrs().NetNsID >= 0; LinkDeserialize sets -1 for same-netns links), so
//     ParentIndex must not be looked up in the local namespace's linksByIndex.
func resolveParentPCIAddress(link netlink.Link, linksByIndex map[int]netlink.Link, pciAddrFn func(string) (*pciAddress, error)) string {
	switch link.(type) {
	case *netlink.Macvlan, *netlink.IPVlan:
	default:
		return ""
	}

	// A valid chain cannot visit more links than this snapshot contains.
	for range len(linksByIndex) {
		attrs := link.Attrs()
		if attrs.ParentIndex <= 0 || attrs.NetNsID >= 0 {
			return ""
		}
		parent, ok := linksByIndex[attrs.ParentIndex]
		if !ok {
			return ""
		}
		if addr, err := pciAddrFn(parent.Attrs().Name); err == nil {
			return addr.String()
		}
		switch parent.(type) {
		case *netlink.Macvlan, *netlink.IPVlan, *netlink.Vlan:
			link = parent
		default:
			return ""
		}
	}
	return ""
}

func getTcFilters(link netlink.Link) ([]string, bool) {
	isTcEBPF := false
	filterNames := sets.Set[string]{}
	for _, parent := range []uint32{netlink.HANDLE_MIN_INGRESS, netlink.HANDLE_MIN_EGRESS} {
		filters, err := nlwrap.FilterList(link, parent)
		if err == nil {
			for _, f := range filters {
				if bpffFilter, ok := f.(*netlink.BpfFilter); ok {
					isTcEBPF = true
					filterNames.Insert(bpffFilter.Name)
				}
			}
		}
	}
	return filterNames.UnsortedList(), isTcEBPF
}

// see https://github.com/cilium/ebpf/issues/1117
func getTcxFilters(device netlink.Link) ([]string, bool) {
	isTcxEBPF := false
	programNames := sets.Set[string]{}
	for _, attach := range []ebpf.AttachType{ebpf.AttachTCXIngress, ebpf.AttachTCXEgress} {
		result, err := link.QueryPrograms(link.QueryOptions{
			Target: int(device.Attrs().Index),
			Attach: attach,
		})
		if err != nil || result == nil || len(result.Programs) == 0 {
			continue
		}

		isTcxEBPF = true
		for _, p := range result.Programs {
			prog, err := ebpf.NewProgramFromID(p.ID)
			if err != nil {
				continue
			}
			defer prog.Close()

			pi, err := prog.Info()
			if err != nil {
				continue
			}
			programNames.Insert(pi.Name)
		}
	}
	return programNames.UnsortedList(), isTcxEBPF
}

// bondMembership resolves the current masters of the netdevs of one device from
// the inventory snapshot. Membership is true if any of them has a Linux bond
// master, unknown (the attribute is unset) if none has but a master is
// unresolved, and false otherwise. It is recomputed on inventory rescans, not at
// attach time; selectors can require presence and false for confirmation.
func bondMembership(links []netlink.Link, linksByIndex map[int]netlink.Link) (member, known bool) {
	known = true
	for _, link := range links {
		masterIndex := link.Attrs().MasterIndex
		if masterIndex == 0 {
			continue
		}
		master, ok := linksByIndex[masterIndex]
		if !ok {
			known = false
			continue
		}
		if _, isBond := master.(*netlink.Bond); isBond {
			return true, true
		}
	}
	return false, known
}

// IsLACPBond reports whether ifName is an 802.3ad (LACP) bond.
func IsLACPBond(ifName string) bool {
	if ifName == "" {
		return false
	}

	link, err := nlwrap.LinkByName(ifName)
	if err != nil {
		return false
	}

	bond, ok := link.(*netlink.Bond)
	if !ok {
		// Not a bonding interface.
		return false
	}

	return bond.Mode == netlink.BOND_MODE_802_3AD
}
