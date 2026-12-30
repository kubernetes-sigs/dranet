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
	"bytes"
	"errors"
	"fmt"
	"net"

	"sigs.k8s.io/dranet/pkg/apis"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
	"sigs.k8s.io/dranet/internal/nlwrap"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

func nsAttachNetdev(hostIfName string, containerNsPAth string, interfaceConfig apis.InterfaceConfig) (*resourceapi.NetworkDeviceData, error) {
	hostDev, err := nlwrap.LinkByName(hostIfName)
	if err != nil {
		return nil, fmt.Errorf("failed to get link for interface %s: %w", hostIfName, err)
	}

	// The kernel creates no IPv6 settings below this MTU, so accept_ra cannot be
	// set. Reject it before the link is touched so the host device stays usable.
	if interfaceConfig.AcceptRA != nil && interfaceConfig.MTU == nil && hostDev.Attrs().MTU < apis.MinIPv6MTU {
		return nil, fmt.Errorf("acceptRA requires an MTU of at least %d, but %s has MTU %d and the claim sets no mtu", apis.MinIPv6MTU, hostIfName, hostDev.Attrs().MTU)
	}

	// Open the namespace before the device is touched so a missing namespace
	// leaves the host device as it was.
	containerNs, err := netns.GetFromPath(containerNsPAth)
	if err != nil {
		return nil, fmt.Errorf("failed to get container network namespace %s: %w", containerNsPAth, err)
	}
	defer containerNs.Close()

	// Devices can be renamed only when down
	if err = netlink.LinkSetDown(hostDev); err != nil {
		return nil, fmt.Errorf("failed to set %q down: %w", hostIfName, err)
	}

	attrs := hostDev.Attrs()

	// copy from netlink.LinkModify(dev) using only the parts needed
	flags := unix.NLM_F_REQUEST | unix.NLM_F_ACK
	req := nl.NewNetlinkRequest(unix.RTM_NEWLINK, flags)
	// Get a netlink socket in current namespace
	s, err := nl.GetNetlinkSocketAt(netns.None(), netns.None(), unix.NETLINK_ROUTE)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("could not get network namespace handle: %w", err), restoreHostLinkState(hostDev))
	}
	defer s.Close()

	req.Sockets = map[int]*nl.SocketHandle{
		unix.NETLINK_ROUTE: {Socket: s},
	}

	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(attrs.Index)
	req.AddData(msg)

	ifName := attrs.Name
	if interfaceConfig.Name != "" {
		ifName = interfaceConfig.Name
	}
	nameData := nl.NewRtAttr(unix.IFLA_IFNAME, nl.ZeroTerminated(ifName))
	req.AddData(nameData)

	// Configuration values
	if interfaceConfig.MTU != nil {
		ifMtu := uint32(*interfaceConfig.MTU)
		mtu := nl.NewRtAttr(unix.IFLA_MTU, nl.Uint32Attr(ifMtu))
		req.AddData(mtu)
	}

	var requestedHardwareAddr net.HardwareAddr
	if interfaceConfig.HardwareAddr != nil {
		if hardwareAddr, err := net.ParseMAC(*interfaceConfig.HardwareAddr); err == nil {
			requestedHardwareAddr = hardwareAddr
			hwaddr := nl.NewRtAttr(unix.IFLA_ADDRESS, []byte(hardwareAddr))
			req.AddData(hwaddr)
		}
	}

	if interfaceConfig.GSOMaxSize != nil {
		gsoMaxSize := uint32(*interfaceConfig.GSOMaxSize)
		gsoAttr := nl.NewRtAttr(unix.IFLA_GSO_MAX_SIZE, nl.Uint32Attr(gsoMaxSize))
		req.AddData(gsoAttr)
	}

	if interfaceConfig.GROMaxSize != nil {
		groMaxSize := uint32(*interfaceConfig.GROMaxSize)
		groAttr := nl.NewRtAttr(unix.IFLA_GRO_MAX_SIZE, nl.Uint32Attr(groMaxSize))
		req.AddData(groAttr)
	}

	if interfaceConfig.GSOIPv4MaxSize != nil {
		gsoMaxSize := uint32(*interfaceConfig.GSOIPv4MaxSize)
		gsoV4Attr := nl.NewRtAttr(unix.IFLA_GSO_IPV4_MAX_SIZE, nl.Uint32Attr(gsoMaxSize))
		req.AddData(gsoV4Attr)
	}

	if interfaceConfig.GROIPv4MaxSize != nil {
		groMaxSize := uint32(*interfaceConfig.GROIPv4MaxSize)
		groV4Attr := nl.NewRtAttr(unix.IFLA_GRO_IPV4_MAX_SIZE, nl.Uint32Attr(groMaxSize))
		req.AddData(groV4Attr)
	}

	val := nl.Uint32Attr(uint32(containerNs))
	attr := nl.NewRtAttr(unix.IFLA_NET_NS_FD, val)
	req.AddData(attr)

	_, err = req.Execute(unix.NETLINK_ROUTE, 0)
	if err != nil && !errors.Is(err, netlink.ErrDumpInterrupted) {
		moveErr := fmt.Errorf("failed to move interface %s to container namespace %s: %w", hostIfName, containerNsPAth, err)
		return nil, errors.Join(moveErr, recoverFailedMove(hostDev, containerNs, containerNsPAth, ifName, requestedHardwareAddr, interfaceConfig))
	}
	networkData, err := setupNetdevInNS(containerNs, containerNsPAth, ifName, interfaceConfig)
	if err != nil {
		// Return the device to the host so the next attempt finds it there.
		host := apis.InterfaceConfig{Name: hostIfName}
		recordHostLinkAttrs(&host, interfaceConfig, hostDev)
		return nil, errors.Join(err, nsDetachNetdevFromNS(containerNs, containerNsPAth, ifName, host))
	}
	return networkData, nil
}

