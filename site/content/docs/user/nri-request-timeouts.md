---
title: "Troubleshoot NRI Request Timeouts"
---

DRANET attaches interfaces in the NRI `RunPodSandbox` hook and tries to return
them to the host in `StopPodSandbox`. Work on several RDMA interfaces can exceed
the container runtime's request timeout. On a runtime that skips the timed-out
plugin, a Pod can be Running with some or all of its claimed interfaces missing.
If DRANET and the runtime both support the
[NRI failure policy](https://github.com/containerd/nri/blob/v0.12.4/README.md#request-errors-timeouts-and-failure-policy),
the runtime fails the timed-out request and leaves the plugin connected. This
behavior requires the DRANET change in
[#401](https://github.com/kubernetes-sigs/dranet/pull/401) and runtime-side NRI
v0.12.4 or later. DRANET v1.5.0 predates that change.

## Confirm the timeout

Find the workload's node and check its Pod events. On that node, compare
containerd's logs with the logs from the DRANET Pod on the same node. Look for
errors near the configured deadline in `RunPodSandbox` or `StopPodSandbox`.
On older runtimes the plugin can disconnect at the deadline, followed by
`NRI plugin failed` and a reconnect attempt. Runtime restarts can also cause
disconnects, so check the timing against the affected hook.

Set `NAMESPACE` and `POD` to the workload namespace and Pod name.

```sh
kubectl -n "$NAMESPACE" get pod "$POD" -o wide
kubectl -n "$NAMESPACE" describe pod "$POD"
```

Set `NODE` to the node shown in the output. If DRANET is installed in
`kube-system`, list the Pods on that node and set `DRANET_POD` to the name of
the DRANET Pod for the logs command.

```sh
kubectl -n kube-system get pods --field-selector "spec.nodeName=$NODE"
kubectl -n kube-system logs "$DRANET_POD" --since=15m --timestamps
```

On a node running containerd as a standalone systemd service, read the
runtime logs and identify the configuration file the service uses.

```sh
sudo journalctl -u containerd --since "15 minutes ago"
sudo systemctl cat containerd
```

Use the same containerd executable and an existing configuration file at
the path used by the service. For a service using the default path, run the
following on that node.

```sh
sudo containerd --config /etc/containerd/config.toml config dump
```

Read `plugin_request_timeout` under `[plugins."io.containerd.nri.v1.nri"]`.
The default is `2s` and applies to every NRI plugin on the node.
`config dump` reads the files and resolves imports from disk. Restart the
runtime after a change for the new value to apply.

If you scrape DRANET metrics, compare the non-`noop` hook latency for
`RunPodSandbox` and `StopPodSandbox` on the affected node with that value.
See [Metrics and Health Checks](/docs/user/metrics/#nri-requests) for the
histogram and example queries. The hook can finish successfully on the
driver side after the runtime stops waiting, so correlate performance
metrics with the runtime logs.

## Adjust and verify the timeout

Choose a timeout with room above the longest observed attach and detach
requests on a representative node. Test the largest number of interfaces a
Pod requests under typical workload concurrency. In [issue #310](https://github.com/kubernetes-sigs/dranet/issues/310),
one setup needed about 25 seconds to attach eight interfaces. A longer
timeout also lets an unresponsive plugin hold a request open for longer.

For a containerd version 3 configuration, set the following value in the
runtime configuration, or in a drop-in matched by its existing `imports`
setting. This is an example for a workload whose hooks finish comfortably
within 10 seconds.

```toml
version = 3

[plugins."io.containerd.nri.v1.nri"]
  plugin_request_timeout = "10s"
```

When editing the main file, update the existing plugin table and keep the
file's existing `version` field. For a distribution that generates the
containerd configuration, use its customization mechanism, such as
[RKE2's containerd configuration template](https://docs.rke2.io/advanced#configuring-containerd).
For the runtime options, see
[containerd's NRI configuration](https://github.com/containerd/containerd/blob/v2.3.7/docs/NRI.md#disabling-nri-support-in-containerd).

Run `config dump` again to verify the merged value, then restart the runtime
through the node's normal maintenance procedure. Create and delete a
representative test Pod and confirm that both hooks finish within the timeout.
During the start test, compare the allocated devices in the
[`ResourceClaim` status](/docs/concepts/interface-status/) with the interfaces
present in the Pod. Check `NetworkReady` for each allocated interface where
device status is available, and use `kubectl exec` with `ip link` when the
container includes it.

If an existing Pod was created without its claimed interfaces, recreate the
Pod after fixing the timeout so it gets a new sandbox. Restarting a container
within the old sandbox may reuse the incomplete network configuration.
