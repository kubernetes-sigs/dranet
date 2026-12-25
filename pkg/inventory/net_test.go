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
	"fmt"
	"net"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	userns "sigs.k8s.io/dranet/internal/testutils"
)

func TestBondMembership(t *testing.T) {
	links := map[int]netlink.Link{
		1: &netlink.Bond{},
		2: &netlink.Bridge{},
		3: &netlink.Vrf{},
	}
	cases := []struct {
		name          string
		masterIndexes []int
		member        bool
		known         bool
	}{
		{name: "no master", masterIndexes: []int{0}, known: true},
		{name: "bond master", masterIndexes: []int{1}, member: true, known: true},
		{name: "bridge master", masterIndexes: []int{2}, known: true},
		{name: "vrf master", masterIndexes: []int{3}, known: true},
		{name: "unresolved master", masterIndexes: []int{4}},
		{name: "bond uplink before representors", masterIndexes: []int{1, 0, 2}, member: true, known: true},
		{name: "bond uplink after representors", masterIndexes: []int{0, 2, 1}, member: true, known: true},
		{name: "bond wins over unresolved", masterIndexes: []int{4, 1}, member: true, known: true},
		{name: "unresolved wins over no bond", masterIndexes: []int{0, 4, 2}},
		{name: "several netdevs without a bond", masterIndexes: []int{0, 2, 3}, known: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var netdevs []netlink.Link
			for _, masterIndex := range tc.masterIndexes {
				netdevs = append(netdevs, &netlink.Device{LinkAttrs: netlink.LinkAttrs{MasterIndex: masterIndex}})
			}
			member, known := bondMembership(netdevs, links)
			if member != tc.member || known != tc.known {
				t.Errorf("bondMembership() = (%v, %v), want (%v, %v)", member, known, tc.member, tc.known)
			}
		})
	}
}

func TestGetDefaultGwInterfaces(t *testing.T) {
	userns.Run(t, testGetDefaultGwInterfaces_Namespaced, syscall.CLONE_NEWNET)
}

