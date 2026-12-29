#!/usr/bin/env bats

load 'test_helper/bats-support/load'
load 'test_helper/bats-assert/load'

# ---- GLOBAL CLEANUP ----

teardown() {
  if [[ -z "$BATS_TEST_COMPLETED" || "$BATS_TEST_COMPLETED" -ne 1 ]] && [[ -z "$BATS_TEST_SKIPPED" ]]; then
    dump_debug_info_on_failure
  fi
  if [[ -f "$BATS_TEST_TMPDIR/pci-original-spec.json" ]]; then
    cleanup_pci_topology_test
  fi
  cleanup_k8s_resources
  cleanup_dummy_interfaces
  cleanup_veth_interfaces
  cleanup_bpf_programs
  # The driver is rate limited to updates with interval of atleast 5 seconds. So
  # we need to sleep for an equivalent amount of time to ensure state from a
  # previous test is cleared up and old (non-existent) devices have been removed
  # from the ResourceSlice. This seems to only be an an issue of the test where
  # we create "dummy" interfaces which disappear if the network namespace is
  # deleted.
  sleep 5
}

dump_debug_info_on_failure() {
  echo "--- Test failed. Dumping debug information ---"

  echo "--- DeviceClasses ---"
  for dc in $(kubectl get deviceclass -o name); do
    echo "--- $dc ---"
    kubectl get "$dc" -o yaml
  done

  echo "--- ResourceSlices ---"
  for rs in $(kubectl get resourceslice -o name); do
    echo "--- $rs ---"
    kubectl get "$rs" -o yaml
  done

  echo "--- ResourceClaims ---"
  for rc in $(kubectl get resourceclaim -o name); do
    echo "--- $rc ---"
    kubectl get "$rc" -o yaml
  done

  echo "--- Pods Description ---"
  for pod in $(kubectl get pods -o name); do
    echo "--- $pod ---"
    kubectl describe "$pod"
  done

  echo "--- End of debug information ---"
}

cleanup_k8s_resources() {
  kubectl delete -f "$BATS_TEST_DIRNAME"/../tests/manifests --ignore-not-found --recursive || true
}

cleanup_dummy_interfaces() {
  for node in "$CLUSTER_NAME"-worker "$CLUSTER_NAME"-worker2; do
    docker exec "$node" bash -c '
      for dev in $(ip -br link show type dummy | awk "{print \$1}"); do
        ip link delete "$dev" || echo "Failed to delete $dev"
      done
    '
  done
}

cleanup_veth_interfaces() {
  for node in "$CLUSTER_NAME"-worker "$CLUSTER_NAME"-worker2; do
    docker exec "$node" bash -c '
      ip link delete vrf-test-pod-1 || true
      ip link delete vrf-test-pod-2 || true
      ip link delete pbr-test-pod-1 || true
      ip link delete pbr-test-pod-2 || true
      ip link delete ipvlan-pbr-a || true
      ip link delete dhcp-cli || true
      iptables -w -D INPUT -i dhcp-srv -p udp --dport 67 -m statistic --mode nth --every 100 --packet 0 -j DROP 2>/dev/null || true
    '
  done
}

cleanup_bpf_programs() {
  docker exec "$CLUSTER_NAME"-worker2 bash -c "rm -rf /sys/fs/bpf/* || true"
}

# ---- SETUP HELPERS ----

# Restore the deployment even when preparation or an assertion fails. Only the
# selected worker was restarted with synthetic sysfs; the host sysfs is untouched.
cleanup_pci_topology_test() {
  local patch
  patch=$(jq '[{op: "replace", path: "/spec", value: .}]' "$BATS_TEST_TMPDIR/pci-original-spec.json")
  kubectl patch daemonset dranet -n kube-system --type=json -p "$patch" || return 1
  kubectl delete pods -n kube-system -l k8s-app=dranet --field-selector "spec.nodeName=$PCI_TEST_NODE" --wait=true || return 1
  kubectl rollout status daemonset/dranet -n kube-system --timeout=120s || return 1
  docker exec "$PCI_TEST_NODE" bash -ec '
    for name in pci261p0 pci261p1; do
      if ip link show "$name" >/dev/null 2>&1; then ip link delete "$name"; fi
    done
    case "$1" in /var/tmp/dranet-pci261.*|/var/tmp/dranet-vfio.*) rm -rf -- "$1" ;; esac
  ' bash "${PCI_TEST_ROOT:-}" || return 1
}

pci_topology_devices() {
  kubectl get resourceslices --field-selector "spec.nodeName=$PCI_TEST_NODE" -o json |
    jq '[.items[] | select(.spec.driver == "dra.net") | .spec.devices[]]'
}

# Discovery and ResourceSlice publication are asynchronous. Retry the assertion,
# retaining the last output so a timeout explains which device or field differed.
wait_for_pci_topology() {
  local expression="$1"
  local attempt devices
  for attempt in $(seq 1 30); do
    if devices=$(pci_topology_devices) && jq -e "$expression" <<<"$devices" >/dev/null; then
      return 0
    fi
    sleep 2
  done
  printf 'ResourceSlice assertion timed out: %s\n%s\n' "$expression" "${devices:-}" >&2
  return 1
}

setup_bpf_device() {
  docker cp "$BATS_TEST_DIRNAME"/dummy_bpf.o "$CLUSTER_NAME"-worker2:/dummy_bpf.o
  docker exec "$CLUSTER_NAME"-worker2 bash -c "ip link add dummy0 type dummy"
  docker exec "$CLUSTER_NAME"-worker2 bash -c "tc qdisc add dev dummy0 clsact"
  docker exec "$CLUSTER_NAME"-worker2 bash -c "tc filter add dev dummy0 ingress bpf direct-action obj dummy_bpf.o sec classifier"
  docker exec "$CLUSTER_NAME"-worker2 bash -c "ip link set up dev dummy0"
}

# ensure_bpftool puts a bpftool binary at $BATS_TEST_DIRNAME/bpftool.
# CI downloads it authenticated before the tests run, because anonymous
# release downloads from shared runner addresses are unreliable. The
# download here covers local runs.
ensure_bpftool() {
  if [[ -x "$BATS_TEST_DIRNAME/bpftool" ]]; then
    return
  fi
  local tmp
  tmp=$(mktemp -d)
  curl -fL --connect-timeout 5 --retry 5 --retry-all-errors -o "$tmp/bpftool.tgz" https://github.com/libbpf/bpftool/releases/download/v7.5.0/bpftool-v7.5.0-amd64.tar.gz
  tar -xzf "$tmp/bpftool.tgz" -C "$BATS_TEST_DIRNAME"
  chmod +x "$BATS_TEST_DIRNAME/bpftool"
  rm -rf "$tmp"
}

setup_tcx_filter() {
  docker cp "$BATS_TEST_DIRNAME"/dummy_bpf_tcx.o "$CLUSTER_NAME"-worker2:/dummy_bpf_tcx.o
  ensure_bpftool
  docker cp "$BATS_TEST_DIRNAME"/bpftool "$CLUSTER_NAME"-worker2:/bpftool
  docker exec "$CLUSTER_NAME"-worker2 bash -c "./bpftool prog load dummy_bpf_tcx.o /sys/fs/bpf/dummy_prog_tcx"
  docker exec "$CLUSTER_NAME"-worker2 bash -c "./bpftool net attach tcx_ingress pinned /sys/fs/bpf/dummy_prog_tcx dev dummy0"
  # We update the interface to trigger a DRANET driver notification, which
  # speeds up the test. Otherwise, DRANET would need to wait for a full resync
  # (1 minute) to detect changes to attached BPF programs, as netlink
  # notifications don't cover them.
  docker exec "$CLUSTER_NAME"-worker2 bash -c "ip link set down dev dummy0"
  docker exec "$CLUSTER_NAME"-worker2 bash -c "ip link set up dev dummy0"
}

