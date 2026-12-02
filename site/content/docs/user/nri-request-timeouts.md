---
title: "Troubleshoot NRI Request Timeouts"
---

DRANET attaches interfaces in the Node Resource Interface (NRI)
`RunPodSandbox` hook and tries to return them to the host in `StopPodSandbox`.
Work on several RDMA interfaces can exceed the runtime's request timeout.
If the runtime skips DRANET on timeout, a Pod can be Running with some or
all of its claimed interfaces missing.

DRANET v1.6.0 includes the [NRI failure policy](https://github.com/kubernetes-sigs/dranet/pull/401).
DRANET v1.5.0 predates it. With this policy and a runtime built with NRI
v0.12.4 or later, NRI returns an error on timeout and keeps DRANET connected.
In containerd this means a `RunPodSandbox` timeout fails sandbox creation.
During normal teardown, containerd logs a `StopPodSandbox` timeout and
continues cleanup.

## Confirm the timeout

If sandbox creation failed, look for a `FailedCreatePodSandBox` event
that mentions `dra.net` and a timeout.
Compare containerd and DRANET logs on the affected node for the same Pod
and time. If the runtime disconnects DRANET, look for `NRI plugin closed`
and `Restarting NRI plugin` near the deadline. A runtime restart can also
cause a disconnect.

Set `NAMESPACE` and `POD` to the workload namespace and Pod name. If the
Pod has already been deleted, skip these two commands and use its last
known node and deletion time to locate the logs.

```sh
kubectl -n "$NAMESPACE" get pod "$POD" -o wide
kubectl -n "$NAMESPACE" describe pod "$POD"
```

Set `NODE` to the affected node's name. If DRANET is installed in
`kube-system`, list the Pods on that node and set `DRANET_POD` to the name of
the DRANET Pod for the logs command.

```sh
kubectl -n kube-system get pods --field-selector "spec.nodeName=$NODE"
kubectl -n kube-system logs "$DRANET_POD" --timestamps
```

At verbosity 2 or higher, DRANET logs `RunPodSandbox finished` and
`StopPodSandbox finished` with the Pod UID and `duration`. If the DRANET
container restarted, add `--previous` to the logs command to check the
previous instance when available.

On a node running containerd as a standalone systemd service, read the
runtime logs and identify the configuration file the service uses.

```sh
sudo journalctl -u containerd
sudo systemctl cat containerd
```

Use the same containerd executable as the service. Check that the main file
and any explicitly named imports exist. For the default path, run the
following on that node.

```sh
sudo containerd --config /etc/containerd/config.toml config dump
```

Read `plugin_request_timeout` under `[plugins."io.containerd.nri.v1.nri"]`.
The upstream default is `2s`. The setting applies to all NRI plugins on the
node. `config dump` merges the files on disk. It cannot tell you which value
the running process loaded.

If you scrape DRANET metrics, compare the latency of `RunPodSandbox` and
`StopPodSandbox` on the affected node with `plugin_request_timeout`.
Use `status!="noop"` to exclude requests where DRANET found no device
configuration for the Pod.

The [latency query](/docs/user/metrics/#example-queries) combines all nodes.
To see both hooks by node, use `sum by (node, method, le)` and
`method=~"RunPodSandbox|StopPodSandbox"`. The chart's `PodMonitor` sets
`node`. Substitute your node label if it differs. Run the query for the
incident window and check the runtime logs. The 99th percentile can miss
individual timeouts, and a hook can finish after the runtime stops waiting.

## Adjust and verify the timeout

Choose a timeout with room above the longest observed attach and detach
requests on a representative node. Test the largest number of interfaces a
Pod requests under typical workload concurrency. In [issue #310](https://github.com/kubernetes-sigs/dranet/issues/310),
one setup needed about 25 seconds to attach eight interfaces. A longer
timeout also lets an unresponsive plugin hold a request open for longer.

For a containerd configuration with `version = 3`, set the timeout in the
runtime configuration, or in a drop-in matched by its existing `imports`
setting. The `10s` example below is for hooks that finish well within 10
seconds. It would be too short for the eight-interface example above.

```toml
version = 3

[plugins."io.containerd.nri.v1.nri"]
  plugin_request_timeout = "10s"
```

When editing the main file, update the existing plugin table and keep the
file's existing `version` field. If your distribution generates this file,
use its supported method for customizing containerd so the next update
preserves the timeout.

Run `config dump` again to verify the merged value, then restart the runtime
through the node's normal maintenance procedure. Wait for DRANET to reconnect.

1. Run a representative test Pod on the updated node. Check the `dra.net`
   entries in the [`ResourceClaim` status](/docs/concepts/interface-status/)
   under `status.allocation.devices.results`. DRANET updates `status.devices`
   asynchronously. Match any reported status by driver, pool and device.
2. For network interfaces, check `NetworkReady` where available and compare
   `networkData.interfaceName` with the output of `ip link` in the Pod if
   the image includes it. For RDMA devices without a network interface,
   look for `Ready` with reason `RDMAOnlyDeviceReady` and check the expected
   devices under `/dev/infiniband` in the workload container. In exclusive
   RDMA mode, also check `RDMALinkReady` for each RDMA link.
3. Delete the test Pod. Check both hook durations against the timeout and
   look for timeout or detach errors in the runtime and driver logs. Verify
   that any devices moved from the host have returned.

If an existing Pod was created without its claimed interfaces, recreate the
Pod after fixing the timeout so it gets a new sandbox. Restarting a container
within the old sandbox may reuse the incomplete network configuration.