// restoreHostLinkState brings a host device that was set down for the move
// back up if it was up before.
func restoreHostLinkState(hostDev netlink.Link) error {
	if hostDev.Attrs().Flags&net.FlagUp == 0 {
		return nil
	}
	if err := netlink.LinkSetUp(hostDev); err != nil {
		return fmt.Errorf("failed to set %q back up: %w", hostDev.Attrs().Name, err)
	}
	return nil
}

// recoverFailedMove returns the device to the host after a failed move request.
// The kernel changes the network namespace of the device before it applies the
// other attributes of the request, like the MTU or the name, so a request that
// fails on one of those can leave the device in the Pod namespace under its
// host name or under the requested name.
func recoverFailedMove(origHostLink netlink.Link, containerNs netns.NsHandle, containerNsPath string, requestedIfName string, requestedHardwareAddr net.HardwareAddr, interfaceConfig apis.InterfaceConfig) error {
	hostIfName := origHostLink.Attrs().Name
	if hostLink, err := nlwrap.LinkByName(hostIfName); err == nil && hostLink.Attrs().Index == origHostLink.Attrs().Index {
		return restoreHostLinkState(origHostLink)
	}

	nhNs, err := nlwrap.NewHandleAt(containerNs)
	if err != nil {
		return fmt.Errorf("could not get netlink handle in container namespace %s: %w", containerNsPath, err)
	}
	movedIfName := ""
	for _, candidateName := range []string{hostIfName, requestedIfName} {
		nsLink, err := nhNs.LinkByName(candidateName)
		if err != nil {
			continue
		}
		// The Pod namespace can have its own interface with the same name, the
		// MAC address tells which one is the device that was moved.
		nsHardwareAddr := nsLink.Attrs().HardwareAddr
		if bytes.Equal(nsHardwareAddr, origHostLink.Attrs().HardwareAddr) ||
			(requestedHardwareAddr != nil && bytes.Equal(nsHardwareAddr, requestedHardwareAddr)) {
			movedIfName = candidateName
			break
		}
	}
	nhNs.Close()
	if movedIfName == "" {
		return fmt.Errorf("interface %s not found in the host or in container namespace %s after the failed move", hostIfName, containerNsPath)
	}
	host := apis.InterfaceConfig{Name: hostIfName}
	recordHostLinkAttrs(&host, interfaceConfig, origHostLink)
	return nsDetachNetdevFromNS(containerNs, containerNsPath, movedIfName, host)
}