# wait_for_ready_pods waits for the pods matching a label selector to first be
# created and then become ready. The `--for=create` step is required because
# `kubectl wait --for=condition=ready` does not wait for the object to exist: if
# the workload's controller (e.g. a ReplicaSet) has not created the Pod objects
# yet, the selector matches nothing and the command fails immediately with
# "error: no matching resources found" instead of waiting.
wait_for_ready_pods() {
  local selector="$1"
  local timeout="${2:-30s}"
  kubectl wait --timeout="$timeout" --for=create pods -l "$selector"
  kubectl wait --timeout="$timeout" --for=condition=ready pods -l "$selector"
}

wait_for_claim_prepare_failure() {
  local claim="$1"
  local message="$2"
  local events=""
  for _ in $(seq 1 30); do
    events=$(kubectl get events --field-selector "involvedObject.name=$claim,reason=ClaimPrepareFailed" -o jsonpath='{.items[*].message}')
    if [[ "$events" == *"$message"* ]]; then
      return 0
    fi
    sleep 2
  done
  echo "no ClaimPrepareFailed event for $claim containing \"$message\", got: $events"
  return 1
}

# ---- TESTS ----

@test "macvlan and ipvlan publish hardware topology from shared PCI parents" {
  PCI_TEST_NODE="$CLUSTER_NAME-worker"
  kubectl get daemonset dranet -n kube-system -o json |
    jq '.spec' > "$BATS_TEST_TMPDIR/pci-original-spec.json"
  PCI_TEST_ROOT=$(docker exec "$PCI_TEST_NODE" mktemp -d /var/tmp/dranet-pci261.XXXXXX)

  # Two real netdevs share one synthetic PCI function. Keep all other netdev
  # symlinks visible, and mount the fixture only inside the driver container.
  docker exec -i "$PCI_TEST_NODE" bash -es -- "$PCI_TEST_ROOT" <<'EOF'
root=$1
for name in pci261p0 pci261p1; do
  ip link add "$name" type dummy
  ip link set "$name" up
done
ip addr add 192.0.2.1/32 dev pci261p0
ip addr add 192.0.2.2/32 dev pci261p1
ip link add link pci261p0 name pci261mv type macvlan mode bridge
ip link add link pci261p1 name pci261iv type ipvlan mode l2
ip link add link pci261p0 name pci261vlan type vlan id 261
ip link add link pci261vlan name pci261nested type macvlan mode bridge
for name in pci261mv pci261iv pci261vlan pci261nested; do
  ip link set "$name" up
done
ip link set pci261mv mtu 1401
ip link set pci261iv mtu 1402
ip link set pci261nested mtu 1403

mkdir -p "$root/net" "$root/pci" "$root/devices/pci0000:ee/0000:ee:00.0/net" "$root/driver/dummy"
cp -a /sys/class/net/. "$root/net/"
# Kind's runtime hook bind-mounts these DMI files when starting a container.
mkdir -p "$root/devices/virtual/dmi/id"
touch "$root/devices/virtual/dmi/id/product_name" "$root/devices/virtual/dmi/id/product_uuid"
printf 'pci:v00001234d00005678sv00001234sd00000001bc02sc00i00\n' > "$root/devices/pci0000:ee/0000:ee:00.0/modalias"
printf '0\n' > "$root/devices/pci0000:ee/0000:ee:00.0/numa_node"
# ghw reports legacy NUMA attributes only on a multi-node topology. Supply
# two minimal nodes so the assertion also works on single-NUMA CI runners.
for node in 0 1; do
  mkdir -p "$root/devices/system/node/node$node/hugepages"
  printf 'Node %s MemTotal: 1024 kB\n' "$node" > "$root/devices/system/node/node$node/meminfo"
done
printf '10 20\n' > "$root/devices/system/node/node0/distance"
printf '20 10\n' > "$root/devices/system/node/node1/distance"
printf '0-1\n' > "$root/devices/system/node/online"
ln -s /run/dranet-pci261/driver/dummy "$root/devices/pci0000:ee/0000:ee:00.0/driver"
ln -s ../../../devices/pci0000:ee/0000:ee:00.0 "$root/pci/0000:ee:00.0"
for name in pci261p0 pci261p1; do
  mkdir -p "$root/devices/pci0000:ee/0000:ee:00.0/net/$name"
  ln -sfn "/sys/devices/pci0000:ee/0000:ee:00.0/net/$name" "$root/net/$name"
done
# A tiny local pci.ids avoids depending on the runner's hardware database.
printf '1234  DRANET Test Vendor\n\t5678  DRANET Test NIC\n\t\t1234 0001  DRANET Test Subsystem\n\nC 02  Network controller\n\t00  Ethernet controller\n' > "$root/pci.ids"
EOF

  # OnDelete prevents other nodes from rolling to this test-only template.
  local patch
  patch=$(jq -n --arg root "$PCI_TEST_ROOT" '
    [
      {op: "replace", path: "/spec/updateStrategy", value: {type: "OnDelete"}},
      {op: "add", path: "/spec/template/spec/volumes/-",
       value: {name: "pci261-fixture", hostPath: {path: $root, type: "Directory"}}},
      {op: "add", path: "/spec/template/spec/containers/0/env/-",
       value: {name: "PCIDB_PATH", value: "/run/dranet-pci261/pci.ids"}}
    ] + ([
      {mountPath: "/run/dranet-pci261", subPath: ""},
      {mountPath: "/sys/class/net", subPath: "net"},
      {mountPath: "/sys/bus/pci/devices", subPath: "pci"},
      {mountPath: "/sys/devices", subPath: "devices"}
    ] | map({op: "add", path: "/spec/template/spec/containers/0/volumeMounts/-",
             value: (. + {name: "pci261-fixture", readOnly: true})}))')
  kubectl patch daemonset dranet -n kube-system --type=json -p "$patch"
  kubectl delete pods -n kube-system -l k8s-app=dranet --field-selector "spec.nodeName=$PCI_TEST_NODE" --wait=true

  # Require every attribute explicitly: absent values on both parent and child
  # must not accidentally satisfy an equality assertion.
  local hardware='
    .attributes["dra.net/numaNode"].int == 0 and
    .attributes["resource.kubernetes.io/numaNode"].int == 0 and
    .attributes["resource.kubernetes.io/pcieRoot"].string == "pci0000:ee" and
    .attributes["dra.net/pciVendor"].string == "DRANET Test Vendor" and
    .attributes["dra.net/pciDevice"].string == "DRANET Test NIC" and
    .attributes["dra.net/pciSubsystem"].string == "0001"'
  run wait_for_pci_topology "
    [.[] | select(.name == \"pci-0000-ee-00-0\")] as \$parents |
    [.[] | select(.name == \"pci261mv\" or .name == \"pci261iv\" or .name == \"pci261nested\")] as \$children |
    (\$parents | length) == 1 and (\$children | length) == 3 and
    all(\$parents[], \$children[]; $hardware)"
  assert_success

  local name expected_type link mac mtu state
  for name in pci261mv pci261iv pci261nested; do
    expected_type=macvlan
    [[ "$name" != pci261iv ]] || expected_type=ipvlan
    link=$(docker exec "$PCI_TEST_NODE" ip -j link show "$name")
    mac=$(jq -r '.[0].address' <<<"$link")
    mtu=$(jq -r '.[0].mtu' <<<"$link")
    state=$(jq -r '.[0].operstate | ascii_downcase' <<<"$link")
    run wait_for_pci_topology "
      [.[] | select(.name == \"$name\")] | length == 1 and all(.[];
        .attributes[\"dra.net/ifName\"].string == \"$name\" and
        .attributes[\"dra.net/type\"].string == \"$expected_type\" and
        .attributes[\"dra.net/virtual\"].bool == true and
        .attributes[\"dra.net/mac\"].string == \"$mac\" and
        .attributes[\"dra.net/mtu\"].int == $mtu and
        .attributes[\"dra.net/state\"].string == \"$state\" and
        (.attributes | has(\"dra.net/pciAddress\") | not) and
        (.attributes | has(\"dra.net/ipv4\") | not) and
        .attributes[\"dra.net/rdma\"].bool == false and
        (.attributes | has(\"dra.net/rdmaDevice\") | not))"
    assert_success
  done

  docker exec "$PCI_TEST_NODE" bash -ec 'ip link delete pci261p0; ip link delete pci261p1'
  run wait_for_pci_topology '[.[] | select(.name == "pci261mv" or .name == "pci261iv" or .name == "pci261nested")] | length == 0'
  assert_success
}

@test "dummy interface with IP addresses ResourceClaim" {
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link add dummy0 type dummy"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set up dev dummy0"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim.yaml
  wait_for_ready_pods app=pod 30s

  run kubectl exec pod1 -- ip addr show eth99
  assert_success
  assert_output --partial "169.254.169.13"

  run kubectl get resourceclaims dummy-interface-static-ip -o=jsonpath='{.status.devices[0].networkData.ips[*]}'
  assert_success
  assert_output --partial "169.254.169.13"
}

@test "dummy interface with IP addresses ResourceClaim and normalized name" {
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link add mlx5_6 type dummy"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set up dev mlx5_6"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim.yaml
  wait_for_ready_pods app=pod 30s

  run kubectl exec pod1 -- ip addr show eth99
  assert_success
  assert_output --partial "169.254.169.13"

  run kubectl get resourceclaims dummy-interface-static-ip -o=jsonpath='{.status.devices[0].networkData.ips[*]}'
  assert_success
  assert_output --partial "169.254.169.13"
}

@test "validate per-interface sysctl configuration on dummy interface" {
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link add dummy0 type dummy"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set up dev dummy0"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_arp.yaml
  kubectl wait --for=condition=ready pod/pod-arp-test --timeout=30s

  # The kernel copies conf/default to a moved interface, so a default equal to
  # the requested value would hide a missing write.
  run kubectl exec pod-arp-test -- cat /proc/sys/net/ipv4/conf/default/arp_ignore
  assert_success
  refute_output "1"
  run kubectl exec pod-arp-test -- cat /proc/sys/net/ipv4/conf/dranet-arp/arp_ignore
  assert_success
  assert_output "1"

  run kubectl exec pod-arp-test -- cat /proc/sys/net/ipv4/conf/default/arp_announce
  assert_success
  refute_output "2"
  run kubectl exec pod-arp-test -- cat /proc/sys/net/ipv4/conf/dranet-arp/arp_announce
  assert_success
  assert_output "2"

  run kubectl exec pod-arp-test -- cat /proc/sys/net/ipv6/conf/default/accept_ra
  assert_success
  refute_output "0"
  run kubectl exec pod-arp-test -- cat /proc/sys/net/ipv6/conf/dranet-arp/accept_ra
  assert_success
  assert_output "0"
}

@test "dummy interface with IP addresses ResourceClaimTemplate" {
  docker exec "$CLUSTER_NAME"-worker2 bash -c "ip link add dummy0 type dummy"
  docker exec "$CLUSTER_NAME"-worker2 bash -c "ip addr add 169.254.169.14/32 dev dummy0"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaimtemplate.yaml
  wait_for_ready_pods app=MyApp 30s
  POD_NAME=$(kubectl get pods -l app=MyApp -o name)
  run kubectl exec $POD_NAME -- ip addr show dummy0
  assert_success
  assert_output --partial "169.254.169.14"
  # TODO list the specific resourceclaim and the networkdata
  run kubectl get resourceclaims -o yaml
  assert_success
  assert_output --partial "169.254.169.14"
}

@test "dummy interface with IP addresses ResourceClaim and routes" {
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link add dummy0 type dummy"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set up dev dummy0"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_route.yaml
  wait_for_ready_pods app=pod 30s

  run kubectl exec pod3 -- ip addr show eth99
  assert_success
  assert_output --partial "169.254.169.13"

  run kubectl exec pod3 -- ip route show
  assert_success
  assert_output --partial "169.254.169.0/24 via 169.254.169.1"

  run kubectl get resourceclaims dummy-interface-static-ip-route -o=jsonpath='{.status.devices[0].networkData.ips[*]}'
  assert_success
  assert_output --partial "169.254.169.1"
}

@test "dummy interface with ipvlan ResourceClaim and address" {
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link add dummy0 type dummy"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set up dev dummy0"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_ipvlan.yaml
  wait_for_ready_pods app=pod-ipvlan 30s

  run kubectl exec pod-ipvlan -- ip -d link show dummy0
  assert_success
  assert_output --partial "ipvlan"
  # Link settings from the claim are applied to the child.
  assert_output --partial "mtu 1400"
  assert_output --partial "gso_max_size 32768"
  assert_output --partial "gro_max_size 32768"
  assert_output --partial "gso_ipv4_max_size 32768"
  assert_output --partial "gro_ipv4_max_size 32768"

  run kubectl exec pod-ipvlan -- ip addr show dummy0
  assert_success
  assert_output --partial "169.254.200.10"

  # ARP sysctls from the claim are applied to the child.
  run kubectl exec pod-ipvlan -- cat /proc/sys/net/ipv4/conf/dummy0/arp_ignore
  assert_success
  assert_output "1"
  run kubectl exec pod-ipvlan -- cat /proc/sys/net/ipv4/conf/dummy0/arp_announce
  assert_success
  assert_output "2"
  run kubectl exec pod-ipvlan -- cat /proc/sys/net/ipv6/conf/default/accept_ra
  assert_success
  refute_output "0"
  run kubectl exec pod-ipvlan -- cat /proc/sys/net/ipv6/conf/dummy0/accept_ra
  assert_success
  assert_output "0"

  # The parent interface still exists on the host and keeps its own MTU.
  run docker exec "$CLUSTER_NAME"-worker ip link show dummy0
  assert_success
  assert_output --partial "mtu 1500"
}

@test "validate pbr configuration with ipvlan subinterface" {
  local NODE_NAME="$CLUSTER_NAME"-worker
  local TABLE_ID="150"

  # The ipvlan parent is one end of a veth pair; the peer stays on the host
  # and owns the gateway address plus an address only reachable through the
  # PBR table (169.254.202.0/24 has no route in the pod's main table).
  docker exec "$NODE_NAME" bash -c "ip link add ipvlan-pbr-a type veth peer name ipvlan-pbr-b"
  docker exec "$NODE_NAME" bash -c "ip link set up dev ipvlan-pbr-a"
  docker exec "$NODE_NAME" bash -c "ip link set up dev ipvlan-pbr-b"
  docker exec "$NODE_NAME" bash -c "ip addr add 169.254.201.1/24 dev ipvlan-pbr-b"
  docker exec "$NODE_NAME" bash -c "ip addr add 169.254.202.1/32 dev ipvlan-pbr-b"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_ipvlan_pbr.yaml
  wait_for_ready_pods app=pod-ipvlan-pbr 60s

  run kubectl exec pod-ipvlan-pbr -- ip -d link show net1
  assert_success
  assert_output --partial "ipvlan"

  # The PBR table holds the gateway link route and the destination route.
  run kubectl exec pod-ipvlan-pbr -- ip route show table $TABLE_ID
  assert_success
  assert_output --partial "169.254.201.1 dev net1 scope link"
  assert_output --partial "169.254.202.0/24 via 169.254.201.1 dev net1"

  run kubectl exec pod-ipvlan-pbr -- ip rule show
  assert_success
  assert_output --regexp "32000:[[:space:]]+from 169.254.201.10 lookup $TABLE_ID"
  assert_output --regexp "32000:[[:space:]]+from all to 169.254.202.0/24 lookup $TABLE_ID"

  # Connectivity is only possible through the PBR table: the pod's main table
  # has no route to 169.254.202.1.
  run kubectl exec pod-ipvlan-pbr -- ping -c 1 -W 2 169.254.202.1
  assert_success

  # The parent interface still exists on the host.
  run docker exec "$NODE_NAME" ip link show ipvlan-pbr-a
  assert_success
}

@test "test metric server is up and operating on host" {
  # Run a temporary pod to access metrics
  kubectl run test-metrics \
    --image registry.k8s.io/e2e-test-images/agnhost:2.54 \
    --overrides='{"spec": {"hostNetwork": true}}' \
    --restart=Never \
    --command \
    -- sh -c "curl --silent localhost:9177/metrics | grep process_start_time_seconds >/dev/null && echo ok || echo fail"

  # Wait for completion and verify output
  kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/test-metrics --timeout=5s
  assert_equal "$(kubectl logs test-metrics)" "ok"
}

@test "validate advanced network configurations with dummy" {
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link add dummy0 type dummy"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set up dev dummy0"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_advanced.yaml

  # Wait for the pod to become ready
  kubectl wait --for=condition=ready pod/pod-advanced-cfg --timeout=30s

  # Validate mtu and hardware address
  run kubectl exec pod-advanced-cfg -- ip addr show dranet0
  assert_success
  assert_output --partial "169.254.169.14/24"
  assert_output --partial "mtu 4321"
  assert_output --partial "00:11:22:33:44:55"

  # Validate ethtool settings inside the pod for interface dranet0
  run kubectl exec pod-advanced-cfg -- ash -c "apk add ethtool && ethtool -k dranet0"
  assert_success
  assert_output --partial "tcp-segmentation-offload: off"
  assert_output --partial "generic-receive-offload: off"
  assert_output --partial "large-receive-offload: off"
}

# Test case for validating Big TCP configurations.
@test "validate big tcp network configurations on dummy interface" {
  docker exec "$CLUSTER_NAME"-worker2 bash -c "ip link add dummy0 type dummy"
  docker exec "$CLUSTER_NAME"-worker2 bash -c "ip link set up dev dummy0"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_bigtcp.yaml
  kubectl wait --for=condition=ready pod/pod-bigtcp-test --timeout=120s

  run kubectl exec pod-bigtcp-test -- ip -d link show dranet1
  assert_success

  assert_output --partial "mtu 8896"
  assert_output --partial "gso_max_size 65536"
  assert_output --partial "gro_max_size 65536"
  assert_output --partial "gso_ipv4_max_size 65536"
  assert_output --partial "gro_ipv4_max_size 65536"

  run kubectl exec pod-bigtcp-test -- ash -c "apk add ethtool && ethtool -k dranet1"
  assert_success
  assert_output --partial "tcp-segmentation-offload: on"
  assert_output --partial "generic-receive-offload: on"
  assert_output --partial "large-receive-offload: off"
}


# Test case for validating ebpf attributes are exposed via resource slice.
@test "validate bpf filter attributes" {
  setup_bpf_device

  run docker exec "$CLUSTER_NAME"-worker2 bash -c "tc filter show dev dummy0 ingress"
  assert_success
  assert_output --partial "dummy_bpf.o:[classifier] direct-action"

  for attempt in {1..4}; do
    run kubectl get resourceslices --field-selector spec.nodeName="$CLUSTER_NAME"-worker2 -o jsonpath='{.items[0].spec.devices[?(@.name=="dummy0")].attributes.dra\.net\/ebpf.bool}'
    if [ "$status" -eq 0 ] && [[ "$output" == "true" ]]; then
      break
    fi
    if (( attempt < 4 )); then
      sleep 5
    fi
  done
  assert_success
  assert_output "true"

  # Validate bpfName attribute
  run kubectl get resourceslices --field-selector spec.nodeName="$CLUSTER_NAME"-worker2 -o jsonpath='{.items[0].spec.devices[?(@.name=="dummy0")].attributes.dra\.net\/tcFilterNames.string}'
  assert_success
  assert_output "dummy_bpf.o:[classifier]"
}

@test "validate tcx bpf filter attributes" {
  setup_bpf_device

  setup_tcx_filter

  run docker exec "$CLUSTER_NAME"-worker2 bash -c "./bpftool net show dev dummy0"
  assert_success
  assert_output --partial "tcx/ingress handle_ingress prog_id"

  # Wait for the interface to be discovered
  sleep 5

  # Validate bpf attribute is true
  run kubectl get resourceslices --field-selector spec.nodeName="$CLUSTER_NAME"-worker2 -o jsonpath='{.items[0].spec.devices[?(@.name=="dummy0")].attributes.dra\.net\/ebpf.bool}'
  assert_success
  assert_output "true"

  # Validate bpfName attribute
  run kubectl get resourceslices --field-selector spec.nodeName="$CLUSTER_NAME"-worker2 -o jsonpath='{.items[0].spec.devices[?(@.name=="dummy0")].attributes.dra\.net\/tcxProgramNames.string}'
  assert_success
  assert_output "handle_ingress"
}

@test "validate bpf programs are removed" {
  setup_bpf_device

  setup_tcx_filter

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_disable_ebpf.yaml
  kubectl wait --for=condition=ready pod/pod-ebpf --timeout=120s

  ensure_bpftool
  run kubectl cp "$BATS_TEST_DIRNAME"/bpftool pod-ebpf:/bpftool
  assert_success

  run kubectl exec pod-ebpf -- ash -c "chmod +x /bpftool && /bpftool net show dev dummy0"
  assert_success
  refute_output --partial "tcx/ingress handle_ingress prog_id"
  refute_output --partial "dummy_bpf.o:[classifier]"
}

# Test case for validating multiple devices allocated to the same pod.
@test "2 dummy interfaces with IP addresses ResourceClaimTemplate" {
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link add dummy0 type dummy"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set up dev dummy0"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip addr add 169.254.169.13/32 dev dummy0"

  docker exec "$CLUSTER_NAME"-worker bash -c "ip link add dummy1 type dummy"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set up dev dummy1"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip addr add 169.254.169.14/32 dev dummy1"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaimtemplate_double.yaml
  wait_for_ready_pods app=MyApp 30s
  POD_NAME=$(kubectl get pods -l app=MyApp -o name)
  run kubectl exec $POD_NAME -- ip addr show dummy0
  assert_success
  assert_output --partial "169.254.169.13"
  run kubectl exec $POD_NAME -- ip addr show dummy1
  assert_success
  assert_output --partial "169.254.169.14"
  run kubectl get resourceclaims -o=jsonpath='{.items[0].status.devices[*]}'
  assert_success
  assert_output --partial "169.254.169.13"
  assert_output --partial "169.254.169.14"
}

@test "reapply pod with dummy resource claim" {
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link add dummy8 type dummy"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set up dummy8"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip addr add 169.254.169.14/32 dev dummy8"

  # Apply the resource claim template and deployment
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/repeatresourceclaimtemplate.yaml
  wait_for_ready_pods app=reapplyApp 30s
  POD_NAME=$(kubectl get pods -l app=reapplyApp -o name)
  run kubectl exec $POD_NAME -- ip addr show dummy8
  assert_success
  assert_output --partial "169.254.169.14"
  # TODO list the specific resourceclaim and the networkdata
  run kubectl get resourceclaims -o yaml
  assert_success
  assert_output --partial "169.254.169.14"

  # Delete the deployment and wait for the resource claims to be removed
  kubectl delete deployment/server-deployment-reapply --wait --timeout=30s
  kubectl wait --for delete pod -l app=reapplyApp

  # Reapply the IP, dummy devices do not have the ability to reclaim the IP
  # when moved back into host NS.
  docker exec "$CLUSTER_NAME"-worker bash -c "ip addr add 169.254.169.14/32 dev dummy8"

  # Reapply the deployment, should reclaim the device
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/repeatresourceclaimtemplate.yaml
  wait_for_ready_pods app=reapplyApp 30s
  POD_NAME=$(kubectl get pods -l app=reapplyApp -o name)
  run kubectl exec $POD_NAME -- ip addr show dummy8
  assert_success
  assert_output --partial "169.254.169.14"
  # TODO list the specific resourceclaim and the networkdata
  run kubectl get resourceclaims -o yaml
  assert_success
  assert_output --partial "169.254.169.14"

}

@test "driver should gracefully shutdown when terminated" {
  # node1 will be labeled such that it stops running the dranet pod.
  node1=$(kubectl get nodes -l '!node-role.kubernetes.io/control-plane' -o jsonpath='{.items[0].metadata.name}')
  kubectl label node "${node1}" e2e-test-do-not-schedule=true
  # node 2 will continue to run the dranet pod.
  node2=$(kubectl get nodes -l '!node-role.kubernetes.io/control-plane' -o jsonpath='{.items[1].metadata.name}')

  # Add affinity to only schedule on nodes without the
  # "e2e-test-do-not-schedule" label. This allows the pods on the specific node
  # to be deleted (and prevents automatic recreation on it)
  kubectl patch daemonset dranet -n kube-system --type='merge' --patch-file=<(cat <<EOF
spec:
  template:
    spec:
      affinity:
        nodeAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            nodeSelectorTerms:
            - matchExpressions:
              - key: e2e-test-do-not-schedule
                operator: DoesNotExist
EOF
)
  kubectl rollout status ds/dranet --namespace=kube-system

  # After graceful shutdown of the driver from node1, the DRA plugin socket
  # files should have been deleted.
  run docker exec "${node1}" test -S /var/lib/kubelet/plugins/dra.net/dra.sock
  assert_failure
  run docker exec "${node1}" test -S /var/lib/kubelet/plugins_registry/dra.net-reg.sock
  assert_failure

  # For comparison, node2 should have the files present since the dranet pod is
  # still runnning on it.
  docker exec "${node2}" test -S /var/lib/kubelet/plugins/dra.net/dra.sock
  docker exec "${node2}" test -S /var/lib/kubelet/plugins_registry/dra.net-reg.sock

  # Remove affinity from DRANET DaemonSet to revert it back to original
  kubectl patch daemonset dranet -n kube-system --type='merge' --patch-file=<(cat <<EOF
spec:
  template:
    spec:
      affinity:
EOF
)
  kubectl rollout status ds/dranet --namespace=kube-system
}

@test "unprepare claims on driver restart after pod deletion during driver downtime" {
  local NODE_NAME="$CLUSTER_NAME"-worker
  local DUMMY_IFACE="dummy-downtime"

  docker exec "$NODE_NAME" bash -c "ip link add $DUMMY_IFACE type dummy"
  docker exec "$NODE_NAME" bash -c "ip link set up dev $DUMMY_IFACE"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim.yaml
  
  wait_for_ready_pods app=pod 30s

  local POD_NAME
  POD_NAME=$(kubectl get pods -l app=pod -o name)
  local POD_UID
  POD_UID=$(kubectl get "$POD_NAME" -o jsonpath='{.metadata.uid}')

  # Turn down the dranet driver on NODE_NAME by scheduling it off
  kubectl label node "$NODE_NAME" e2e-test-do-not-schedule=true
  kubectl patch daemonset dranet -n kube-system --type='merge' --patch-file=<(cat <<EOF
spec:
  template:
    spec:
      affinity:
        nodeAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            nodeSelectorTerms:
            - matchExpressions:
              - key: e2e-test-do-not-schedule
                operator: DoesNotExist
EOF
)
  kubectl rollout status ds/dranet --namespace=kube-system

  # Delete the pod forcefully. Verify the pod is immediately removed from the API server.
  kubectl delete "$POD_NAME" --force
  run kubectl get "$POD_NAME"
  assert_failure

  # Inspect the bbolt database for the deleted pod configs. The pod configs should
  # still exist since driver is offline. Stream the database file using cat, redirect
  # it to the local test path, and read the keys for the deleted pod using bbolt CLI.
  docker exec "$NODE_NAME" cat /var/run/dranet/dranet.db > "$BATS_TEST_DIRNAME/../_artifacts/dranet.db"
  go run go.etcd.io/bbolt/cmd/bbolt@latest keys "$BATS_TEST_DIRNAME/../_artifacts/dranet.db" pod_configs "$POD_UID" > /dev/null 2>&1

  # Restore the dranet driver on NODE_NAME by reverting affinity patch and removing node label.
  # Verify the driver is restarted sucsessfully on the node.
  kubectl patch daemonset dranet -n kube-system --type='merge' --patch-file=<(cat <<EOF
spec:
  template:
    spec:
      affinity:
EOF
)
  kubectl label node "$NODE_NAME" e2e-test-do-not-schedule-
  kubectl wait --namespace=kube-system --for=create --for=condition=Ready pod -l app=dranet --field-selector spec.nodeName="$NODE_NAME" --timeout=60s

  # The driver should asynchronously process the cleanup after the restart.
  # Inspect the bbolt database again to verify the pod configs have been deleted.
  local retries=10
  local wait_sec=2
  local removed=false

  for ((i=1; i<=retries; i++)); do
    if ! docker exec "$NODE_NAME" cat /var/run/dranet/dranet.db > "$BATS_TEST_DIRNAME/../_artifacts/dranet.db"; then
      sleep $wait_sec
      continue
    fi
    if ! go run go.etcd.io/bbolt/cmd/bbolt@latest keys "$BATS_TEST_DIRNAME/../_artifacts/dranet.db" pod_configs "$POD_UID" > /dev/null 2>&1; then
      removed=true
      break
    fi
    sleep $wait_sec
  done

  [ "$removed" = "true" ]
}


@test "permanent neighbor entry is copied to pod namespace" {
  local NODE_NAME="$CLUSTER_NAME"-worker
  local DUMMY_IFACE="dummy-neigh"
  local NEIGH_IP="192.168.1.1"
  local NEIGH_MAC="00:11:22:33:44:55"
  local NEIGH_IPV6="2001:db8::1"
  local NEIGH_MAC_IPV6="00:aa:bb:cc:dd:ee"

  # Create a dummy interface on the worker node
  docker exec "$NODE_NAME" bash -c "ip link add $DUMMY_IFACE type dummy"
  docker exec "$NODE_NAME" bash -c "ip link set up dev $DUMMY_IFACE"
  docker exec "$NODE_NAME" bash -c "ip addr add 169.254.169.15/32 dev $DUMMY_IFACE"

  # Add a permanent neighbor entry on the worker node
  docker exec "$NODE_NAME" bash -c "ip neigh add $NEIGH_IP lladdr $NEIGH_MAC dev $DUMMY_IFACE nud permanent"
  docker exec "$NODE_NAME" bash -c "ip -6 neigh add $NEIGH_IPV6 lladdr $NEIGH_MAC_IPV6 dev $DUMMY_IFACE nud permanent"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim.yaml
  wait_for_ready_pods app=pod 30s

  # Get the pod name
  POD_NAME=$(kubectl get pods -l app=pod -o name)

  # Verify the neighbor entry inside the pod's network namespace
  run kubectl exec "$POD_NAME" -- ip neigh show
  assert_success
  assert_output --partial "$NEIGH_IP dev eth99 lladdr $NEIGH_MAC PERM"
  assert_output --partial "$NEIGH_IPV6 dev eth99 lladdr $NEIGH_MAC_IPV6 PERM"
}

@test "route rules and routes with non-default table are copied to pod namespace" {
  local NODE_NAME="$CLUSTER_NAME"-worker
  local DUMMY_IFACE="dummy-rules"
  local ROUTE_DST="10.10.10.0/24"
  local ROUTE_GW="169.254.169.1"
  local TABLE_ID="100"
  local RULE_PRIORITY="500"
  local RULE_SRC="10.20.30.0/24"

  # Create a dummy interface on the worker node
  docker exec "$NODE_NAME" bash -c "ip link add $DUMMY_IFACE type dummy"
  docker exec "$NODE_NAME" bash -c "ip link set up dev $DUMMY_IFACE"
  docker exec "$NODE_NAME" bash -c "ip addr add 169.254.169.13/24 dev $DUMMY_IFACE"

  # Add a route with a non-default table
  docker exec "$NODE_NAME" bash -c "ip route add $ROUTE_DST via $ROUTE_GW dev $DUMMY_IFACE table $TABLE_ID"

  # Add a rule
  docker exec "$NODE_NAME" bash -c "ip rule add from $RULE_SRC table $TABLE_ID priority $RULE_PRIORITY"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim.yaml
  wait_for_ready_pods app=pod 30s

  # Get the pod name
  POD_NAME=$(kubectl get pods -l app=pod -o name)

  # Verify the route entry inside the pod's network namespace
  run kubectl exec "$POD_NAME" -- ip route show table $TABLE_ID
  assert_success
  assert_output --partial "$ROUTE_DST via $ROUTE_GW dev eth99"

  # Verify the rule entry inside the pod's network namespace
  run kubectl exec "$POD_NAME" -- ip rule show
  assert_success
  assert_output --regexp "$RULE_PRIORITY:[[:space:]]+from $RULE_SRC lookup $TABLE_ID"
}

@test "dummy interface with IPv6 subnet route" {
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link add type dummy"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set dev dummy0 name dummy-ipv6"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip -6 addr add fd36::3:0:e:0:0/96 dev dummy-ipv6"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set up dev dummy-ipv6"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_ipv6_subnet.yaml
  wait_for_ready_pods app=pod-ipv6 30s

  POD_NAME=$(kubectl get pods -l app=pod-ipv6 -o name)
  run kubectl exec "$POD_NAME" -- ip -6 route show
  assert_success
  assert_output --partial "fd36::3:0:e:0:0/96 dev dummy-ipv6 proto kernel metric 256 pref medium"
  refute_output --partial "fd36::3:0:e:0:0/96 dev dummy-ipv6 metric 1024 pref medium"
}


@test "validate pbr configuration" {
  local NODE_NAME="$CLUSTER_NAME"-worker
  
  # Create veth pairs for Pod1 <-> Router and Pod2 <-> Router
  # pbr-test-pod-1 connects to pbr-test-router-1 (Router Interface 1)
  docker exec "$NODE_NAME" bash -c "ip link add pbr-test-pod-1 type veth peer name pbr-rtr-1"
  docker exec "$NODE_NAME" bash -c "ip link set up dev pbr-test-pod-1"
  docker exec "$NODE_NAME" bash -c "ip link set up dev pbr-rtr-1"

  # pbr-test-pod-2 connects to pbr-test-router-2 (Router Interface 2)
  docker exec "$NODE_NAME" bash -c "ip link add pbr-test-pod-2 type veth peer name pbr-rtr-2"
  docker exec "$NODE_NAME" bash -c "ip link set up dev pbr-test-pod-2"
  docker exec "$NODE_NAME" bash -c "ip link set up dev pbr-rtr-2"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_pbr.yaml
  
  wait_for_ready_pods app=pod-pbr-1 60s
  wait_for_ready_pods app=pod-pbr-router 60s
  wait_for_ready_pods app=pod-pbr-2 60s

  POD_1=$(kubectl get pods -l app=pod-pbr-1 -o name)
  
  # Verify PBR routing: Ping from Pod 1 (192.168.100.10) to Pod 2 (192.168.200.10) via Router
  # Traffic MUST use Table 100 to reach the gateway (192.168.100.2 - Router).
  # Router then forwards to 192.168.200.2 which is its own interface on the other side?
  # Interface 1: 192.168.100.2/24 (connected to pod-pbr-1)
  # Interface 2: 192.168.200.2/24 (connected to pod-pbr-2)
  # Pod-pbr-1 routes 192.168.200.0/24 via 192.168.100.2.
  # Pod-pbr-2 has IP 192.168.200.10.
  
  run kubectl exec -it $POD_1 -- ping -c 1 192.168.200.10
  assert_success
}

@test "validate vrf routing" {
  local NODE_NAME="$CLUSTER_NAME"-worker
  
  # Create veth pairs for Pod1 <-> Router and Pod2 <-> Router
  # vrf-test-pod-1 connects to vrf-test-router-1 (Router Interface 1)
  docker exec "$NODE_NAME" bash -c "ip link add vrf-test-pod-1 type veth peer name vrf-rtr-1"
  docker exec "$NODE_NAME" bash -c "ip link set up dev vrf-test-pod-1"
  docker exec "$NODE_NAME" bash -c "ip link set up dev vrf-rtr-1"

  # vrf-test-pod-2 connects to vrf-test-router-2 (Router Interface 2)
  docker exec "$NODE_NAME" bash -c "ip link add vrf-test-pod-2 type veth peer name vrf-rtr-2"
  docker exec "$NODE_NAME" bash -c "ip link set up dev vrf-test-pod-2"
  docker exec "$NODE_NAME" bash -c "ip link set up dev vrf-rtr-2"

  # Apply manifests for three pods
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_vrf.yaml

  wait_for_ready_pods app=pod-vrf-1 60s
  wait_for_ready_pods app=pod-vrf-router 60s
  wait_for_ready_pods app=pod-vrf-2 60s

  POD_1=$(kubectl get pods -l app=pod-vrf-1 -o name)
  
  # Verify ping from Pod 1 to Pod 2 via the Router.
  # Traffic flow: Pod1(eth1) -> Router(eth1) -> Router(eth2) -> Pod2(eth1)
  # We use -I eth1 to force usage of the VRF domain/interface.
  run kubectl exec -it $POD_1 -- ping -I eth1 -c 1 10.10.20.1
  assert_success
}

@test "allocated device in ResourceSlice remains unchanged" {
  local NODE_NAME="$CLUSTER_NAME"-worker
  local DUMMY_IFACE="dummy0"

  # 0. Save original daemonset container args and enable the feature gate
  local ORIGINAL_ARGS
  ORIGINAL_ARGS=$(kubectl get daemonset dranet -n kube-system -o jsonpath='{.spec.template.spec.containers[0].args}')
  kubectl patch daemonset dranet -n kube-system --type='json' -p='[{"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "--feature-gates=PersistentResourceSliceAttributes=true"}]'
  kubectl rollout status -n kube-system daemonset/dranet --timeout=90s

  # 1. Create a dummy interface on the worker node
  docker exec "$NODE_NAME" bash -c "ip link add $DUMMY_IFACE type dummy"
  docker exec "$NODE_NAME" bash -c "ip link set up dev $DUMMY_IFACE"

  # 2. Wait for it to be discovered and published to the ResourceSlice
  sleep 5
  run kubectl get resourceslices -o jsonpath='{.items[*].spec.devices[*].name}'
  assert_success
  assert_output --partial "$DUMMY_IFACE"

  # Retrieve its original attributes before allocation
  local ORIGINAL_ATTRIBUTES
  ORIGINAL_ATTRIBUTES=$(kubectl get resourceslices -o jsonpath="{.items[*].spec.devices[?(@.name=='$DUMMY_IFACE')].attributes}")

  # Ensure the retrieved values are not empty
  [ -n "$ORIGINAL_ATTRIBUTES" ]

  # 3. Apply the resource claim (allocating dummy0) and start the Pod
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim.yaml
  wait_for_ready_pods app=pod 30s

  # 4. Verify that the allocated dummy0 device attributes are still present and correct
  run kubectl get resourceslices -o jsonpath="{.items[*].spec.devices[?(@.name=='$DUMMY_IFACE')].attributes}"
  assert_success
  assert_output "$ORIGINAL_ATTRIBUTES"

  # 5. Restart the DRANET daemonset to test persistence
  kubectl rollout restart -n kube-system daemonset/dranet
  kubectl rollout status -n kube-system daemonset/dranet --timeout=90s

  # 6. Verify that the allocated device attributes are still correct after daemon restart
  run kubectl get resourceslices -o jsonpath="{.items[*].spec.devices[?(@.name=='$DUMMY_IFACE')].attributes}"
  assert_success
  assert_output "$ORIGINAL_ATTRIBUTES"

  # 7. Clean up Pod, Claim, Interface and restore original daemonset args
  kubectl delete -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim.yaml --ignore-not-found
  kubectl wait --for delete pod/pod1 --timeout=30s
  docker exec "$NODE_NAME" ip link delete $DUMMY_IFACE || true

  kubectl patch daemonset dranet -n kube-system --type='json' -p="[{\"op\": \"replace\", \"path\": \"/spec/template/spec/containers/0/args\", \"value\": $ORIGINAL_ARGS}]"
  kubectl rollout status -n kube-system daemonset/dranet --timeout=90s
}

@test "DHCP ResourceClaim obtains a lease when the server drops the first DISCOVER" {
  local NODE_NAME="$CLUSTER_NAME"-worker
  # dhcp-cli goes to the Pod, dhcp-srv stays on the node with the DHCP server.
  docker exec "$NODE_NAME" bash -c "ip link add dhcp-cli type veth peer name dhcp-srv"
  docker exec "$NODE_NAME" bash -c "ip addr add 192.0.2.1/24 dev dhcp-srv"
  docker exec "$NODE_NAME" bash -c "ip link set up dev dhcp-srv"
  docker exec "$NODE_NAME" bash -c "ip link set up dev dhcp-cli"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/dhcp_server.yaml
  wait_for_ready_pods app=dhcp-server 60s

  # Drop the first DHCP packet the server receives, so only a retransmitted
  # DISCOVER gets an OFFER.
  docker exec "$NODE_NAME" bash -c "iptables -w -A INPUT -i dhcp-srv -p udp --dport 67 -m statistic --mode nth --every 100 --packet 0 -j DROP"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_dhcp.yaml
  wait_for_ready_pods app=pod-dhcp 60s

  run kubectl exec pod-dhcp -- ip -4 addr show eth99
  assert_success
  assert_output --partial "192.0.2.1"

  # The first DISCOVER was dropped, so the lease came from a retransmit.
  run docker exec "$NODE_NAME" bash -c "iptables -w -L INPUT -v -n -x | awk '/dhcp-srv/ && /statistic/ {print \$1}'"
  assert_output "1"
  run kubectl logs dhcp-server
  assert_success
  assert_output --partial "sending ACK"
}

@test "KEP-5304 device metadata is mounted read-only and cleaned up" {
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link add dummy0 type dummy"
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link set up dev dummy0"

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim.yaml
  wait_for_ready_pods app=pod 30s

  local CLAIM_META_PATH="/var/run/kubernetes.io/dra-device-attributes/resourceclaims/dummy-interface-static-ip/req-dummy/dra.net-metadata.json"
  run kubectl exec pod1 -- cat "$CLAIM_META_PATH"
  assert_success
  assert_output --partial '"apiVersion": "metadata.resource.k8s.io/v1beta1"'
  assert_output --partial '"apiVersion": "metadata.resource.k8s.io/v1alpha1"'
  assert_output --partial '"interfaceName": "eth99"'
  assert_output --partial '169.254.169.13/24'

  # Metadata file must be mounted read-only inside the container.
  run kubectl exec pod1 -- sh -c "echo test >> $CLAIM_META_PATH"
  assert_failure

  # Host metadata directory must be cleaned up after pod deletion and unprepare.
  kubectl delete -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim.yaml --wait=true
  local cleaned=false
  for _ in $(seq 1 15); do
    if ! docker exec "$CLUSTER_NAME"-worker test -e /var/lib/kubelet/plugins/dra.net/dra-device-metadata/default_dummy-interface-static-ip; then
      cleaned=true
      break
    fi
    sleep 1
  done
  [ "$cleaned" = "true" ]

  # Remove dummy0 from worker and wait for its ResourceSlice to drop it so the
  # template claim below can only match dummy0 on worker2.
  docker exec "$CLUSTER_NAME"-worker bash -c "ip link del dummy0"
  local removed=false
  local worker_devices
  for _ in $(seq 1 15); do
    if worker_devices=$(kubectl get resourceslices --field-selector "spec.nodeName=${CLUSTER_NAME}-worker" -o jsonpath='{.items[*].spec.devices[*].name}') && ! grep -qw dummy0 <<< "$worker_devices"; then
      removed=true
      break
    fi
    sleep 1
  done
  [ "$removed" = "true" ]

  # Verify ResourceClaimTemplate metadata path layout as well.
  docker exec "$CLUSTER_NAME"-worker2 bash -c "ip link add dummy0 type dummy"
  docker exec "$CLUSTER_NAME"-worker2 bash -c "ip addr add 169.254.169.14/32 dev dummy0"
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaimtemplate.yaml
  wait_for_ready_pods app=MyApp 30s

  local POD_NAME
  POD_NAME=$(kubectl get pods -l app=MyApp -o name)
  local TPL_META_PATH="/var/run/kubernetes.io/dra-device-attributes/resourceclaimtemplates/phy-interfaces/phy-interfaces-template/dra.net-metadata.json"
  run kubectl exec "$POD_NAME" -- cat "$TPL_META_PATH"
  assert_success
  assert_output --partial '"podClaimName": "phy-interfaces"'
  assert_output --partial '"interfaceName": "dummy0"'
  assert_output --partial '169.254.169.14/32'
}

@test "vfio claim is refused for a device that is not a PCI function" {
  PCI_TEST_NODE="$CLUSTER_NAME-worker"
  docker exec "$PCI_TEST_NODE" bash -c "ip link add dummy0 type dummy"
  docker exec "$PCI_TEST_NODE" bash -c "ip link set up dev dummy0"
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml

  run wait_for_pci_topology '[.[] | select(.name == "dummy0")] | length == 1 and all(.[]; .attributes | has("dra.net/vfio") | not)'
  assert_success

  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_vfio.yaml
  run wait_for_claim_prepare_failure dummy-interface-vfio "vfio requires a PCI device"
  assert_success
}

@test "a PCI function that can be bound to vfio-pci publishes dra.net/vfio and its PCI bus ID in the device metadata" {
  PCI_TEST_NODE="$CLUSTER_NAME-worker"
  docker exec "$PCI_TEST_NODE" test -d /sys/kernel/iommu_groups || skip "the kernel has no IOMMU support"
  kubectl get daemonset dranet -n kube-system -o json |
    jq '.spec' > "$BATS_TEST_TMPDIR/pci-original-spec.json"
  PCI_TEST_ROOT=$(docker exec "$PCI_TEST_NODE" mktemp -d /var/tmp/dranet-vfio.XXXXXX)

  # Two real netdevs on two synthetic PCI functions. Only 0000:ee:00.0 has an
  # IOMMU group, so only it can be bound to vfio-pci.
  docker exec -i "$PCI_TEST_NODE" bash -es -- "$PCI_TEST_ROOT" <<'EOF'
root=$1
mkdir -p "$root/net" "$root/pci" "$root/drivers/dummy" "$root/drivers/vfio-pci" "$root/iommu_groups/7/devices"
cp -a /sys/class/net/. "$root/net/"
# Kind's runtime hook bind-mounts these DMI files when starting a container.
mkdir -p "$root/devices/virtual/dmi/id"
touch "$root/devices/virtual/dmi/id/product_name" "$root/devices/virtual/dmi/id/product_uuid"
mkdir -p "$root/devices/system/node/node0/hugepages"
printf 'Node 0 MemTotal: 1024 kB\n' > "$root/devices/system/node/node0/meminfo"
printf '10\n' > "$root/devices/system/node/node0/distance"
printf '0\n' > "$root/devices/system/node/online"
for fn in 0 1; do
  ip link add "pcivfio$fn" type dummy
  ip link set "pcivfio$fn" up
  dev="$root/devices/pci0000:ee/0000:ee:00.$fn"
  mkdir -p "$dev/net/pcivfio$fn"
  printf 'pci:v00001234d00005678sv00001234sd00000001bc02sc00i00\n' > "$dev/modalias"
  printf '0\n' > "$dev/numa_node"
  ln -s /sys/bus/pci/drivers/dummy "$dev/driver"
  ln -s ../../../devices/pci0000:ee/0000:ee:00.$fn "$root/pci/0000:ee:00.$fn"
  ln -sfn "/sys/devices/pci0000:ee/0000:ee:00.$fn/net/pcivfio$fn" "$root/net/pcivfio$fn"
done
ln -s /sys/kernel/iommu_groups/7 "$root/devices/pci0000:ee/0000:ee:00.0/iommu_group"
ln -s /sys/devices/pci0000:ee/0000:ee:00.0 "$root/iommu_groups/7/devices/0000:ee:00.0"
printf '1234  DRANET Test Vendor\n\t5678  DRANET Test NIC\n\t\t1234 0001  DRANET Test Subsystem\n\nC 02  Network controller\n\t00  Ethernet controller\n' > "$root/pci.ids"
EOF

  # OnDelete prevents other nodes from rolling to this test-only template. The
  # fixture is read-only, so a rebind cannot change it.
  local patch
  patch=$(jq -n --arg root "$PCI_TEST_ROOT" '
    [
      {op: "replace", path: "/spec/updateStrategy", value: {type: "OnDelete"}},
      {op: "add", path: "/spec/template/spec/volumes/-",
       value: {name: "vfio-fixture", hostPath: {path: $root, type: "Directory"}}},
      {op: "add", path: "/spec/template/spec/containers/0/env/-",
       value: {name: "PCIDB_PATH", value: "/run/dranet-vfio/pci.ids"}}
    ] + ([
      {mountPath: "/run/dranet-vfio", subPath: ""},
      {mountPath: "/sys/class/net", subPath: "net"},
      {mountPath: "/sys/bus/pci/devices", subPath: "pci"},
      {mountPath: "/sys/bus/pci/drivers", subPath: "drivers"},
      {mountPath: "/sys/kernel/iommu_groups", subPath: "iommu_groups"},
      {mountPath: "/sys/devices", subPath: "devices"}
    ] | map({op: "add", path: "/spec/template/spec/containers/0/volumeMounts/-",
             value: (. + {name: "vfio-fixture", readOnly: true})}))')
  kubectl patch daemonset dranet -n kube-system --type=json -p "$patch"
  kubectl delete pods -n kube-system -l k8s-app=dranet --field-selector "spec.nodeName=$PCI_TEST_NODE" --wait=true

  # dra.net/vfio is published only when true, and the PCI bus ID is never a
  # ResourceSlice attribute.
  run wait_for_pci_topology '
    [.[] | select(.name == "pci-0000-ee-00-0")] as $eligible |
    [.[] | select(.name == "pci-0000-ee-00-1")] as $blocked |
    ($eligible | length) == 1 and ($blocked | length) == 1 and
    $eligible[0].attributes["dra.net/vfio"].bool == true and
    ($blocked[0].attributes | has("dra.net/vfio") | not) and
    all($eligible[], $blocked[]; .attributes | has("resource.kubernetes.io/pciBusID") | not)'
  assert_success
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/deviceclass.yaml

  # The has() selector allocates the eligible function. Kind has no IOMMU, so
  # the rebind fails on the read-only fixture, after the function was checked.
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_vfio_eligible_vfio.yaml
  run wait_for_claim_prepare_failure vfio-eligible-vfio "bind 0000:ee:00.0 to vfio-pci"
  assert_success
  kubectl delete -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_vfio_eligible_vfio.yaml --wait=true

  # A Pod reads the PCI bus ID of the function from the KEP-5304 metadata file.
  kubectl apply -f "$BATS_TEST_DIRNAME"/../tests/manifests/resourceclaim_vfio_eligible.yaml
  wait_for_ready_pods app=pod-vfio-eligible 60s
  run bash -c "kubectl exec pod-vfio-eligible -- cat /var/run/kubernetes.io/dra-device-attributes/resourceclaims/vfio-eligible/nic/dra.net-metadata.json |
    jq -se '.[0].requests[0].devices[0].attributes[\"resource.kubernetes.io/pciBusID\"].string == \"0000:ee:00.0\"'"
  assert_success
}