func testGetDefaultGwInterfaces_Namespaced(t *testing.T) {
	if err := netlink.LinkSetUp(&netlink.Device{LinkAttrs: netlink.LinkAttrs{Name: "lo"}}); err != nil {
		t.Fatalf("failed to bring lo up: %v", err)
	}

	interfaceNames := []string{"eth0", "eth1", "eth2", "wg0"}
	links := make(map[string]netlink.Link)

	// Standardize the subnets so the kernel knows the Gateways are reachable
	ipv4Subnet, _ := netlink.ParseAddr("192.168.1.2/24")
	ipv6Subnet, _ := netlink.ParseAddr("fd00::2/64")

	for _, name := range interfaceNames {
		dummy := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}
		if err := netlink.LinkAdd(dummy); err != nil {
			t.Fatalf("failed to add dummy %s: %v", name, err)
		}
		if err := netlink.LinkSetUp(dummy); err != nil {
			t.Fatalf("failed to set %s up: %v", name, err)
		}

		link, _ := netlink.LinkByName(name)

		// Assign IPs to the dummy interfaces to satisfy the kernel's subnet reachability checks
		if err := netlink.AddrAdd(link, ipv4Subnet); err != nil {
			t.Fatalf("failed to add IPv4 address to %s: %v", name, err)
		}
		if err := netlink.AddrAdd(link, ipv6Subnet); err != nil {
			t.Fatalf("failed to add IPv6 address to %s: %v", name, err)
		}

		links[name] = link
	}

	_, defaultIPv4, _ := net.ParseCIDR("0.0.0.0/0")
	_, defaultIPv6, _ := net.ParseCIDR("::/0")
	_, nonDefaultUnspecifiedIPv4, _ := net.ParseCIDR("0.0.0.0/8")
	_, nonDefaultUnspecifiedIPv6, _ := net.ParseCIDR("::/8")
	_, specificNetwork, _ := net.ParseCIDR("10.0.0.0/8")

	// Define Mock Gateway IPs in the same subnets we just assigned to the interfaces
	gwIPv4 := net.ParseIP("192.168.1.1")
	gwIPv6 := net.ParseIP("fd00::1")

	tests := []struct {
		name           string
		setupRoutes    func() error
		families       sets.Set[v1.IPFamily]
		expectedResult sets.Set[string]
	}{
		{
			name:           "Empty routing table",
			setupRoutes:    func() error { return nil },
			expectedResult: sets.New[string](),
		},
		{
			name: "Single IPv4 default route",
			setupRoutes: func() error {
				return netlink.RouteAdd(&netlink.Route{
					Family:    netlink.FAMILY_V4,
					Dst:       defaultIPv4,
					Gw:        gwIPv4, // Added Gateway
					LinkIndex: links["eth0"].Attrs().Index,
					Priority:  100,
					Table:     unix.RT_TABLE_MAIN,
				})
			},
			expectedResult: sets.New[string]("eth0"),
		},
		{
			name: "Lower metric wins (IPv4)",
			setupRoutes: func() error {
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth0"].Attrs().Index, Priority: 200, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth1"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			expectedResult: sets.New[string]("eth1"),
		},
		{
			name: "Lower metric wins (IPv6)",
			setupRoutes: func() error {
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V6, Dst: defaultIPv6, Gw: gwIPv6, LinkIndex: links["eth1"].Attrs().Index, Priority: 200, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V6, Dst: defaultIPv6, Gw: gwIPv6, LinkIndex: links["eth2"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			expectedResult: sets.New[string]("eth2"),
		},
		{
			name: "Independent families (IPv4 and IPv6 on different interfaces)",
			setupRoutes: func() error {
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth0"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V6, Dst: defaultIPv6, Gw: gwIPv6, LinkIndex: links["eth2"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			expectedResult: sets.New[string]("eth0", "eth2"),
		},
		{
			name: "Same interface wins both families",
			setupRoutes: func() error {
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth0"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V6, Dst: defaultIPv6, Gw: gwIPv6, LinkIndex: links["eth0"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			expectedResult: sets.New[string]("eth0"),
		},
		{
			name: "IPv4-only cluster ignores the IPv6 default route",
			setupRoutes: func() error {
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth0"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V6, Dst: defaultIPv6, Gw: gwIPv6, LinkIndex: links["eth2"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			families:       sets.New(v1.IPv4Protocol),
			expectedResult: sets.New[string]("eth0"),
		},
		{
			name: "IPv6-only cluster ignores the IPv4 default route",
			setupRoutes: func() error {
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth0"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V6, Dst: defaultIPv6, Gw: gwIPv6, LinkIndex: links["eth2"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			families:       sets.New(v1.IPv6Protocol),
			expectedResult: sets.New[string]("eth2"),
		},
		{
			name: "Dual-stack cluster excludes both default routes",
			setupRoutes: func() error {
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth0"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V6, Dst: defaultIPv6, Gw: gwIPv6, LinkIndex: links["eth2"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			families:       sets.New(v1.IPv4Protocol, v1.IPv6Protocol),
			expectedResult: sets.New[string]("eth0", "eth2"),
		},
		{
			name: "IPv4-only cluster with only an IPv6 default route excludes nothing",
			setupRoutes: func() error {
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V6, Dst: defaultIPv6, Gw: gwIPv6, LinkIndex: links["eth2"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			families:       sets.New(v1.IPv4Protocol),
			expectedResult: sets.New[string](),
		},
		{
			name: "ECMP: Multiple standard routes with the same metric",
			setupRoutes: func() error {
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth0"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAppend(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth1"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			expectedResult: sets.New[string]("eth0", "eth1"),
		},
		{
			name: "Multipath: Single route with multiple nexthops",
			setupRoutes: func() error {
				return netlink.RouteAdd(&netlink.Route{
					Family:   netlink.FAMILY_V4,
					Dst:      defaultIPv4,
					Priority: 100,
					Table:    unix.RT_TABLE_MAIN,
					MultiPath: []*netlink.NexthopInfo{
						// Removed Weight, Added Gw
						{LinkIndex: links["eth1"].Attrs().Index, Gw: gwIPv4},
						{LinkIndex: links["eth2"].Attrs().Index, Gw: gwIPv4},
					},
				})
			},
			expectedResult: sets.New[string]("eth1", "eth2"),
		},
		{
			name: "Point-to-Point Interface (No Gateway IP)",
			setupRoutes: func() error {
				// Intentionally leaving Gw == nil here because Point-to-Point links don't have gateways
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, LinkIndex: links["wg0"].Attrs().Index, Priority: 50, Scope: netlink.SCOPE_LINK, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth0"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			expectedResult: sets.New[string]("wg0"),
		},
		{
			name: "P2P default with Priority 0 wins over gateway default",
			setupRoutes: func() error {
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, LinkIndex: links["wg0"].Attrs().Index, Priority: 0, Scope: netlink.SCOPE_LINK, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth0"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			expectedResult: sets.New[string]("wg0"),
		},
		{
			name: "Ignores non-default routes",
			setupRoutes: func() error {
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: specificNetwork, Gw: gwIPv4, LinkIndex: links["eth0"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			expectedResult: sets.New[string](),
		},
		{
			name: "Ignores 0.0.0.0/8 even when metric is lower",
			setupRoutes: func() error {
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: nonDefaultUnspecifiedIPv4, Gw: gwIPv4, LinkIndex: links["eth1"].Attrs().Index, Priority: 10, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V4, Dst: defaultIPv4, Gw: gwIPv4, LinkIndex: links["eth0"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			expectedResult: sets.New[string]("eth0"),
		},
		{
			name: "Ignores ::/8 even when metric is lower",
			setupRoutes: func() error {
				if err := netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V6, Dst: nonDefaultUnspecifiedIPv6, Gw: gwIPv6, LinkIndex: links["eth1"].Attrs().Index, Priority: 10, Table: unix.RT_TABLE_MAIN}); err != nil {
					return err
				}
				return netlink.RouteAdd(&netlink.Route{Family: netlink.FAMILY_V6, Dst: defaultIPv6, Gw: gwIPv6, LinkIndex: links["eth2"].Attrs().Index, Priority: 100, Table: unix.RT_TABLE_MAIN})
			},
			expectedResult: sets.New[string]("eth2"),
		},
		{
			name: "Ignores default routes in custom routing tables",
			setupRoutes: func() error {
				return netlink.RouteAdd(&netlink.Route{
					Family:    netlink.FAMILY_V4,
					Dst:       defaultIPv4,
					Gw:        gwIPv4,
					LinkIndex: links["eth0"].Attrs().Index,
					Priority:  100,
					Table:     123,
				})
			},
			expectedResult: sets.New[string](),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Flush the main routing table to guarantee a clean slate
			routes, _ := netlink.RouteListFiltered(netlink.FAMILY_ALL, &netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
			for _, r := range routes {
				if r.Dst == nil || r.Dst.IP.IsUnspecified() {
					netlink.RouteDel(&r)
				}
			}

			// Apply the test-specific topology
			if err := tt.setupRoutes(); err != nil {
				t.Fatalf("setupRoutes failed: %v", err)
			}

			got := getDefaultGwInterfaces(tt.families)
			if diff := cmp.Diff(tt.expectedResult, got); diff != "" {
				t.Errorf("getDefaultGwInterfaces() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGetExcludedUplinkInterfaces(t *testing.T) {
	userns.Run(t, testGetExcludedUplinkInterfaces_Namespaced, syscall.CLONE_NEWNET)
}

func testGetExcludedUplinkInterfaces_Namespaced(t *testing.T) {
	if err := netlink.LinkSetUp(&netlink.Device{LinkAttrs: netlink.LinkAttrs{Name: "lo"}}); err != nil {
		t.Fatalf("failed to bring lo up: %v", err)
	}

	_, defaultIPv4, _ := net.ParseCIDR("0.0.0.0/0")
	gwIPv4 := net.ParseIP("192.168.1.1")
	bridgeAddr, _ := netlink.ParseAddr("192.168.1.2/24")

	tests := []struct {
		name           string
		setup          func(t *testing.T)
		expectedResult sets.Set[string]
	}{
		{
			name: "Default-route uplink only",
			setup: func(t *testing.T) {
				addBridgeUplink(t, "br0", bridgeAddr, defaultIPv4, gwIPv4)
			},
			expectedResult: sets.New[string]("br0"),
		},
		{
			name: "Uplink with one child VF",
			setup: func(t *testing.T) {
				br := addBridgeUplink(t, "br0", bridgeAddr, defaultIPv4, gwIPv4)
				addChildDummy(t, "vf0", br.Attrs().Index)
			},
			expectedResult: sets.New[string]("br0", "vf0"),
		},
		{
			name: "Recursive child relationship",
			setup: func(t *testing.T) {
				br := addBridgeUplink(t, "br0", bridgeAddr, defaultIPv4, gwIPv4)
				// bond attached to the uplink bridge, then a dummy attached
				// to the bond. This reproduces the vf -> vf-child -> uplink
				// chain described in the plan. A bond is used as the
				// intermediate link because the kernel rejects bridge-in-
				// bridge nesting (ELOOP).
				vf0 := addChildBond(t, "vf0", br.Attrs().Index)
				addChildDummy(t, "vf0child", vf0.Attrs().Index)
			},
			expectedResult: sets.New[string]("br0", "vf0", "vf0child"),
		},
		{
			name: "Unrelated secondary NIC is not excluded",
			setup: func(t *testing.T) {
				addBridgeUplink(t, "br0", bridgeAddr, defaultIPv4, gwIPv4)
				// Standalone dummy with no master - must remain allocatable.
				eth1 := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "eth1"}}
				if err := netlink.LinkAdd(eth1); err != nil {
					t.Fatalf("failed to add eth1: %v", err)
				}
				if err := netlink.LinkSetUp(eth1); err != nil {
					t.Fatalf("failed to set eth1 up: %v", err)
				}
			},
			expectedResult: sets.New[string]("br0"),
		},
		{
			// macvlan links to its lower device through ParentIndex, not
			// MasterIndex. It carries its own forwarding state and can be
			// relocated into a pod netns without stranding the host uplink,
			// so the exclusion walk (which follows MasterIndex) must leave
			// it allocatable even when the parent is the default-gw uplink.
			name: "Macvlan child of uplink stays allocatable",
			setup: func(t *testing.T) {
				uplink := addDummyUplink(t, "eth0", bridgeAddr, defaultIPv4, gwIPv4)
				addMacvlanChild(t, "mv0", uplink.Attrs().Index)
			},
			expectedResult: sets.New[string]("eth0"),
		},
		{
			// Same reasoning as the macvlan case. ipvlan is split into its
			// own subtest because the kernel refuses to host both a macvlan
			// and an ipvlan on the same lower device simultaneously.
			name: "IPVlan child of uplink stays allocatable",
			setup: func(t *testing.T) {
				uplink := addDummyUplink(t, "eth0", bridgeAddr, defaultIPv4, gwIPv4)
				addIPVlanChild(t, "iv0", uplink.Attrs().Index)
			},
			expectedResult: sets.New[string]("eth0"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Flush the main routing table and tear down any links from the
			// previous subtest so each scenario starts from a clean netns.
			routes, _ := netlink.RouteListFiltered(netlink.FAMILY_ALL, &netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
			for _, r := range routes {
				if r.Dst == nil || r.Dst.IP.IsUnspecified() {
					netlink.RouteDel(&r)
				}
			}
			links, _ := netlink.LinkList()
			for _, l := range links {
				if l.Attrs().Name == "lo" {
					continue
				}
				_ = netlink.LinkDel(l)
			}

			tt.setup(t)

			got := getExcludedUplinkInterfaces(nil)
			if diff := cmp.Diff(tt.expectedResult, got); diff != "" {
				t.Errorf("getExcludedUplinkInterfaces() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIsLACPBond(t *testing.T) {
	userns.Run(t, testIsLACPBond_Namespaced, syscall.CLONE_NEWNET)
}

func testIsLACPBond_Namespaced(t *testing.T) {
	addBond := func(name string, mode netlink.BondMode) {
		t.Helper()
		bond := netlink.NewLinkBond(netlink.LinkAttrs{Name: name})
		bond.Mode = mode
		if err := netlink.LinkAdd(bond); err != nil {
			t.Fatalf("failed to add bond %s: %v", name, err)
		}
	}

	addBond("lacp0", netlink.BOND_MODE_802_3AD)
	addBond("backup0", netlink.BOND_MODE_ACTIVE_BACKUP)
	dummy := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "dummy0"}}
	if err := netlink.LinkAdd(dummy); err != nil {
		t.Fatalf("failed to add dummy0: %v", err)
	}

	tests := []struct {
		name string
		want bool
	}{
		{name: "lacp0", want: true},
		{name: "backup0"},
		{name: "dummy0"},
		{name: "nonexistent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsLACPBond(tt.name); got != tt.want {
				t.Errorf("IsLACPBond(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

// addBridgeUplink creates a bridge, assigns it an address, brings it up, and
// installs an IPv4 default route through it so it looks like the active
// default-gateway uplink.
func addBridgeUplink(t *testing.T, name string, addr *netlink.Addr, defaultDst *net.IPNet, gw net.IP) netlink.Link {
	t.Helper()
	br := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: name}}
	if err := netlink.LinkAdd(br); err != nil {
		t.Fatalf("failed to add bridge %s: %v", name, err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("failed to look up bridge %s: %v", name, err)
	}
	if err := netlink.AddrAdd(link, addr); err != nil {
		t.Fatalf("failed to add address to %s: %v", name, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatalf("failed to set %s up: %v", name, err)
	}
	if err := netlink.RouteAdd(&netlink.Route{
		Family:    netlink.FAMILY_V4,
		Dst:       defaultDst,
		Gw:        gw,
		LinkIndex: link.Attrs().Index,
		Priority:  100,
		Table:     unix.RT_TABLE_MAIN,
	}); err != nil {
		t.Fatalf("failed to install default route via %s: %v", name, err)
	}
	return link
}

// addDummyUplink creates a dummy interface, assigns it an address, brings it
// up, and installs an IPv4 default route through it so it looks like the
// active default-gateway uplink. Used when we need a parent that can host
// macvlan/ipvlan children (which attach via ParentIndex, not MasterIndex).
func addDummyUplink(t *testing.T, name string, addr *netlink.Addr, defaultDst *net.IPNet, gw net.IP) netlink.Link {
	t.Helper()
	dummy := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}
	if err := netlink.LinkAdd(dummy); err != nil {
		t.Fatalf("failed to add dummy uplink %s: %v", name, err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("failed to look up dummy uplink %s: %v", name, err)
	}
	if err := netlink.AddrAdd(link, addr); err != nil {
		t.Fatalf("failed to add address to %s: %v", name, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatalf("failed to set %s up: %v", name, err)
	}
	if err := netlink.RouteAdd(&netlink.Route{
		Family:    netlink.FAMILY_V4,
		Dst:       defaultDst,
		Gw:        gw,
		LinkIndex: link.Attrs().Index,
		Priority:  100,
		Table:     unix.RT_TABLE_MAIN,
	}); err != nil {
		t.Fatalf("failed to install default route via %s: %v", name, err)
	}
	return link
}

// addMacvlanChild creates a macvlan attached to parentIndex via ParentIndex.
// MasterIndex stays zero, which is the distinction the exclusion walk relies
// on to leave these children in the inventory.
func addMacvlanChild(t *testing.T, name string, parentIndex int) netlink.Link {
	t.Helper()
	mv := &netlink.Macvlan{
		LinkAttrs: netlink.LinkAttrs{Name: name, ParentIndex: parentIndex},
		Mode:      netlink.MACVLAN_MODE_BRIDGE,
	}
	if err := netlink.LinkAdd(mv); err != nil {
		t.Fatalf("failed to add macvlan %s: %v", name, err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("failed to look up macvlan %s: %v", name, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatalf("failed to set %s up: %v", name, err)
	}
	return link
}

// addIPVlanChild creates an ipvlan attached to parentIndex via ParentIndex,
// with MasterIndex left at zero for the same reason as addMacvlanChild.
func addIPVlanChild(t *testing.T, name string, parentIndex int) netlink.Link {
	t.Helper()
	iv := &netlink.IPVlan{
		LinkAttrs: netlink.LinkAttrs{Name: name, ParentIndex: parentIndex},
		Mode:      netlink.IPVLAN_MODE_L2,
	}
	if err := netlink.LinkAdd(iv); err != nil {
		t.Fatalf("failed to add ipvlan %s: %v", name, err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("failed to look up ipvlan %s: %v", name, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatalf("failed to set %s up: %v", name, err)
	}
	return link
}

// addChildDummy creates a dummy interface and attaches it to the link at
// masterIndex so it shows up with MasterIndex == masterIndex.
func addChildDummy(t *testing.T, name string, masterIndex int) netlink.Link {
	t.Helper()
	dummy := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}
	if err := netlink.LinkAdd(dummy); err != nil {
		t.Fatalf("failed to add dummy %s: %v", name, err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("failed to look up dummy %s: %v", name, err)
	}
	if err := netlink.LinkSetMasterByIndex(link, masterIndex); err != nil {
		t.Fatalf("failed to attach %s to index %d: %v", name, masterIndex, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatalf("failed to set %s up: %v", name, err)
	}
	return link
}

// addChildBond creates a bond attached to masterIndex so it can itself act
// as a parent for a further descendant link. A bond is used here (rather
// than a bridge) because the kernel refuses to nest a bridge inside another
// bridge (ELOOP), but a bond can be enrolled as a bridge port.
func addChildBond(t *testing.T, name string, masterIndex int) netlink.Link {
	t.Helper()
	bond := netlink.NewLinkBond(netlink.LinkAttrs{Name: name})
	if err := netlink.LinkAdd(bond); err != nil {
		t.Fatalf("failed to add bond %s: %v", name, err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("failed to look up bond %s: %v", name, err)
	}
	if err := netlink.LinkSetMasterByIndex(link, masterIndex); err != nil {
		t.Fatalf("failed to attach bond %s to index %d: %v", name, masterIndex, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatalf("failed to set %s up: %v", name, err)
	}
	return link
}

func TestResolveParentPCIAddress(t *testing.T) {
	newAttrs := func(index, parent int, name string) netlink.LinkAttrs {
		attrs := netlink.NewLinkAttrs()
		attrs.Index = index
		attrs.ParentIndex = parent
		attrs.Name = name
		return attrs
	}

	linksByIndex := map[int]netlink.Link{
		1: &netlink.Device{LinkAttrs: newAttrs(1, 0, "eth0")},
		2: &netlink.Device{LinkAttrs: newAttrs(2, 0, "eth1")}, // shares PCI function with eth0
		3: &netlink.Macvlan{LinkAttrs: newAttrs(3, 1, "mv-parent")},
		4: &netlink.Vlan{LinkAttrs: newAttrs(4, 1, "eth0.100")},
		5: &netlink.IPVlan{LinkAttrs: newAttrs(5, 6, "cycle-a")},
		6: &netlink.Macvlan{LinkAttrs: newAttrs(6, 5, "cycle-b")},
		7: &netlink.Veth{LinkAttrs: newAttrs(7, 1, "veth0")},
	}

	pciAddrs := map[string]*pciAddress{
		"eth0": {domain: "0000", bus: "01", device: "00", function: "0"},
		"eth1": {domain: "0000", bus: "01", device: "00", function: "0"},
	}
	pciAddrFn := func(ifName string) (*pciAddress, error) {
		if addr, ok := pciAddrs[ifName]; ok {
			return addr, nil
		}
		return nil, fmt.Errorf("no PCI address for %s", ifName)
	}

	crossNetnsAttrs := newAttrs(10, 1, "mv-foreign")
	crossNetnsAttrs.NetNsID = 0
	foreignVLAN := newAttrs(8, 1, "foreign-vlan")
	foreignVLAN.NetNsID = 0
	linksByIndex[8] = &netlink.Vlan{LinkAttrs: foreignVLAN}

	tests := []struct {
		name string
		link netlink.Link
		want string
	}{
		{
			name: "macvlan on first port of shared PCI function",
			link: &netlink.Macvlan{LinkAttrs: newAttrs(10, 1, "mv0")},
			want: "0000:01:00.0",
		},
		{
			name: "ipvlan on second port of shared PCI function",
			link: &netlink.IPVlan{LinkAttrs: newAttrs(11, 2, "iv0")},
			want: "0000:01:00.0",
		},
		{
			name: "nested ipvlan over macvlan",
			link: &netlink.IPVlan{LinkAttrs: newAttrs(10, 3, "iv-nested")},
			want: "0000:01:00.0",
		},
		{
			name: "macvlan over vlan subinterface",
			link: &netlink.Macvlan{LinkAttrs: newAttrs(10, 4, "mv-vlan")},
			want: "0000:01:00.0",
		},
		{
			name: "missing parent index",
			link: &netlink.IPVlan{LinkAttrs: newAttrs(10, 99, "iv-missing")},
			want: "",
		},
		{
			name: "zero parent index",
			link: &netlink.Macvlan{LinkAttrs: newAttrs(10, 0, "mv-noparent")},
			want: "",
		},
		{
			name: "cross-netns parent index is ignored",
			link: &netlink.Macvlan{LinkAttrs: crossNetnsAttrs},
			want: "",
		},
		{
			name: "cross-netns intermediate parent is ignored",
			link: &netlink.IPVlan{LinkAttrs: newAttrs(10, 8, "iv-foreign")},
			want: "",
		},
		{
			name: "parent cycle terminates",
			link: &netlink.IPVlan{LinkAttrs: newAttrs(10, 5, "iv-cycle")},
			want: "",
		},
		{
			name: "self cycle terminates",
			link: func() netlink.Link {
				self := &netlink.Macvlan{LinkAttrs: newAttrs(20, 20, "mv-self")}
				linksByIndex[20] = self
				return self
			}(),
			want: "",
		},
		{
			name: "veth peer is not treated as stacked child",
			link: &netlink.Veth{LinkAttrs: newAttrs(10, 1, "veth-peer")},
			want: "",
		},
		{
			name: "macvlan on veth does not traverse veth peer",
			link: &netlink.Macvlan{LinkAttrs: newAttrs(10, 7, "mv-on-veth")},
			want: "",
		},
		{
			name: "standalone vlan does not inherit directly",
			link: &netlink.Vlan{LinkAttrs: newAttrs(10, 1, "eth0.200")},
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveParentPCIAddress(tc.link, linksByIndex, pciAddrFn); got != tc.want {
				t.Errorf("resolveParentPCIAddress() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveParentPCIAddress_Namespaced(t *testing.T) {
	userns.Run(t, testResolveParentPCIAddress_Namespaced, syscall.CLONE_NEWNET)
}

func testResolveParentPCIAddress_Namespaced(t *testing.T) {
	for _, name := range []string{"eth0", "eth1"} {
		if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}); err != nil {
			t.Fatalf("LinkAdd(%s): %v", name, err)
		}
	}
	eth0, err := netlink.LinkByName("eth0")
	if err != nil {
		t.Fatalf("LinkByName(eth0): %v", err)
	}
	eth1, err := netlink.LinkByName("eth1")
	if err != nil {
		t.Fatalf("LinkByName(eth1): %v", err)
	}

	vlan := &netlink.Vlan{
		LinkAttrs: netlink.LinkAttrs{Name: "eth0.100", ParentIndex: eth0.Attrs().Index},
		VlanId:    100,
	}
	if err := netlink.LinkAdd(vlan); err != nil {
		t.Fatalf("LinkAdd(eth0.100): %v", err)
	}
	vlanLink, err := netlink.LinkByName("eth0.100")
	if err != nil {
		t.Fatalf("LinkByName(eth0.100): %v", err)
	}
	addMacvlanChild(t, "mv0", vlanLink.Attrs().Index)
	addIPVlanChild(t, "iv0", eth1.Attrs().Index)

	veth := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "veth0"}, PeerName: "veth1"}
	if err := netlink.LinkAdd(veth); err != nil {
		t.Fatalf("LinkAdd(veth0): %v", err)
	}
	veth0, err := netlink.LinkByName("veth0")
	if err != nil {
		t.Fatalf("LinkByName(veth0): %v", err)
	}
	addMacvlanChild(t, "mv-veth", veth0.Attrs().Index)

	links, err := netlink.LinkList()
	if err != nil {
		t.Fatalf("LinkList: %v", err)
	}
	linksByIndex := make(map[int]netlink.Link, len(links))
	linksByName := make(map[string]netlink.Link, len(links))
	for _, l := range links {
		linksByIndex[l.Attrs().Index] = l
		linksByName[l.Attrs().Name] = l
	}

	pciAddrFn := func(ifName string) (*pciAddress, error) {
		if ifName == "eth0" || ifName == "eth1" {
			return &pciAddress{domain: "0000", bus: "01", device: "00", function: "0"}, nil
		}
		return nil, fmt.Errorf("virtual %s", ifName)
	}

	for name, want := range map[string]string{
		"mv0":     "0000:01:00.0",
		"iv0":     "0000:01:00.0",
		"mv-veth": "",
		"veth0":   "",
	} {
		if got := resolveParentPCIAddress(linksByName[name], linksByIndex, pciAddrFn); got != want {
			t.Errorf("resolveParentPCIAddress(%s) = %q, want %q", name, got, want)
		}
	}
}
