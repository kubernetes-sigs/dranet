---
title: "Topology-Aware Scheduling and Queueing with Kueue"
date: 2026-12-15T00:00:00Z
---

Multi-node AI and HPC jobs need two layers of placement working together.
DRANET selects and attaches the right network interfaces inside each node
through Dynamic Resource Allocation (DRA), such as RDMA NICs aligned with local
GPUs. A cluster scheduler still needs to place all Pods of a job on nodes that
sit close together in the East-West network fabric, such as under the same leaf
switch or block, and queue excess jobs when capacity is full.

[Kueue](https://kueue.sigs.k8s.io/) is a Kubernetes-native job queueing system
with built-in [Topology-Aware Scheduling (TAS)](https://kueue.sigs.k8s.io/docs/concepts/topology_aware_scheduling/)
and [DRA support](https://kueue.sigs.k8s.io/docs/concepts/dynamic_resource_allocation/).
Pairing Kueue with DRANET lets you enforce multi-level fabric locality,
required or preferred placement, team quotas, and queueing on standard
Kubernetes clusters without enabling alpha Kubernetes `PodGroup` gates.

This page explains how Kueue and DRANET interact, shows how to configure Kueue
for both quota-managed and companion (`allocationMode: All`) network devices,
and walks through a local `kind` lab using DRANET virtual interfaces.

## How Kueue and DRANET work together

Kueue and DRANET operate at complementary layers and meet through standard
Kubernetes resources:

| Layer | Component | Responsibility |
|---|---|---|
| Fabric discovery | Cloud provider or [Topograph](/docs/user/topograph-node-labels/) | Writes hierarchical topology labels onto Kubernetes Nodes (for example, block, spine, and leaf). |
| Queueing and inter-node placement | Kueue | Enforces team quotas, queues excess workloads, selects a topology domain that fits the job, and optionally checks per-node DRA device availability before admitting. |
| Intra-node device selection and plumbing | `kube-scheduler` + DRANET | Allocates matching NICs from each node's `ResourceSlice` objects and attaches them into the Pod network namespace via Kubelet DRA and NRI. |

### Topology label sources

Kueue reads node topology from a cluster-scoped `Topology` resource listing
node label keys from coarsest to finest, typically ending with
`kubernetes.io/hostname`. Any source that writes consistent tree-shaped labels
works:

| Environment | Typical node labels (coarsest to finest) | Notes |
|---|---|---|
| Google Cloud (GKE) | `cloud.google.com/gce-topology-block`, `cloud.google.com/gce-topology-subblock`, `cloud.google.com/gce-topology-host` | Pair with [GKE and GPUDirect RDMA with DRA](/docs/user/gke-rdma/). |
| Amazon EKS | `topology.k8s.aws/network-node-layer-1`, `topology.k8s.aws/network-node-layer-2`, `topology.k8s.aws/network-node-layer-3` (plus `layer-4` on some GPU instance families) | Pair with [AWS EKS with GPUDirect and EFA](/docs/user/aws-eks-efa/). |
| Topograph (multi-cloud or on-prem) | `fabric.topograph.run/tier-1`, `fabric.topograph.run/tier-0` | Standardizes labels across clouds and fabrics; see [Topograph node labels](/docs/user/topograph-node-labels/). |

Every node matched by a TAS-enabled `ResourceFlavor` must carry all label keys
defined in the referenced `Topology`. Kueue excludes nodes missing any level
label from TAS capacity calculations.

### Accounting for DRANET devices in Kueue

When a Pod references a DRANET `ResourceClaimTemplate`, Kueue supports two
configuration patterns depending on how your cluster meters NICs:

| Pattern | When to use | Kueue configuration | Feature state |
|---|---|---|---|
| Quota-managed NICs (`allocationMode: ExactCount`) | Shared nodes where Pods request a fixed number of NICs (for example, 1 or 4 RDMA NICs per Pod) and you want NIC budgets in `ClusterQueue`. | Map the `DeviceClass` to a logical resource in `resources.deviceClassMappings` and list it in `ClusterQueue`. | Beta (enabled by default) |
| Companion NICs (`allocationMode: All`) | Dedicated multi-NIC nodes where Kueue meters accelerators (such as `nvidia.com/gpu`) and each Pod claims every RDMA NIC on its node. | Enable `KueueDRAExcludeDeviceClasses` and list the companion `DeviceClass` in `resources.excludeDeviceClassNames`. | Alpha (opt-in) |

By default, Kueue checks quota totals across the cluster and relies on node
labels and standard resource requests (`cpu`, `memory`, `nvidia.com/gpu`)
during TAS placement. To have Kueue also simulate each node's DRANET
`ResourceSlice` availability before admitting a Workload, enable the alpha
`KueueDRADeviceFeasibility` feature gate.

## Requirements

- Kubernetes 1.34 or later (where `resource.k8s.io/v1` DRA is GA and enabled by
  default).
- DRANET installed as described in the [quick start](/docs/quick-start/).
- Nodes labeled with your fabric topology hierarchy.
- `kubectl` and `helm`.

## Configure Kueue for DRANET and TAS

The manifests below use generic fabric labels (`topology.example.com/spine` and
`topology.example.com/leaf`). Replace them with the labels from your cloud
provider or Topograph.

### Define the DRANET DeviceClass and ResourceClaimTemplate

Create a `DeviceClass` that selects RDMA-capable interfaces advertised by
DRANET, and a `ResourceClaimTemplate` requesting one RDMA NIC per Pod:

```yaml
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: rdma.dra.net
spec:
  selectors:
  - cel:
      expression: device.driver == "dra.net"
  - cel:
      expression: 'has(device.attributes["dra.net"].rdma) && device.attributes["dra.net"].rdma'
---
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: rdma-nic
  namespace: default
spec:
  spec:
    devices:
      requests:
      - name: nic
        exactly:
          deviceClassName: rdma.dra.net
          count: 1
```

### Install Kueue with DRANET mappings

Write a Helm values file that maps `rdma.dra.net` to a logical quota resource
(`dra.net/rdma`) using `managerConfig.structuredOverrides`. Enabling
`KueueDRADeviceFeasibility` lets TAS check per-node DRANET `ResourceSlice`
capacity before admitting Pods:

```yaml
# kueue-values.yaml
controllerManager:
  featureGates:
  - name: KueueDRADeviceFeasibility
    enabled: true
managerConfig:
  structuredOverrides:
    resources:
      deviceClassMappings:
      - name: dra.net/rdma
        deviceClassNames:
        - rdma.dra.net
```

Install Kueue with Helm:

```sh
helm install kueue oci://registry.k8s.io/kueue/charts/kueue \
  --version="0.21.0" \
  --create-namespace --namespace=kueue-system \
  --values kueue-values.yaml \
  --wait
```

Upgrading through Helm rolls `deployment/kueue-controller-manager`
automatically via its configuration checksum annotation. If you edit the
configuration `ConfigMap` directly instead, run
`kubectl rollout restart deployment/kueue-controller-manager -n kueue-system`
so the controller loads the updated mappings.

#### Alternative: companion NICs with `allocationMode: All`

Kueue rejects `allocationMode: All` for quota-mapped `DeviceClass` entries
because it needs a fixed per-Pod count for quota accounting. On dedicated GPU
nodes where Kueue budgets accelerators (such as `nvidia.com/gpu`) and every Pod
claims all RDMA NICs on its node with `allocationMode: All`, exclude the DRANET
`DeviceClass` from quota instead of mapping it. The `DeviceClass` object must
still exist in the cluster, must not appear in both `deviceClassMappings` and
`excludeDeviceClassNames`, and must be removed from `excludeDeviceClassNames`
before disabling `KueueDRAExcludeDeviceClasses`:

```yaml
# kueue-values-companion.yaml
controllerManager:
  featureGates:
  - name: KueueDRAExcludeDeviceClasses
    enabled: true
  - name: KueueDRADeviceFeasibility
    enabled: true
managerConfig:
  structuredOverrides:
    resources:
      excludeDeviceClassNames:
      - rdma.dra.net
```

With `KueueDRAExcludeDeviceClasses` enabled, Kueue skips quota accounting for
`rdma.dra.net` and accepts `allocationMode: All`. With
`KueueDRADeviceFeasibility` also enabled and `kubernetes.io/hostname` as the
lowest `Topology` level, TAS still simulates those claims per node so two
`allocationMode: All` Pods are not placed on the same node.

### Create the Topology, ResourceFlavor, and queues

Define the fabric hierarchy in a `Topology` object, bind it to a
`ResourceFlavor` selecting your RDMA-capable nodes, and budget `dra.net/rdma`
in a `ClusterQueue`:

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: Topology
metadata:
  name: fabric-topology
spec:
  levels:
  - nodeLabel: topology.example.com/spine
  - nodeLabel: topology.example.com/leaf
  - nodeLabel: kubernetes.io/hostname
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ResourceFlavor
metadata:
  name: rdma-flavor
spec:
  nodeLabels:
    workload-pool: rdma-workers
  topologyName: fabric-topology
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: rdma-cluster-queue
spec:
  namespaceSelector: {}
  resourceGroups:
  - coveredResources: ["cpu", "memory", "dra.net/rdma"]
    flavors:
    - name: rdma-flavor
      resources:
      - name: cpu
        nominalQuota: "64"
      - name: memory
        nominalQuota: 256Gi
      - name: dra.net/rdma
        nominalQuota: "8"
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: LocalQueue
metadata:
  name: rdma-queue
  namespace: default
spec:
  clusterQueue: rdma-cluster-queue
```

For production GPU clusters, also include your GPU resource (for example,
`nvidia.com/gpu`) in `coveredResources` and `resources`, and add any required
GPU node `tolerations` to `ResourceFlavor.spec.tolerations`.

### Submit a topology-aware Job

Target the `LocalQueue` with `kueue.x-k8s.io/queue-name` and request leaf-level
co-location with `kueue.x-k8s.io/podset-required-topology`. Each Pod claims one
RDMA NIC from `rdma-nic`:

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: train-required-leaf
  namespace: default
  labels:
    kueue.x-k8s.io/queue-name: rdma-queue
spec:
  parallelism: 2
  completions: 2
  completionMode: Indexed
  template:
    metadata:
      labels:
        app: train-required-leaf
      annotations:
        kueue.x-k8s.io/podset-required-topology: topology.example.com/leaf
    spec:
      restartPolicy: Never
      resourceClaims:
      - name: nic
        resourceClaimTemplateName: rdma-nic
      containers:
      - name: worker
        image: <your-nccl-image>
        resources:
          requests:
            cpu: "1"
            memory: 2Gi
          claims:
          - name: nic
```

Kueue admits the Job only when a single leaf domain has enough quota and free
nodes (and, with `KueueDRADeviceFeasibility`, enough free DRANET devices) to
place both Pods. If you want a larger Job to prefer a single leaf but fall back
to the parent spine when no single leaf fits, replace
`kueue.x-k8s.io/podset-required-topology` with
`kueue.x-k8s.io/podset-preferred-topology`:

```yaml
annotations:
  kueue.x-k8s.io/podset-preferred-topology: topology.example.com/leaf
```

Check admission status and Pod placement:

```sh
kubectl get workloads -n default
kubectl get pods -l app=train-required-leaf -o wide
```

## Intra-node GPU and NIC alignment

Kueue TAS solves inter-node placement (which nodes in the fabric run your job).
Inside each node, you can pair a GPU and an RDMA NIC on the same PCIe root
complex in a single `ResourceClaimTemplate` using a DRA `matchAttribute`
constraint, as shown in [GKE with NVIDIA DRA and DRANET](/docs/user/nvidia-dranet/):

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: gpu-and-rdma-aligned
  namespace: default
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: gpu.nvidia.com
          count: 1
      - name: nic
        exactly:
          deviceClassName: rdma.dra.net
          count: 1
      constraints:
      - matchAttribute: resource.kubernetes.io/pcieRoot
```

Every `DeviceClass` referenced in the `ResourceClaimTemplate` must be accounted
for in Kueue's configuration: map `gpu.nvidia.com` in
`resources.deviceClassMappings` (and cover its logical resource in
`ClusterQueue`) alongside `rdma.dra.net`, or map `gpu.nvidia.com` while placing
`rdma.dra.net` in `resources.excludeDeviceClassNames`. Otherwise Kueue rejects
the Workload as inadmissible for an unmapped `DeviceClass`.

Kueue counts quota for every mapped request in the template and passes
`constraints` (`matchAttribute`) through to `kube-scheduler`. When
`KueueDRADeviceFeasibility` is enabled, Kueue passes the full
`ResourceClaimSpec` into the DRA allocator during TAS placement, so nodes that
cannot satisfy the `matchAttribute` constraint are excluded as `draNoFit`
before admission. Without `KueueDRADeviceFeasibility`, Kueue checks only total
quota and relies on `kube-scheduler` to enforce `matchAttribute` at binding
time.

For multi-socket NUMA alignment benchmarks using DRANET attributes, see
[Distributed Training with NUMA-aligned GPUs and NICs](/docs/user/distributed-training/).

## Try it locally on kind

You can test the full Kueue TAS + DRANET workflow locally without GPUs, RDMA
hardware, or a cloud account (you need `kind`, `docker`, `kubectl`, and `helm`).
This walkthrough creates a 4-worker `kind` cluster with one virtual `dummy`
interface (`rdma-sim0`) per worker, groups the workers into two leaves under one
spine, and runs three scenarios:

```text
          spine-1
         /       \
     leaf-a     leaf-b
     |    |     |    |
    w1   w2    w3   w4   (each worker has 1 DRANET device: rdma-sim0)
```

### Create the kind cluster

Save the cluster configuration as `kind-config.yaml` and create the cluster:

```yaml
# kind-config.yaml
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
name: kueue-dranet
nodes:
- role: control-plane
  image: kindest/node:v1.37.0
- role: worker
  image: kindest/node:v1.37.0
- role: worker
  image: kindest/node:v1.37.0
- role: worker
  image: kindest/node:v1.37.0
- role: worker
  image: kindest/node:v1.37.0
```

```sh
kind create cluster --config kind-config.yaml
```

### Add simulated NICs and topology labels

Create a `dummy` interface named `rdma-sim0` on each worker node so DRANET
advertises one claimable network interface per worker, then apply the spine,
leaf, and pool labels:

```sh
for node in kueue-dranet-worker kueue-dranet-worker2 kueue-dranet-worker3 kueue-dranet-worker4; do
  docker exec "$node" ip link add rdma-sim0 type dummy
  docker exec "$node" ip link set rdma-sim0 up
  kubectl label node "$node" workload-pool=rdma-workers topology.example.com/spine=spine-1
done

kubectl label node kueue-dranet-worker kueue-dranet-worker2 topology.example.com/leaf=leaf-a
kubectl label node kueue-dranet-worker3 kueue-dranet-worker4 topology.example.com/leaf=leaf-b
```

Verify the node labels:

```sh
kubectl get nodes -L topology.example.com/spine,topology.example.com/leaf
```

The output is similar to:

```text
NAME                         STATUS   ROLES           AGE   VERSION   SPINE     LEAF
kueue-dranet-control-plane   Ready    control-plane   1m    v1.37.0
kueue-dranet-worker          Ready    <none>          1m    v1.37.0   spine-1   leaf-a
kueue-dranet-worker2         Ready    <none>          1m    v1.37.0   spine-1   leaf-a
kueue-dranet-worker3         Ready    <none>          1m    v1.37.0   spine-1   leaf-b
kueue-dranet-worker4         Ready    <none>          1m    v1.37.0   spine-1   leaf-b
```

### Install DRANET and create the simulated DeviceClass

Install DRANET with Helm, enabling
[`PersistentResourceSliceAttributes`](/docs/user/feature-gates/#persistentresourcesliceattributes)
so `rdma-sim0` (a non-PCI virtual interface matched by `dra.net/ifName`) stays
visible in `ResourceSlice` objects while allocated to a Pod:

```sh
helm install -n kube-system dranet oci://registry.k8s.io/networking/charts/dranet \
  --version v1.6.0 \
  --set "args.featureGates=PersistentResourceSliceAttributes=true" \
  --wait
```

Confirm that DRANET published `ResourceSlice` objects containing `rdma-sim0`:

```sh
kubectl get resourceslices
```

Create a `DeviceClass` and `ResourceClaimTemplate` that match `rdma-sim0`:

```sh
kubectl apply -f - <<'EOF'
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: sim.dra.net
spec:
  selectors:
  - cel:
      expression: device.driver == "dra.net"
  - cel:
      expression: 'has(device.attributes["dra.net"].ifName) && device.attributes["dra.net"].ifName == "rdma-sim0"'
---
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: sim-nic
  namespace: default
spec:
  spec:
    devices:
      requests:
      - name: nic
        exactly:
          deviceClassName: sim.dra.net
          count: 1
EOF
```

### Install Kueue and configure topology and queues

Install Kueue mapping `sim.dra.net` to `dra.net/sim-nic` and enabling
`KueueDRADeviceFeasibility` so TAS knows each worker has exactly one `rdma-sim0`
device (one Pod per worker):

```sh
cat <<'EOF' > kueue-kind-values.yaml
controllerManager:
  featureGates:
  - name: KueueDRADeviceFeasibility
    enabled: true
managerConfig:
  structuredOverrides:
    resources:
      deviceClassMappings:
      - name: dra.net/sim-nic
        deviceClassNames:
        - sim.dra.net
EOF

helm install kueue oci://registry.k8s.io/kueue/charts/kueue \
  --version="0.21.0" \
  --create-namespace --namespace=kueue-system \
  --values kueue-kind-values.yaml \
  --wait
```

Create the `Topology`, `ResourceFlavor`, `ClusterQueue` (4 `dra.net/sim-nic`
devices total), and `LocalQueue`:

```sh
kubectl apply -f - <<'EOF'
apiVersion: kueue.x-k8s.io/v1beta2
kind: Topology
metadata:
  name: fabric-topology
spec:
  levels:
  - nodeLabel: topology.example.com/spine
  - nodeLabel: topology.example.com/leaf
  - nodeLabel: kubernetes.io/hostname
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ResourceFlavor
metadata:
  name: rdma-flavor
spec:
  nodeLabels:
    workload-pool: rdma-workers
  topologyName: fabric-topology
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: rdma-cluster-queue
spec:
  namespaceSelector: {}
  resourceGroups:
  - coveredResources: ["cpu", "memory", "dra.net/sim-nic"]
    flavors:
    - name: rdma-flavor
      resources:
      - name: cpu
        nominalQuota: "16"
      - name: memory
        nominalQuota: 16Gi
      - name: dra.net/sim-nic
        nominalQuota: "4"
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: LocalQueue
metadata:
  name: rdma-queue
  namespace: default
spec:
  clusterQueue: rdma-cluster-queue
EOF
```

### Scenario A: required leaf placement with DRANET attachment

Submit a 2-Pod Job requiring all Pods under the same leaf. Because each worker
has only one `rdma-sim0` interface, `KueueDRADeviceFeasibility` ensures Kueue
places one Pod per worker inside a single leaf:

```sh
kubectl apply -f - <<'EOF'
apiVersion: batch/v1
kind: Job
metadata:
  name: job-leaf-2pods
  namespace: default
  labels:
    kueue.x-k8s.io/queue-name: rdma-queue
spec:
  parallelism: 2
  completions: 2
  completionMode: Indexed
  template:
    metadata:
      labels:
        app: job-leaf-2pods
      annotations:
        kueue.x-k8s.io/podset-required-topology: topology.example.com/leaf
    spec:
      restartPolicy: Never
      resourceClaims:
      - name: nic
        resourceClaimTemplateName: sim-nic
      containers:
      - name: worker
        image: registry.k8s.io/e2e-test-images/agnhost:2.54
        args: ["pause"]
        resources:
          requests:
            cpu: "100m"
            memory: 64Mi
          claims:
          - name: nic
EOF
```

Wait for both Pods to become ready, check their placement, and inspect the
attached `rdma-sim0` interface inside one of the Pods:

```sh
kubectl wait --for=jsonpath='{.status.ready}'=2 job/job-leaf-2pods --timeout=120s
kubectl get pods -l app=job-leaf-2pods -o wide
kubectl exec "$(kubectl get pod -l app=job-leaf-2pods -o jsonpath='{.items[0].metadata.name}')" -- ip link show rdma-sim0
```

Both Pods land on either `kueue-dranet-worker` and `kueue-dranet-worker2`
(`leaf-a`), or `kueue-dranet-worker3` and `kueue-dranet-worker4` (`leaf-b`),
and `ip link show rdma-sim0` confirms DRANET moved the interface into the Pod
network namespace.

Delete `job-leaf-2pods` before the next scenario so both `ResourceClaim`
objects are released and the `rdma-sim0` interfaces return to the host nodes:

```sh
kubectl delete job job-leaf-2pods
kubectl wait --for=delete pod -l app=job-leaf-2pods --timeout=60s
kubectl wait --for=delete resourceclaim --all -n default --timeout=60s
```

### Scenario B: queueing when a required leaf cannot fit

With all four workers and all four `rdma-sim0` devices free, submit a 3-Pod Job
requiring a single leaf. Each leaf has only two workers (and two `rdma-sim0`
devices), so no single leaf can fit three Pods:

```sh
kubectl apply -f - <<'EOF'
apiVersion: batch/v1
kind: Job
metadata:
  name: job-leaf-3pods-required
  namespace: default
  labels:
    kueue.x-k8s.io/queue-name: rdma-queue
spec:
  parallelism: 3
  completions: 3
  completionMode: Indexed
  template:
    metadata:
      labels:
        app: job-leaf-3pods-required
      annotations:
        kueue.x-k8s.io/podset-required-topology: topology.example.com/leaf
    spec:
      restartPolicy: Never
      resourceClaims:
      - name: nic
        resourceClaimTemplateName: sim-nic
      containers:
      - name: worker
        image: registry.k8s.io/e2e-test-images/agnhost:2.54
        args: ["pause"]
        resources:
          requests:
            cpu: "100m"
            memory: 64Mi
          claims:
          - name: nic
EOF
```

Inspect the Workload, its status condition, and Pods:

```sh
kubectl get workloads -n default
kubectl describe workloads -n default
kubectl get pods -l app=job-leaf-3pods-required
```

Even though the cluster has four free `rdma-sim0` devices and enough quota,
Kueue holds the Job suspended in the queue (`ADMITTED: False`) and creates zero
Pending Pods. `kubectl describe workloads` reports
`QuotaReserved=False (TopologyPlacementFailed)` with a message showing that
`fabric-topology` allows fitting only 2 out of 3 pods inside a single
`topology.example.com/leaf` domain.

### Scenario C: soft fallback across leaves with preferred topology

Delete the queued Job from Scenario B and submit a 3-Pod Job using
`podset-preferred-topology`:

```sh
kubectl delete job job-leaf-3pods-required

kubectl apply -f - <<'EOF'
apiVersion: batch/v1
kind: Job
metadata:
  name: job-leaf-3pods-preferred
  namespace: default
  labels:
    kueue.x-k8s.io/queue-name: rdma-queue
spec:
  parallelism: 3
  completions: 3
  completionMode: Indexed
  template:
    metadata:
      labels:
        app: job-leaf-3pods-preferred
      annotations:
        kueue.x-k8s.io/podset-preferred-topology: topology.example.com/leaf
    spec:
      restartPolicy: Never
      resourceClaims:
      - name: nic
        resourceClaimTemplateName: sim-nic
      containers:
      - name: worker
        image: registry.k8s.io/e2e-test-images/agnhost:2.54
        args: ["pause"]
        resources:
          requests:
            cpu: "100m"
            memory: 64Mi
          claims:
          - name: nic
EOF
```

Wait for all three Pods to become ready and check placement:

```sh
kubectl wait --for=jsonpath='{.status.ready}'=3 job/job-leaf-3pods-preferred --timeout=120s
kubectl get pods -l app=job-leaf-3pods-preferred -o wide
```

Because no single leaf has three free devices, Kueue falls back to the parent
`spine-1` level and admits all three Pods across `leaf-a` and `leaf-b` (one Pod
per worker, each receiving its own `rdma-sim0` interface).

### Clean up

Delete the `kind` cluster when finished:

```sh
kind delete cluster --name kueue-dranet
```

## Limits

- **`ResourceClaimTemplate` only:** Kueue supports DRA claims referenced via
  `resourceClaimTemplateName`. Direct `resourceClaimName` references in Pod
  specs are not supported and leave the Workload inadmissible.
- **Alpha feature gates:** `KueueDRADeviceFeasibility` and
  `KueueDRAExcludeDeviceClasses` are alpha gates (disabled by default). Review
  the [Kueue DRA concepts and limitations](https://kueue.sigs.k8s.io/docs/concepts/dynamic_resource_allocation/#limitations)
  before enabling them in production.
- **Hostname level for per-node device tracking:** Keep
  `kubernetes.io/hostname` as the lowest level in `Topology.spec.levels` so
  `KueueDRADeviceFeasibility` can track devices reserved by admitted Pods before
  `kube-scheduler` binds them.
- **DRANET `PersistentResourceSliceAttributes` for preemption and CEL
  selectors:** By default, once DRANET moves a network interface into a Pod
  network namespace, host rescans strip interface- and cloud-derived attributes
  (such as `dra.net/ifName`, `dra.net/mac`, `dra.net/ipv4`, and
  `gce.dra.net/networkName`) from the `ResourceSlice` (and omit non-PCI virtual
  devices while in use). If you combine Kueue preemption or
  `ResourceClaimTemplate` / `DeviceClass` CEL selectors on those attributes
  with DRANET, enable DRANET's alpha
  [`PersistentResourceSliceAttributes`](/docs/user/feature-gates/#persistentresourcesliceattributes)
  feature gate (for example,
  `--set "args.featureGates=PersistentResourceSliceAttributes=true"` in Helm)
  so Kueue continues to see allocated devices and their attributes during
  scheduling and preemption simulations.
- **Safety net without device feasibility:** If you run without
  `KueueDRADeviceFeasibility`, keep Kueue's
  [WaitForPodsReady](https://kueue.sigs.k8s.io/docs/tasks/manage/setup_wait_for_pods_ready/)
  enabled (enabled by default with a 30-minute timeout) and tune
  `waitForPodsReady.timeout` to a shorter duration if needed so a Workload
  whose Pods stay Pending due to unavailable NICs is evicted and requeued
  instead of holding quota indefinitely.
- **Simulated `dummy` interfaces on `kind`:** On a clean Pod stop, DRANET moves
  `rdma-sim0` back to the host network namespace. If a Pod is force-deleted and
  its network namespace disappears first, recreate the interface on that worker
  with `docker exec <node> ip link add rdma-sim0 type dummy && docker exec <node> ip link set rdma-sim0 up`.
- **Tree-shaped topology assumption:** Kueue TAS models fabric locality as a
  hierarchy of node labels. Non-tree fabrics (such as Dragonfly inter-group
  link capacity) and dynamic intra-node rail or NVLink clique membership are
  separate from node-label TAS and are handled through device attributes or
  dedicated topology layers.
