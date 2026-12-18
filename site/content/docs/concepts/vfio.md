---
title: "VFIO"
date: 2026-11-14T00:00:00Z
---

By default DRANET gives a Pod the network interface of the allocated device: it
moves the netdev into the Pod's network namespace. A claim with a `vfio` config
gets the whole PCI function instead. DRANET binds the function to `vfio-pci`
and adds the VFIO character devices to the Pod's containers, so a process in
the Pod, for example a VMM or a DPDK application, can drive the function
directly. When the claim is released, DRANET binds the original driver back.

### Requirements

* An IOMMU on the node (for example `intel_iommu=on` or `amd_iommu=on`) and the
  `vfio-pci` module loaded. DRANET does not load kernel modules.
* The checkpoint database (`--db-path`) on a host path, as in the default
  deployment, so the original driver of each function survives a daemon restart.
  With `--db-path` empty, DRANET refuses `vfio` claims during prepare. Other
  claims are not affected.

### Device model

There is one device per PCI function, published while the function is on its
kernel driver with all its usual attributes. A function that can be bound to
`vfio-pci` safely also gets `dra.net/vfio: true`. The attribute is omitted on
the other functions, like `dra.net/isSriovVf`, so selectors check it with
`has()`. DRANET publishes it only when all of the following hold:

| Condition | Why |
|---|---|
| `vfio-pci` is loaded. | Without it the bind cannot succeed. |
| The function has an IOMMU group, and every other member of the group is unbound or on `pcieport` or `pci-stub`. | A group can only be handed out whole, and a claim cannot ask for several functions as one unit. |
| The function is not a PF with VFs. | Rebinding the PF removes every VF, including ones held by other claims. |
| Its network interface is not part of a bond, bridge, VLAN or other stacked device in the host network namespace. | Rebinding would remove the interface from under the stacked device. A macvlan or ipvlan already moved into another Pod is not seen. |
| Its network interface has no host IP addresses. | Rebinding would cut the node's own connectivity. Interfaces that hold a default route of the node's IP families are not published at all. |

Functions that are already bound to `vfio-pci` when DRANET scans them are not
published, as before. DRANET never rebinds a function for which it has no
record, because it would not know which driver to bind back.

### Lifecycle

| Step | What DRANET does |
|---|---|
| Prepare | Checks the conditions above again. Writes the currently bound driver to the checkpoint. Then sets `driver_override=vfio-pci`, unbinds the function and probes it, and confirms it is bound to `vfio-pci`. Records `/dev/vfio/<group>` and `/dev/vfio/vfio`. |
| CreateContainer | Adds the recorded character devices to each container, the same way as the RDMA character devices. |
| RunPodSandbox | Reports the `Ready` condition with reason `VFIODeviceReady` and writes the device metadata file. There is no network namespace work. |
| Unprepare | For each function the claim got through VFIO, sets `driver_override` to the recorded driver, unbinds the function and probes it, confirms it is back on that driver, and clears the override. The functions of the Pod's other claims stay bound until those claims are unprepared. |

The override is written before the unbind and kept for the life of the claim,
so nothing that probes the function in between can bind it back to its kernel
driver. Naming the original driver in the override during unprepare also binds
a VF whose PF has `sriov_drivers_autoprobe` disabled, which the kernel probes
only through `driver_override`.

### Restarts and failures

| Situation | Behavior |
|---|---|
| DRANET restarts during prepare | The checkpoint already has the original driver. kubelet retries the prepare. Unless the function is already on `vfio-pci`, DRANET checks the conditions again before it completes the bind. |
| DRANET restarts while the claim is allocated | The record is kept in the checkpoint. The next unprepare binds the original driver back. |
| The node reboots while the claim is allocated | The function comes back on its kernel driver. When kubelet prepares the claim again, DRANET checks the conditions again, binds the function to `vfio-pci` and records the character devices anew. |
| The bind fails, for example because the IOMMU is disabled | DRANET binds the original driver back as in unprepare and removes the record. Prepare fails with a `ClaimPrepareFailed` event. |
| Binding the original driver back fails | DRANET keeps the record and returns the error. A failed prepare is retried by kubelet, and the unprepare of the claim binds the driver back. |
| The PF driver is reloaded or the VF count changes while allocated | The function no longer exists. The workload loses it, and DRANET drops the record without trying to restore it. |
| A condition no longer holds between allocation and prepare | Prepare fails. Recreate the Pod to get a new allocation. |
| DRANET is downgraded to a version without VFIO support while claims are allocated | The older version does not know the record, so the function stays on `vfio-pci` after release. Release the claims before downgrading. |

### The ResourceSlice while a claim is allocated

After the bind, the function is on `vfio-pci`, so the next scan drops it from
the ResourceSlice, in the same way a netdev moved into a Pod loses its
attributes. With the `PersistentResourceSliceAttributes` feature gate, DRANET
keeps publishing it from the snapshot taken during prepare, before the bind.
Scheduling is not affected either way: the scheduler does not look up an
allocated device again.

### Selecting devices

An administrator can create a DeviceClass for VFIO, so users only pick the class:

```yaml
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: dranet-vfio
spec:
  selectors:
  - cel:
      expression: device.driver == "dra.net" && has(device.attributes["dra.net"].vfio) && device.attributes["dra.net"].vfio == true
  config:
  - opaque:
      driver: dra.net
      parameters:
        vfio: {}
```

Before allocation the function is on its kernel driver, so claims can still
select on attributes such as `dra.net/ifName`, `dra.net/rdma`,
`resource.kubernetes.io/numaNode` or `resource.kubernetes.io/pcieRoot`.
`dra.net/rdma` describes the hardware: a function given through VFIO gets no
RDMA character devices on the host side.

### PCI address in the workload

The Pod gets no network interface, so the workload needs the PCI address of
the function it got. DRANET writes it to the device metadata file in each
container, as the `resource.kubernetes.io/pciBusID` attribute of the device.
The file and its paths are described in
[In-Container Device Metadata](/docs/concepts/interface-status/#in-container-device-metadata-kep-5304).

### Not supported

* Creating VFs or changing `sriov_numvfs`.
* PF-side VF settings such as MAC address, VLAN, trust or rate limits.
* Functions bound to `vfio-pci` before DRANET scans them.
* VFIO no-IOMMU mode (`vfio.enable_unsafe_noiommu_mode`): functions have no
  IOMMU group before the bind, so `dra.net/vfio` is not published.
* The iommufd interface: DRANET adds only `/dev/vfio/<group>` and
  `/dev/vfio/vfio` to the containers, not `/dev/vfio/devices/vfioN` or
  `/dev/iommu`.
* User-space drivers other than `vfio-pci`.
* Pods using the host network.

An example is in [examples/vfio](https://github.com/kubernetes-sigs/dranet/tree/main/examples/vfio).
