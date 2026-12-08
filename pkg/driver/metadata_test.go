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
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/vishvananda/netlink"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
	"k8s.io/dynamic-resource-allocation/api/metadata"
	metadatav1alpha1 "k8s.io/dynamic-resource-allocation/api/metadata/v1alpha1"
	metadatav1beta1 "k8s.io/dynamic-resource-allocation/api/metadata/v1beta1"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/dynamic-resource-allocation/devicemetadata"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/ptr"
	userns "sigs.k8s.io/dranet/internal/testutils"
	"sigs.k8s.io/dranet/pkg/apis"
)

func decodeAndValidateMetadataFile(t *testing.T, path string) (*metadata.DeviceMetadata, []schema.GroupVersion) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read metadata file %s: %v", path, err)
	}

	var dm metadata.DeviceMetadata
	var valErr error
	if err := devicemetadata.DecodeMetadataFromStream(
		json.NewDecoder(bytes.NewReader(data)), &dm,
		devicemetadata.DecodeMetadataWithValidationResult(&valErr),
	); err != nil {
		t.Fatalf("DecodeMetadataFromStream(%s): %v", path, err)
	}
	if valErr != nil {
		t.Errorf("metadata file %s failed validation: %v", path, valErr)
	}

	// Verify both v1beta1 and v1alpha1 consumers can decode the stream directly.
	var beta metadatav1beta1.DeviceMetadata
	if err := devicemetadata.DecodeMetadataFromStream(json.NewDecoder(bytes.NewReader(data)), &beta); err != nil {
		t.Fatalf("decode as v1beta1 failed: %v", err)
	}
	var alpha metadatav1alpha1.DeviceMetadata
	if err := devicemetadata.DecodeMetadataFromStream(json.NewDecoder(bytes.NewReader(data)), &alpha); err != nil {
		t.Fatalf("decode as v1alpha1 failed: %v", err)
	}

	var versions []schema.GroupVersion
	dec := json.NewDecoder(bytes.NewReader(data))
	for dec.More() {
		var tm metav1.TypeMeta
		if err := dec.Decode(&tm); err != nil {
			t.Fatalf("decode TypeMeta: %v", err)
		}
		gv, err := schema.ParseGroupVersion(tm.APIVersion)
		if err != nil {
			t.Fatalf("parse apiVersion %q: %v", tm.APIVersion, err)
		}
		versions = append(versions, gv)
	}
	return &dm, versions
}