func setupNetdevInNS(containerNs netns.NsHandle, containerNsPath string, ifName string, interfaceConfig apis.InterfaceConfig) (*resourceapi.NetworkDeviceData, error) {
	// to avoid golang problem with goroutines we create the socket in the
	// namespace and use it directly
	nhNs, err := nlwrap.NewHandleAt(containerNs)
	if err != nil {
		return nil, fmt.Errorf("failed to get netlink handle in container namespace %s: %w", containerNsPath, err)
	}
	defer nhNs.Close()

	nsLink, err := nhNs.LinkByName(ifName)
	if err != nil {
		return nil, fmt.Errorf("link not found for interface %s on namespace %s: %w", ifName, containerNsPath, err)
	}

	if interfaceConfig.AddrGenMode != nil {
		if err := nhNs.LinkSetIP6AddrGenMode(nsLink, int(*interfaceConfig.AddrGenMode)); err != nil {
			return nil, fmt.Errorf("failed to set addrgenmode on interface %s: %w", ifName, err)
		}
	}

	// Apply before the link comes up so it never answers ARP or accepts router
	// advertisements with the wrong policy.
	if err := applyInterfaceSysctlConfig(containerNs, ifName, interfaceConfig); err != nil {
		return nil, fmt.Errorf("failed to apply sysctl configuration to interface %s in namespace %s: %w", ifName, containerNsPath, err)
	}

	networkData := &resourceapi.NetworkDeviceData{
		InterfaceName:   nsLink.Attrs().Name,
		HardwareAddress: string(nsLink.Attrs().HardwareAddr.String()),
	}

	for _, address := range interfaceConfig.Addresses {
		ip, ipnet, err := net.ParseCIDR(address)
		if err != nil {
			klog.Infof("failed to parse address %s : %v", address, err)
			continue // this should not happen since it has been already validated
		}
		err = nhNs.AddrAdd(nsLink, &netlink.Addr{IPNet: &net.IPNet{IP: ip, Mask: ipnet.Mask}})
		if err != nil {
			return nil, fmt.Errorf("failed to set up address %s on namespace %s: %w", address, containerNsPath, err)
		}
		networkData.IPs = append(networkData.IPs, address)
	}

	err = nhNs.LinkSetUp(nsLink)
	if err != nil {
		return nil, fmt.Errorf("failed to set up interface %s on namespace %s: %w", nsLink.Attrs().Name, containerNsPath, err)
	}

	return networkData, nil
}

// recordHostLinkAttrs stores in host the current MTU and hardware address of
// the host device link for each of them that podConfig changes when the device
// moves into the Pod.
func recordHostLinkAttrs(host *apis.InterfaceConfig, podConfig apis.InterfaceConfig, link netlink.Link) {
	if podConfig.MTU != nil {
		host.MTU = ptr.To(int32(link.Attrs().MTU))
	}
	if podConfig.HardwareAddr != nil && len(link.Attrs().HardwareAddr) > 0 {
		host.HardwareAddr = ptr.To(link.Attrs().HardwareAddr.String())
	}
}

// restoreHostLinkAttrs sets the MTU and hardware address recorded in host back
// on a device that returned to the host, so a claim that changed them does not
// leave them changed on the host after the Pod is gone.
func restoreHostLinkAttrs(hostDev netlink.Link, host apis.InterfaceConfig) error {
	var errorList []error
	if host.MTU != nil && hostDev.Attrs().MTU != int(*host.MTU) {
		if err := netlink.LinkSetMTU(hostDev, int(*host.MTU)); err != nil {
			errorList = append(errorList, fmt.Errorf("failed to restore MTU %d on %s: %w", *host.MTU, hostDev.Attrs().Name, err))
		}
	}
	if host.HardwareAddr != nil {
		hardwareAddr, err := net.ParseMAC(*host.HardwareAddr)
		if err != nil {
			errorList = append(errorList, fmt.Errorf("failed to parse recorded hardware address %q of %s: %w", *host.HardwareAddr, hostDev.Attrs().Name, err))
		} else if !bytes.Equal(hostDev.Attrs().HardwareAddr, hardwareAddr) {
			if err := netlink.LinkSetHardwareAddr(hostDev, hardwareAddr); err != nil {
				errorList = append(errorList, fmt.Errorf("failed to restore hardware address %s on %s: %w", hardwareAddr, hostDev.Attrs().Name, err))
			}
		}
	}
	return errors.Join(errorList...)
}

