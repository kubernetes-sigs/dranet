---
title: "Network Topology Node Labels with Topograph"
date: 2026-11-28T00:00:00Z
---

A multi-node job on a GPU cluster runs faster when its nodes are near each
other in the East-West network, the fabric that carries GPU-to-GPU traffic
between nodes, for example under the same leaf switches. DRANET selects the
devices on a node through ResourceClaims, but a claim does not know where the
node is in the fabric. The scheduler needs this information as node labels.

[Topograph](https://github.com/dsx-ai-factory/topograph) discovers the
physical network topology of a cluster and writes it to the Nodes as labels.
This page shows how to install it and how to use its labels together with
DRANET.

## How Topograph works

Topograph has two parts: a **provider**, which discovers the topology, and an
**engine**, which publishes it.

- **Providers** read the topology from the source that knows it:
  - the APIs of public cloud providers and GPU cloud providers (neoclouds);
  - the network fabric management tools and inventory systems of on-premises
    data centers, for both Ethernet and InfiniBand fabrics;
  - existing Kubernetes Node labels.

  The [supported providers](https://github.com/dsx-ai-factory/topograph/blob/main/docs/overview.md#supported-providers)
  table lists all of them.
- The **`k8s` engine** writes one label for each switch tier of the East-West
  network above the node. Tier 0 is the switch closest to the node, and the
  tier number increases outwards:

  | Label | Value |
  |---|---|
  | `fabric.topograph.run/tier-0` | The switch closest to the node, for example the leaf. |
  | `fabric.topograph.run/tier-1` | The next switch tier, for example the spine. |
  | `fabric.topograph.run/tier-N` | Each higher tier. There is no fixed maximum depth. |

  Two nodes with the same `tier-N` value are under the same switch at tier N.
  The number of tiers depends on the fabric, and a node gets only the tiers
  that the provider reports. On NVLink systems, Topograph also writes the
  accelerator domain in `accelerator.topograph.run/domain`. The
  [label reference](https://github.com/dsx-ai-factory/topograph/blob/main/docs/reference/node-labels.md)
  describes all the labels and their values.

Real data center networks are rarely simple trees. They are usually Clos
networks, where each switch connects to several switches of the next tier
for bandwidth and redundancy. A scheduler does not need these redundant
paths; it only needs to know which nodes are close to each other. So
Topograph reduces a Clos network to a tree when possible: it merges each
group of switches with identical connectivity into one switch of the tree,
for example the leaves of a rail-optimized leaf group. The tier labels
describe this tree.

Topograph also has engines for Slurm and for Slurm on Kubernetes (Slinky),
which write the topology as Slurm topology configuration. They are out of the
scope of this page.

## Labels from the service provider

Some service providers already label their nodes with the East-West topology,
for example `topology.k8s.aws/network-node-layer-N` on Amazon EKS and
`cloud.google.com/gce-topology-block` on GKE. On these clusters a scheduler
can use the labels of the provider directly.

Topograph can still be useful there, because it writes the same
`fabric.topograph.run/tier-N` labels whatever the source of the topology is.
Workloads that use these labels run without changes when you move them from
one cloud to another, or from a cloud to an on-premises cluster. To convert
labels that the provider or the cluster operator already writes, use the
[`k8s-node-labels`](https://github.com/dsx-ai-factory/topograph/blob/main/docs/providers/k8s-node-labels.md)
provider, which needs no cloud credentials:

```yaml
provider:
  name: k8s-node-labels
  params:
    # Closest tier first.
    topologyLabels:
    - topology.k8s.aws/network-node-layer-3
    - topology.k8s.aws/network-node-layer-2
    - topology.k8s.aws/network-node-layer-1
engine:
  name: k8s
```

## Requirements

- A Topograph provider for your network, with its credentials.
- For the example job of step 3:
  - Kubernetes 1.37 with the feature gates `GenericWorkload` and
    `TopologyAwareWorkloadScheduling`, and the API `scheduling.k8s.io/v1beta1`.
    The topology constraint is alpha.
  - DRANET, installed as described in the [quick start](/docs/quick-start).

## 1. Install Topograph

Write a values file with the provider for your network and the `k8s` engine:

```yaml
# values.yaml
provider:
  name: <provider>
engine:
  name: k8s
```

Set `provider.name` and its parameters and credentials as described on the
page of your provider. The `values.k8s.*.yaml` files of the
[Topograph chart](https://github.com/dsx-ai-factory/topograph/tree/main/charts/topograph)
are complete examples for the `k8s` engine, for example
`values.k8s.gcp-service-account-example.yaml` for Google Cloud,
`values.k8s.lambdai-workload-identity-example.yaml` for Lambda, and
`values.k8s.ib-example.yaml` for InfiniBand. Then install the chart:

```sh
helm repo add topograph https://helm.ngc.nvidia.com/nvidia/topograph
helm repo update
helm install topograph topograph/topograph \
  --namespace topograph --create-namespace --values values.yaml
```

## 2. Check the node labels

A few seconds after the install, the nodes have the fabric labels:

```sh
$ kubectl get nodes -L fabric.topograph.run/tier-0,fabric.topograph.run/tier-1
NAME     STATUS   ROLES    AGE   VERSION   TIER-0    TIER-1
gpu-01   Ready    <none>   12d   v1.37.0   group-a   spine-1
gpu-02   Ready    <none>   12d   v1.37.0   group-a   spine-1
gpu-03   Ready    <none>   12d   v1.37.0   group-b   spine-1
```

On a rail-optimized fabric, each NIC of a node is cabled to a different leaf,
so the closest switch of a node is a **leaf group**: the set of leaves that
serves the same nodes. Topograph merges a leaf group into one tier-0 switch,
so all its nodes have the same tier-0 value. Before you use tier 0 as the
topology key, check this against the cabling of your cluster. If it does not
hold, use the first tier at which the nodes of a leaf group have the same
value.

## 3. Run the job

A `PodGroup` with a topology constraint on the tier-0 label places all its
Pods on nodes with the same tier-0 value, or none of them. The following
example defines a `DeviceClass` for RDMA-capable devices and a
`ResourceClaimTemplate` named `rdma-nic`. Each Pod gets its own claim
requesting one device from DRANET. Create the template and Pods in the same
namespace. See the [quick start](/docs/quick-start) for more about claims.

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
spec:
  spec:
    devices:
      requests:
      - name: nic
        exactly:
          deviceClassName: rdma.dra.net
          count: 1
---
apiVersion: scheduling.k8s.io/v1beta1
kind: PodGroup
metadata:
  name: train
spec:
  schedulingPolicy:
    gang:
      minCount: 2
  schedulingConstraints:
    topology:
    - key: fabric.topograph.run/tier-0
---
apiVersion: v1
kind: Pod
metadata:
  name: train-0
  labels:
    app: train
spec:
  schedulingGroup:
    podGroupName: train
  resourceClaims:
  - name: nic
    resourceClaimTemplateName: rdma-nic
  containers:
  - name: worker
    image: <your NCCL image>
    resources:
      claims:
      - name: nic
---
apiVersion: v1
kind: Pod
metadata:
  name: train-1
  labels:
    app: train
spec:
  schedulingGroup:
    podGroupName: train
  resourceClaims:
  - name: nic
    resourceClaimTemplateName: rdma-nic
  containers:
  - name: worker
    image: <your NCCL image>
    resources:
      claims:
      - name: nic
```

Topograph and DRANET do not interact directly. They meet in the scheduler:
the node label selects the nodes, and the claim selects the devices on each
node. Other schedulers that place Pods by a node label, such as
[Kueue Topology Aware Scheduling](/docs/user/kueue-tas/) and KAI Scheduler, can
use the same labels.

Check where the Pods run:

```sh
$ kubectl get pods -l app=train -o wide
NAME      READY   STATUS    RESTARTS   AGE   IP           NODE
train-0   1/1     Running   0          40s   10.0.1.12    gpu-01
train-1   1/1     Running   0          40s   10.0.2.17    gpu-02
```

Both nodes are in `group-a`. If no leaf group has two nodes with free network
devices, the job does not start, and the `PodGroup` status says why:

```sh
kubectl get podgroup train -o jsonpath='{.status.conditions[0].message}{"\n"}'
```

## Simulate the topology on kind

You can try the labels without a cloud account or a real fabric. The
simulation providers of Topograph read the topology from a model file instead
of a provider API, and the `k8s` engine writes the labels as usual. This
example uses `dsx-sim`, the simulation of the DSX provider. You need `kind`,
`kubectl`, `helm`, and a container runtime.

### Write the model

A model file describes the switches and the nodes under each leaf switch. The
node names must be the names of the Nodes in the cluster. This model has two
leaf switches under one spine, with two workers of a kind cluster named
`dranet` under each leaf:

```yaml
# dranet-lab.yaml
#            spine
#          /       \
#      leaf-a     leaf-b
#       |   |      |   |
#      w1  w2     w3  w4
switches:
  spine:
    switches:
    - leaf-a
    - leaf-b
blocks:
- switch: leaf-a
  nodes:
  - dranet-worker
  - dranet-worker2
- switch: leaf-b
  nodes:
  - dranet-worker[3-4]
```

A node list can name each node, as under `leaf-a`, or use a compact range, as
under `leaf-b`: `dranet-worker[3-4]` is `dranet-worker3` and `dranet-worker4`.

The [model reference](https://github.com/dsx-ai-factory/topograph/blob/main/docs/modeling.md#model-file-shape)
describes more tiers, accelerator domains and other fields.

### Create the cluster

Create a kind cluster with four workers and the feature gates of the topology
constraint:

```yaml
# kind-config.yaml
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
name: dranet
featureGates:
  GenericWorkload: true
  TopologyAwareWorkloadScheduling: true
runtimeConfig:
  scheduling.k8s.io/v1beta1: "true"
nodes:
- role: control-plane
- role: worker
- role: worker
- role: worker
- role: worker
```

```sh
kind create cluster --config kind-config.yaml --image kindest/node:v1.37.0
```

### Install Topograph with the model

Store the model in a ConfigMap:

```sh
kubectl create namespace topograph
kubectl -n topograph create configmap topology-model --from-file=dranet-lab.yaml
```

Mount it into the Topograph pod and give its absolute path to the provider:

```yaml
# values-sim.yaml
provider:
  name: dsx-sim
  params:
    modelFileName: /models/dranet-lab.yaml
engine:
  name: k8s
# The simulation takes the nodes from the model, not from per-node data.
nodeDataBroker:
  enabled: false
volumes:
- name: model
  configMap:
    name: topology-model
volumeMounts:
- name: model
  mountPath: /models
  readOnly: true
```

```sh
helm repo add topograph https://helm.ngc.nvidia.com/nvidia/topograph
helm repo update
helm install topograph topograph/topograph \
  --namespace topograph --values values-sim.yaml
```

When the Topograph API is ready, Topograph generates the topology and labels
the workers. The control plane is not in the model, so it gets no labels:

```sh
$ kubectl get nodes -L fabric.topograph.run/tier-0,fabric.topograph.run/tier-1
NAME                   STATUS   ROLES           AGE   VERSION   TIER-0   TIER-1
dranet-control-plane   Ready    control-plane   3m    v1.37.0
dranet-worker          Ready    <none>          3m    v1.37.0   leaf-a   spine
dranet-worker2         Ready    <none>          3m    v1.37.0   leaf-a   spine
dranet-worker3         Ready    <none>          3m    v1.37.0   leaf-b   spine
dranet-worker4         Ready    <none>          3m    v1.37.0   leaf-b   spine
```

A `PodGroup` with the constraint of [step 3](#3-run-the-job) now places its
Pods under one leaf. The kind nodes have no RDMA NICs, so leave out the
`resourceClaims` of the Pods, or use a claim for the virtual interfaces of the
nodes.

To try another fabric, edit the model, replace the ConfigMap, and restart
Topograph so that it generates the labels again:

```sh
kubectl -n topograph create configmap topology-model --from-file=dranet-lab.yaml \
  --dry-run=client -o yaml | kubectl replace -f -
kubectl -n topograph rollout restart deployment
```

The scheduler sees the new labels, and a `PodGroup` that did not fit before
can start.

Instead of a path, `modelFileName` can be the name of a model built into the
Topograph image, from [`tests/models`](https://github.com/dsx-ai-factory/topograph/tree/main/tests/models).
The `test` provider accepts only these built-in names. The
[TAS lab](https://github.com/dsx-ai-factory/topograph/blob/main/docs/demos/tas-lab.md)
of Topograph uses it with the `tas-lab.yaml` model to run scheduling scenarios
with the kube-scheduler and Kueue.

## Limits

- The topology constraint of a `PodGroup`
  ([KEP-5732](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/5732-topology-aware-workload-scheduling))
  is alpha in Kubernetes 1.37. A `PodGroup` has one constraint, and it is a
  requirement: there is no preference and no second level.
- The labels describe the position of the node in the fabric, not of each
  NIC. Pairing each GPU with its NIC and rail is a separate topic.