func TestWritePodMetadata(t *testing.T) {
	pciAddr := "0000:3b:00.2"
	netData := &resourceapi.NetworkDeviceData{
		InterfaceName:   "net1",
		HardwareAddress: "02:42:ac:11:00:02",
		IPs:             []string{"10.10.0.5/24"},
	}

	tests := []struct {
		name             string
		claimName        string
		podClaimName     string
		requestRef       string
		wantBaseReq      string
		wantPodClaimName *string
	}{
		{
			name:        "direct ResourceClaim",
			claimName:   "my-nic-claim",
			requestRef:  "nic",
			wantBaseReq: "nic",
		},
		{
			name:             "ResourceClaimTemplate",
			claimName:        "my-pod-nic-abcde",
			podClaimName:     "pod-nic",
			requestRef:       "nic",
			wantBaseReq:      "nic",
			wantPodClaimName: ptr.To("pod-nic"),
		},
		{
			name:        "FirstAvailable subrequest strips suffix from path only",
			claimName:   "subreq-claim",
			requestRef:  "nic/high-speed",
			wantBaseReq: "nic",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			metaDir := t.TempDir()
			snapshot := &resourceapi.Device{
				Name: "pci-0000-3b-00-2",
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					apis.AttrInterfaceName:                          {StringValue: ptr.To("eth1")},
					apis.AttrPCIAddress:                             {StringValue: ptr.To(pciAddr)},
					deviceattribute.StandardDeviceAttributePCIeRoot: {StringValue: ptr.To("pci0000:3a")},
				},
			}
			np := &NetworkDriver{driverName: "dra.net", nodeName: "worker-1", metadataDir: metaDir}
			podCfg := PodConfig{
				DeviceConfigs: map[string]DeviceConfig{
					snapshot.Name: {
						Claim:          types.NamespacedName{Namespace: "default", Name: tc.claimName},
						DeviceSnapshot: snapshot,
						Metadata: &DeviceMetadata{
							Request:      tc.requestRef,
							Pool:         "worker-1",
							ClaimUID:     "claim-uid-1",
							PodClaimName: tc.podClaimName,
						},
					},
				},
			}

			if err := np.writePodMetadata(podCfg, map[string]*resourceapi.NetworkDeviceData{snapshot.Name: netData}); err != nil {
				t.Fatalf("writePodMetadata: %v", err)
			}

			hostPath := filepath.Join(metaDir, "default_"+tc.claimName, tc.wantBaseReq, "metadata.json")
			fi, err := os.Stat(hostPath)
			if err != nil {
				t.Fatalf("stat %s: %v", hostPath, err)
			}
			if got := fi.Mode().Perm(); got != 0644 {
				t.Errorf("mode = %o, want 0644", got)
			}

			dm, versions := decodeAndValidateMetadataFile(t, hostPath)
			wantVersions := []schema.GroupVersion{metadatav1beta1.SchemeGroupVersion, metadatav1alpha1.SchemeGroupVersion}
			if diff := cmp.Diff(wantVersions, versions); diff != "" {
				t.Errorf("versions mismatch (-want +got):\n%s", diff)
			}

			wantDM := &metadata.DeviceMetadata{
				ObjectMeta: metav1.ObjectMeta{
					Name:       tc.claimName,
					Namespace:  "default",
					UID:        "claim-uid-1",
					Generation: 1,
				},
				PodClaimName: tc.wantPodClaimName,
				Requests: []metadata.DeviceMetadataRequest{{
					Name: tc.requestRef,
					Devices: []metadata.Device{{
						Driver: "dra.net",
						Pool:   "worker-1",
						Name:   snapshot.Name,
						Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
							apis.AttrInterfaceName:                          {StringValue: ptr.To("eth1")},
							apis.AttrPCIAddress:                             {StringValue: ptr.To(pciAddr)},
							deviceattribute.StandardDeviceAttributePCIeRoot: {StringValue: ptr.To("pci0000:3a")},
							deviceattribute.StandardDeviceAttributePCIBusID: {StringValue: ptr.To(pciAddr)},
						},
						NetworkData: netData,
					}},
				}},
			}
			if diff := cmp.Diff(wantDM, dm); diff != "" {
				t.Errorf("DeviceMetadata mismatch (-want +got):\n%s", diff)
			}
			if _, mutated := snapshot.Attributes[deviceattribute.StandardDeviceAttributePCIBusID]; mutated {
				t.Errorf("DeviceSnapshot.Attributes was mutated with %s", deviceattribute.StandardDeviceAttributePCIBusID)
			}
		})
	}

	t.Run("groups multi-device request sorted and separates requests", func(t *testing.T) {
		metaDir := t.TempDir()
		claim := types.NamespacedName{Namespace: "prod", Name: "multi"}
		np := &NetworkDriver{driverName: "dra.net", nodeName: "node-a", metadataDir: metaDir}
		podCfg := PodConfig{
			DeviceConfigs: map[string]DeviceConfig{
				"eth1": {Claim: claim, Metadata: &DeviceMetadata{Request: "nics", Pool: "node-a", ClaimUID: "u1"}},
				"eth0": {Claim: claim, Metadata: &DeviceMetadata{Request: "nics", Pool: "node-a", ClaimUID: "u1"}},
				"ib0":  {Claim: claim, Metadata: &DeviceMetadata{Request: "rdma", Pool: "node-a", ClaimUID: "u1"}},
			},
		}
		if err := np.writePodMetadata(podCfg, nil); err != nil {
			t.Fatalf("writePodMetadata: %v", err)
		}

		dmNics, _ := decodeAndValidateMetadataFile(t, filepath.Join(metaDir, "prod_multi", "nics", "metadata.json"))
		if len(dmNics.Requests[0].Devices) != 2 || dmNics.Requests[0].Devices[0].Name != "eth0" || dmNics.Requests[0].Devices[1].Name != "eth1" {
			t.Errorf("nics devices = %+v, want [eth0, eth1]", dmNics.Requests[0].Devices)
		}
		dmRDMA, _ := decodeAndValidateMetadataFile(t, filepath.Join(metaDir, "prod_multi", "rdma", "metadata.json"))
		if len(dmRDMA.Requests[0].Devices) != 1 || dmRDMA.Requests[0].Devices[0].Name != "ib0" {
			t.Errorf("rdma devices = %+v, want [ib0]", dmRDMA.Requests[0].Devices)
		}
	})

	t.Run("respects 32-property attribute cap when deriving pciBusID", func(t *testing.T) {
		attrs := make(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute, resourceapi.ResourceSliceMaxAttributesAndCapacitiesPerDevice)
		attrs[apis.AttrPCIAddress] = resourceapi.DeviceAttribute{StringValue: ptr.To("0000:01:00.0")}
		for i := 1; i < resourceapi.ResourceSliceMaxAttributesAndCapacitiesPerDevice; i++ {
			attrs[resourceapi.QualifiedName(fmt.Sprintf("dra.net/attr%d", i))] = resourceapi.DeviceAttribute{IntValue: ptr.To(int64(i))}
		}
		got := metadataAttributes(&resourceapi.Device{Name: "dev0", Attributes: attrs})
		if len(got) != resourceapi.ResourceSliceMaxAttributesAndCapacitiesPerDevice {
			t.Fatalf("len(attrs) = %d, want %d", len(got), resourceapi.ResourceSliceMaxAttributesAndCapacitiesPerDevice)
		}
		if _, exists := got[deviceattribute.StandardDeviceAttributePCIBusID]; exists {
			t.Errorf("derived %s must not exceed 32-property cap", deviceattribute.StandardDeviceAttributePCIBusID)
		}
	})
}