// nsDetachNetdev returns devName from the Pod namespace to the host. host
// holds the host name of the device and the host settings to restore.
func nsDetachNetdev(containerNsPAth string, devName string, host apis.InterfaceConfig) error {
	containerNs, err := netns.GetFromPath(containerNsPAth)
	if err != nil {
		return fmt.Errorf("could not get network namespace from path %s for network device %s : %w", containerNsPAth, devName, err)
	}
	defer containerNs.Close()
	return nsDetachNetdevFromNS(containerNs, containerNsPAth, devName, host)
}

func nsDetachNetdevFromNS(containerNs netns.NsHandle, containerNsPath string, devName string, host apis.InterfaceConfig) error {
	outName := host.Name
	// to avoid golang problem with goroutines we create the socket in the
	// namespace and use it directly
	nhNs, err := nlwrap.NewHandleAt(containerNs)
	if err != nil {
		return fmt.Errorf("could not get network namespace handle: %w", err)
	}
	defer nhNs.Close()

	nsLink, err := nhNs.LinkByName(devName)
	if err != nil {
		return fmt.Errorf("link not found for interface %s on namespace %s: %w", devName, containerNsPath, err)
	}

	// set the device down to avoid network conflicts
	// when it is restored to the original namespace
	err = nhNs.LinkSetDown(nsLink)
	if err != nil {
		return fmt.Errorf("failed to set %q down: %w", devName, err)
	}

	attrs := nsLink.Attrs()
	// restore the original name if it was renamed
	if nsLink.Attrs().Alias != "" {
		attrs.Name = nsLink.Attrs().Alias
	}

	rootNs, err := netns.Get()
	if err != nil {
		return fmt.Errorf("failed to get root network namespace: %w", err)
	}
	defer rootNs.Close()

	s, err := nl.GetNetlinkSocketAt(containerNs, rootNs, unix.NETLINK_ROUTE)
	if err != nil {
		return fmt.Errorf("could not get network namespace handle: %w", err)
	}
	defer s.Close()
	// copy from netlink.LinkModify(dev) using only the parts needed
	flags := unix.NLM_F_REQUEST | unix.NLM_F_ACK
	req := nl.NewNetlinkRequest(unix.RTM_NEWLINK, flags)
	req.Sockets = map[int]*nl.SocketHandle{
		unix.NETLINK_ROUTE: {Socket: s},
	}
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(attrs.Index)
	req.AddData(msg)

	ifName := attrs.Name
	if outName != "" {
		ifName = outName
	}
	nameData := nl.NewRtAttr(unix.IFLA_IFNAME, nl.ZeroTerminated(ifName))
	req.AddData(nameData)

	val := nl.Uint32Attr(uint32(rootNs))
	attr := nl.NewRtAttr(unix.IFLA_NET_NS_FD, val)
	req.AddData(attr)

	_, err = req.Execute(unix.NETLINK_ROUTE, 0)
	if err != nil {
		return fmt.Errorf("failed to move interface %s to root namespace: %w", devName, err)
	}

	// Set up the interface in case host network workloads depend on it
	hostDev, err := nlwrap.LinkByName(ifName)
	if err != nil {
		return fmt.Errorf("failed to get link for interface %s: %w", ifName, err)
	}

	// The device is down here, which some drivers require to change the
	// hardware address. A failure leaves the device usable, so it is only logged.
	if err := restoreHostLinkAttrs(hostDev, host); err != nil {
		klog.Errorf("Failed to restore the host settings of %s: %v", ifName, err)
	}

	if err = netlink.LinkSetUp(hostDev); err != nil {
		return fmt.Errorf("failed to set %q up: %w", ifName, err)
	}
	return nil
}