func TestCreateContainer_MetadataMounts(t *testing.T) {
	const (
		metaDir      = "/var/lib/kubelet/plugins/dra.net/dra-device-metadata"
		req1Host     = metaDir + "/default_claim1/req1/metadata.json"
		req1Dest     = "/var/run/kubernetes.io/dra-device-attributes/resourceclaims/claim1/req1/dra.net-metadata.json"
		req2Host     = metaDir + "/default_claim1/req2/metadata.json"
		req2Dest     = "/var/run/kubernetes.io/dra-device-attributes/resourceclaims/claim1/req2/dra.net-metadata.json"
		tplDest      = "/var/run/kubernetes.io/dra-device-attributes/resourceclaimtemplates/pod-nic/req1/dra.net-metadata.json"
		otherCDIDest = "/var/run/kubernetes.io/dra-device-attributes/resourceclaims/claim1/req1/other.driver-metadata.json"
	)
	claim := types.NamespacedName{Namespace: "default", Name: "claim1"}

	tests := []struct {
		name           string
		metadataDir    string
		devices        map[string]DeviceConfig
		existingMounts []*api.Mount
		wantMounts     []*api.Mount
	}{
		{
			name:        "deduplicates devices sharing a request and sorts deterministically",
			metadataDir: metaDir,
			devices: map[string]DeviceConfig{
				"eth0": {Claim: claim, Metadata: &DeviceMetadata{Request: "req1"}},
				"eth1": {Claim: claim, Metadata: &DeviceMetadata{Request: "req1"}},
				"eth2": {Claim: claim, Metadata: &DeviceMetadata{Request: "req2"}},
			},
			wantMounts: []*api.Mount{
				{Destination: req1Dest, Type: "bind", Source: req1Host, Options: []string{"ro", "bind"}},
				{Destination: req2Dest, Type: "bind", Source: req2Host, Options: []string{"ro", "bind"}},
			},
		},
		{
			name:        "template claim uses resourceclaimtemplates path and coexists with sibling CDI mount",
			metadataDir: metaDir,
			devices: map[string]DeviceConfig{
				"eth0": {Claim: claim, Metadata: &DeviceMetadata{Request: "req1/sub", PodClaimName: "pod-nic"}},
			},
			existingMounts: []*api.Mount{
				{Destination: otherCDIDest, Type: "bind", Source: "/other/metadata.json", Options: []string{"ro", "bind"}},
			},
			wantMounts: []*api.Mount{
				{Destination: tplDest, Type: "bind", Source: req1Host, Options: []string{"ro", "bind"}},
			},
		},
		{
			name:        "skips destination already mounted on container",
			metadataDir: metaDir,
			devices: map[string]DeviceConfig{
				"eth0": {Claim: claim, Metadata: &DeviceMetadata{Request: "req1"}},
				"eth2": {Claim: claim, Metadata: &DeviceMetadata{Request: "req2"}},
			},
			existingMounts: []*api.Mount{
				{Destination: req1Dest, Type: "bind", Source: req1Host, Options: []string{"ro", "bind"}},
			},
			wantMounts: []*api.Mount{
				{Destination: req2Dest, Type: "bind", Source: req2Host, Options: []string{"ro", "bind"}},
			},
		},
		{
			name:        "skips pre-upgrade checkpoint with nil Metadata",
			metadataDir: metaDir,
			devices:     map[string]DeviceConfig{"eth0": {Claim: claim}},
		},
		{
			name:    "skips when metadataDir is empty",
			devices: map[string]DeviceConfig{"eth0": {Claim: claim, Metadata: &DeviceMetadata{Request: "req1"}}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := mustNewPodConfigStore()
			podUID := types.UID("pod-nri")
			for name, cfg := range tc.devices {
				if err := store.SetDeviceConfig(podUID, name, cfg); err != nil {
					t.Fatalf("SetDeviceConfig(%s): %v", name, err)
				}
			}
			np := &NetworkDriver{driverName: "dra.net", metadataDir: tc.metadataDir, podConfigStore: store}
			adjust, _, err := np.CreateContainer(context.Background(),
				&api.PodSandbox{Uid: string(podUID), Name: "p", Namespace: "default"},
				&api.Container{Name: "app", Mounts: tc.existingMounts},
			)
			if err != nil {
				t.Fatalf("CreateContainer: %v", err)
			}
			if diff := cmp.Diff(tc.wantMounts, adjust.Mounts, cmpopts.IgnoreUnexported(api.Mount{})); diff != "" {
				t.Errorf("mounts mismatch (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("survives BoltDB checkpoint restart", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "pod_configs.db")
		podUID := types.UID("pod-restart")

		store1, err := NewPodConfigStore(dbPath)
		if err != nil {
			t.Fatalf("NewPodConfigStore: %v", err)
		}
		if err := store1.SetDeviceConfig(podUID, "eth0", DeviceConfig{
			Claim:    claim,
			Metadata: &DeviceMetadata{Request: "req1", Pool: "node-1", ClaimUID: "uid-1"},
		}); err != nil {
			t.Fatalf("SetDeviceConfig: %v", err)
		}
		if err := store1.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		store2, err := NewPodConfigStore(dbPath)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer store2.Close()

		np := &NetworkDriver{driverName: "dra.net", metadataDir: metaDir, podConfigStore: store2}
		adjust, _, err := np.CreateContainer(context.Background(),
			&api.PodSandbox{Uid: string(podUID), Name: "p", Namespace: "default"},
			&api.Container{Name: "app"},
		)
		if err != nil {
			t.Fatalf("CreateContainer: %v", err)
		}
		want := []*api.Mount{{Destination: req1Dest, Type: "bind", Source: req1Host, Options: []string{"ro", "bind"}}}
		if diff := cmp.Diff(want, adjust.Mounts, cmpopts.IgnoreUnexported(api.Mount{})); diff != "" {
			t.Errorf("mounts after restart mismatch (-want +got):\n%s", diff)
		}
	})
}

func TestUnprepareResourceClaims_CleansMetadataDir(t *testing.T) {
	metaDir := t.TempDir()
	store := mustNewPodConfigStore()
	np := &NetworkDriver{
		driverName:     "dra.net",
		nodeName:       "node-1",
		metadataDir:    metaDir,
		netdb:          newFakeInventoryDB(),
		podConfigStore: store,
	}

	claim := types.NamespacedName{Namespace: "default", Name: "ib-claim"}
	podCfg := PodConfig{
		DeviceConfigs: map[string]DeviceConfig{
			"ib0": {Claim: claim, Metadata: &DeviceMetadata{Request: "rdma", Pool: "node-1", ClaimUID: "uid-ib"}},
		},
	}
	if err := np.writePodMetadata(podCfg, nil); err != nil {
		t.Fatalf("writePodMetadata: %v", err)
	}
	claimDir := filepath.Join(metaDir, "default_ib-claim")
	if _, err := os.Stat(filepath.Join(claimDir, "rdma", "metadata.json")); err != nil {
		t.Fatalf("expected metadata file to exist: %v", err)
	}

	claims := []kubeletplugin.NamespacedObject{{NamespacedName: claim, UID: "uid-ib"}}
	for i := range 2 {
		res, err := np.UnprepareResourceClaims(context.Background(), claims)
		if err != nil || res["uid-ib"] != nil {
			t.Fatalf("UnprepareResourceClaims attempt %d: err=%v, claimErr=%v", i+1, err, res["uid-ib"])
		}
	}
	if _, err := os.Stat(claimDir); !os.IsNotExist(err) {
		t.Errorf("metadata dir %s still exists after Unprepare, stat err = %v", claimDir, err)
	}
}

// TestRunPodSandbox_WritesMetadataSynchronously verifies inside a real network
// namespace that RunPodSandbox moves a netdev and writes KEP-5304 metadata with
// live NetworkData before returning, so CreateContainer bind-mounts it.
func TestRunPodSandbox_WritesMetadataSynchronously(t *testing.T) {
	userns.Run(t, testRunPodSandboxWritesMetadataNamespaced, syscall.CLONE_NEWNET, syscall.CLONE_NEWNS)
}

func testRunPodSandboxWritesMetadataNamespaced(t *testing.T) {
	env := newIPVlanTestEnv(t, 1500)
	metaDir := t.TempDir()
	store := mustNewPodConfigStore()
	podUID := types.UID("pod-netns-meta")
	claimName := "claim-netns"
	devName := env.parent

	parentLink, err := netlink.LinkByName(env.parent)
	if err != nil {
		t.Fatalf("LinkByName(%s): %v", env.parent, err)
	}
	wantMAC := parentLink.Attrs().HardwareAddr.String()

	if err := store.SetDeviceConfig(podUID, devName, DeviceConfig{
		Claim: types.NamespacedName{Namespace: "default", Name: claimName},
		DeviceSnapshot: &resourceapi.Device{
			Name: devName,
			Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				apis.AttrInterfaceName: {StringValue: ptr.To(env.parent)},
				apis.AttrPCIAddress:    {StringValue: ptr.To("0000:00:05.0")},
			},
		},
		NetworkInterfaceConfigInHost: apis.NetworkConfig{Interface: apis.InterfaceConfig{Name: env.parent}},
		NetworkInterfaceConfigInPod:  apis.NetworkConfig{Interface: apis.InterfaceConfig{Name: "net99", Addresses: []string{"192.0.2.55/24"}}},
		Metadata:                     &DeviceMetadata{Request: "nic", Pool: "node-1", ClaimUID: "claim-uid-netns"},
	}); err != nil {
		t.Fatalf("SetDeviceConfig: %v", err)
	}

	np := &NetworkDriver{
		driverName:     "dra.net",
		nodeName:       "node-1",
		metadataDir:    metaDir,
		podConfigStore: store,
		kubeClient:     fake.NewSimpleClientset(),
		eventRecorder:  record.NewFakeRecorder(10),
	}

	pod := &api.PodSandbox{
		Uid:       string(podUID),
		Name:      "pod-netns",
		Namespace: "default",
		Linux:     &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: env.nsPath}}},
	}
	if err := np.RunPodSandbox(context.Background(), pod); err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}

	hostPath := filepath.Join(metaDir, "default_"+claimName, "nic", "metadata.json")
	dm, _ := decodeAndValidateMetadataFile(t, hostPath)
	wantNetData := &resourceapi.NetworkDeviceData{
		InterfaceName:   "net99",
		HardwareAddress: wantMAC,
		IPs:             []string{"192.0.2.55/24"},
	}
	if diff := cmp.Diff(wantNetData, dm.Requests[0].Devices[0].NetworkData); diff != "" {
		t.Errorf("NetworkData mismatch (-want +got):\n%s", diff)
	}
	if got := dm.Requests[0].Devices[0].Attributes[deviceattribute.StandardDeviceAttributePCIBusID].StringValue; got == nil || *got != "0000:00:05.0" {
		t.Errorf("derived pciBusID = %v, want 0000:00:05.0", got)
	}

	adjust, _, err := np.CreateContainer(context.Background(), pod, &api.Container{Name: "app"})
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}
	wantMounts := []*api.Mount{{
		Destination: "/var/run/kubernetes.io/dra-device-attributes/resourceclaims/claim-netns/nic/dra.net-metadata.json",
		Type:        "bind",
		Source:      hostPath,
		Options:     []string{"ro", "bind"},
	}}
	if diff := cmp.Diff(wantMounts, adjust.Mounts, cmpopts.IgnoreUnexported(api.Mount{})); diff != "" {
		t.Errorf("CreateContainer mounts mismatch (-want +got):\n%s", diff)
	}
}

// TestCreateContainer_NRIRuntimeCDICoexistence exercises containerd's real NRI
// adaptation layer alongside pre-existing CDI mounts in the same request dir.
func TestCreateContainer_NRIRuntimeCDICoexistence(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir := t.TempDir()
	rtSock := filepath.Join(dir, "nri.sock")
	emptyDir := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatalf("mkdir empty: %v", err)
	}
	rt := startTestNRIRuntime(t, rtSock, emptyDir, nil)

	metaDir := filepath.Join(dir, "metadata")
	fakeDB := newFakeInventoryDB()
	fakeDB.IsIBOnlyDeviceFunc = func(string) bool { return true }
	fakeDB.GetRDMADeviceNameFunc = func(dev string) (string, error) { return "mlx5_" + dev, nil }
	fakeDB.GetDeviceFunc = func(dev string) (resourceapi.Device, bool) {
		return resourceapi.Device{Name: dev}, true
	}

	np := &NetworkDriver{
		driverName:     "dra.net",
		nodeName:       "node-1",
		metadataDir:    metaDir,
		netdb:          fakeDB,
		rdmaSharedMode: true,
		podConfigStore: mustNewPodConfigStore(),
		kubeClient:     fake.NewSimpleClientset(),
		eventRecorder:  record.NewFakeRecorder(10),
	}

	nriStub, err := stub.New(np, stub.WithPluginName(np.driverName), stub.WithPluginIdx("00"), stub.WithSocketPath(rtSock))
	if err != nil {
		t.Fatalf("stub.New: %v", err)
	}
	np.nriPlugin = nriStub
	runErr := make(chan error, 1)
	go func() { runErr <- np.runNRI(ctx) }()
	for deadline := time.Now().Add(5 * time.Second); np.CheckNRI() != nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for NRI connection")
		}
	}
	defer func() {
		cancel()
		np.nriPlugin.Stop()
		<-runErr
	}()

	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-claim", Namespace: "default", UID: "claim-uid-cdi"},
		Status: resourceapi.ResourceClaimStatus{
			ReservedFor: []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", Name: "pod-cdi", UID: "pod-uid-cdi"}},
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{Request: "req0", Driver: "dra.net", Pool: "node-1", Device: "ib0"},
						{Request: "req0", Driver: "dra.net", Pool: "node-1", Device: "ib1"},
						{Request: "req0", Driver: "other.driver", Pool: "node-1", Device: "gpu0"},
						{Request: "req1", Driver: "dra.net", Pool: "node-1", Device: "ib2"},
					},
				},
			},
		},
	}
	if res, err := np.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim}); err != nil || res[claim.UID].Err != nil {
		t.Fatalf("PrepareResourceClaims = (%v, %v)", res, err)
	}

	pod := &api.PodSandbox{
		Id:        "sb-cdi",
		Uid:       "pod-uid-cdi",
		Name:      "pod-cdi",
		Namespace: "default",
		Linux:     &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/var/run/netns/cdi"}}},
	}
	if err := rt.RunPodSandbox(ctx, &api.RunPodSandboxRequest{Pod: pod}); err != nil {
		t.Fatalf("rt.RunPodSandbox: %v", err)
	}

	req0Host := filepath.Join(metaDir, "default_shared-claim", "req0", "metadata.json")
	req0Dest := "/var/run/kubernetes.io/dra-device-attributes/resourceclaims/shared-claim/req0/dra.net-metadata.json"
	req1Host := filepath.Join(metaDir, "default_shared-claim", "req1", "metadata.json")
	req1Dest := "/var/run/kubernetes.io/dra-device-attributes/resourceclaims/shared-claim/req1/dra.net-metadata.json"
	otherCDIDest := "/var/run/kubernetes.io/dra-device-attributes/resourceclaims/shared-claim/req0/other.driver-metadata.json"

	resp, err := rt.CreateContainer(ctx, &api.CreateContainerRequest{
		Pod: pod,
		Container: &api.Container{
			Id:   "ctr-cdi",
			Name: "app",
			Mounts: []*api.Mount{
				{Destination: otherCDIDest, Type: "bind", Source: "/other/metadata.json", Options: []string{"ro", "bind"}},
				{Destination: req1Dest, Type: "bind", Source: req1Host, Options: []string{"ro", "bind"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("rt.CreateContainer: %v", err)
	}

	want := []*api.Mount{{Destination: req0Dest, Type: "bind", Source: req0Host, Options: []string{"ro", "bind"}}}
	if diff := cmp.Diff(want, resp.GetAdjust().GetMounts(), cmpopts.IgnoreUnexported(api.Mount{})); diff != "" {
		t.Errorf("NRI runtime adjusted mounts mismatch (-want +got):\n%s", diff)
	}
}
