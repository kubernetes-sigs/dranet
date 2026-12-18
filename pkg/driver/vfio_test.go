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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/dranet/internal/nlwrap"
	"sigs.k8s.io/dranet/pkg/apis"
	"sigs.k8s.io/dranet/pkg/inventory"
)

const (
	testVFIODriverName = "dra.net"
	testPCI            = "0000:3b:00.2"
	testDevice         = "pci-0000-3b-00-2"
)

type fakePCIDevice struct {
	driver   string
	override string
	native   string
	exists   bool
}

// fakeBinder simulates the kernel side of a rebind: a probe binds the
// override when one is set and the native driver otherwise.
type fakeBinder struct {
	devices           map[string]*fakePCIDevice
	ops               []string
	failOn            map[string]error
	probeBindsNothing bool
	// autoprobeOff makes a probe without an override bind nothing, as for a
	// VF whose PF has sriov_drivers_autoprobe disabled.
	autoprobeOff bool
	// unloaded is a driver whose module is not loaded, so a probe with it as
	// the override binds nothing.
	unloaded      string
	blocker       string
	hostAddresses []string
	devChars      []LinuxDevice
	devCharsErr   error
	// beforeWrite runs before every sysfs write.
	beforeWrite func()
}

func newFakeBinder() *fakeBinder {
	return &fakeBinder{
		devices: map[string]*fakePCIDevice{
			testPCI: {driver: "bnxt_en", native: "bnxt_en", exists: true},
		},
		failOn: map[string]error{},
		devChars: []LinuxDevice{
			{Path: "/dev/vfio/42", Type: "c", Major: 243, Minor: 0},
			{Path: vfioContainerDevice, Type: "c", Major: 10, Minor: 196},
		},
	}
}

func (f *fakeBinder) write(op string) error {
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	f.ops = append(f.ops, op)
	return f.failOn[strings.Fields(op)[0]]
}

func (f *fakeBinder) Exists(pci string) bool     { return f.devices[pci] != nil && f.devices[pci].exists }
func (f *fakeBinder) Driver(pci string) string   { return f.devices[pci].driver }
func (f *fakeBinder) Override(pci string) string { return f.devices[pci].override }
func (f *fakeBinder) Blocker(string) string      { return f.blocker }

func (f *fakeBinder) SetOverride(pci, driver string) error {
	if err := f.write("override " + driver); err != nil {
		return err
	}
	f.devices[pci].override = driver
	return nil
}

func (f *fakeBinder) Unbind(pci string) error {
	if f.devices[pci].driver == "" {
		return nil
	}
	if err := f.write("unbind"); err != nil {
		return err
	}
	f.devices[pci].driver = ""
	return nil
}

func (f *fakeBinder) Probe(pci string) error {
	if err := f.write("probe"); err != nil {
		return err
	}
	d := f.devices[pci]
	switch {
	case d.driver != "":
	case f.probeBindsNothing && d.override == inventory.VFIODriver:
	case d.override != "" && d.override == f.unloaded:
	case d.override != "":
		d.driver = d.override
	case !f.autoprobeOff:
		d.driver = d.native
	}
	return nil
}

func (f *fakeBinder) HostAddresses(string) ([]string, error) { return f.hostAddresses, nil }
func (f *fakeBinder) DevChars(string) ([]LinuxDevice, error) { return f.devChars, f.devCharsErr }

func vfioClaim(podUID types.UID, device string) *resourcev1.ResourceClaim {
	return &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: "claim-uid", Namespace: "default", Name: "vm-nic"},
		Status: resourcev1.ResourceClaimStatus{
			ReservedFor: []resourcev1.ResourceClaimConsumerReference{{Resource: "pods", Name: "virt-launcher", UID: podUID}},
			Allocation: &resourcev1.AllocationResult{
				Devices: resourcev1.DeviceAllocationResult{
					Results: []resourcev1.DeviceRequestAllocationResult{
						{Driver: testVFIODriverName, Pool: "node-a", Device: device, Request: "nic"},
					},
					Config: []resourcev1.DeviceAllocationConfiguration{{
						Source: resourcev1.AllocationConfigSourceClass,
						DeviceConfiguration: resourcev1.DeviceConfiguration{
							Opaque: &resourcev1.OpaqueDeviceConfiguration{
								Driver:     testVFIODriverName,
								Parameters: runtime.RawExtension{Raw: []byte(`{"vfio":{}}`)},
							},
						},
					}},
				},
			},
		},
	}
}

func newVFIOTestDriver(t *testing.T, b *fakeBinder) (*NetworkDriver, *fakeInventoryDB) {
	t.Helper()
	store, err := NewPodConfigStore(filepath.Join(t.TempDir(), "dranet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := newFakeInventoryDB()
	db.GetDeviceFunc = func(name string) (resourcev1.Device, bool) {
		return resourcev1.Device{
			Name:       name,
			Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{apis.AttrPCIAddress: {StringValue: ptr.To(testPCI)}},
		}, true
	}
	return &NetworkDriver{
		driverName:     testVFIODriverName,
		nodeName:       "node-a",
		netdb:          db,
		podConfigStore: store,
		eventRecorder:  record.NewFakeRecorder(10),
		vfioBinder:     b,
	}, db
}

func prepareVFIO(np *NetworkDriver, claim *resourcev1.ResourceClaim) error {
	return np.prepareDevice(context.Background(), nlwrap.Handle{}, claim, claim.Status.ReservedFor[0].UID,
		claim.Status.Allocation.Devices.Results[0], nil)
}

// storeVFIORecord stores the record a previous prepare of pod-1 left behind.
func storeVFIORecord(t *testing.T, np *NetworkDriver, state VFIOState) {
	t.Helper()
	if err := np.podConfigStore.SetDeviceConfig("pod-1", testDevice, DeviceConfig{
		Claim:                       types.NamespacedName{Namespace: "default", Name: "vm-nic"},
		NetworkInterfaceConfigInPod: apis.NetworkConfig{VFIO: &apis.VFIOConfig{}},
		VFIO:                        &state,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSysfsBinder(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(rel string) string {
		content, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	dev := filepath.Join(sysBusPCIDevices, testPCI)
	write(sysBusPCIProbe, "")
	write(filepath.Join(sysBusPCIDrivers, "bnxt_en", "unbind"), "")
	write(filepath.Join(dev, "driver_override"), "(null)\n")
	b := sysfsBinder{root: root}

	if !b.Exists(testPCI) || b.Exists("0000:3b:00.7") {
		t.Errorf("Exists() does not follow bus/pci/devices")
	}
	if got := b.Override(testPCI); got != "" {
		t.Errorf("Override() = %q, want empty for (null)", got)
	}
	if err := b.Unbind(testPCI); err != nil {
		t.Errorf("Unbind() of an unbound function = %v, want nil", err)
	}
	if err := b.SetOverride(testPCI, inventory.VFIODriver); err != nil {
		t.Fatal(err)
	}
	if got := b.Override(testPCI); got != inventory.VFIODriver {
		t.Errorf("Override() = %q, want %s", got, inventory.VFIODriver)
	}
	if err := b.SetOverride(testPCI, ""); err != nil {
		t.Fatal(err)
	}
	if got := read(filepath.Join(dev, "driver_override")); got != "\n" {
		t.Errorf("clearing driver_override wrote %q, want a newline", got)
	}
	if err := os.Symlink("../../../bus/pci/drivers/bnxt_en", filepath.Join(root, dev, "driver")); err != nil {
		t.Fatal(err)
	}
	if err := b.Unbind(testPCI); err != nil {
		t.Fatal(err)
	}
	if got := read(filepath.Join(sysBusPCIDrivers, "bnxt_en", "unbind")); got != testPCI {
		t.Errorf("Unbind() wrote %q to bnxt_en/unbind, want %s", got, testPCI)
	}
	if err := b.Probe(testPCI); err != nil {
		t.Fatal(err)
	}
	if got := read(sysBusPCIProbe); got != testPCI {
		t.Errorf("Probe() wrote %q to drivers_probe, want %s", got, testPCI)
	}
}

func TestVFIOBindOrder(t *testing.T) {
	b := newFakeBinder()
	if err := vfioBind(b, testPCI); err != nil {
		t.Fatal(err)
	}
	want := []string{"override vfio-pci", "unbind", "probe"}
	if !reflect.DeepEqual(b.ops, want) {
		t.Errorf("ops = %v, want %v", b.ops, want)
	}
	if d := b.devices[testPCI]; d.driver != inventory.VFIODriver || d.override != inventory.VFIODriver {
		t.Errorf("device = %+v, want bound to vfio-pci with the override kept", d)
	}
}

func TestPrepareVFIOFailedBindRollsBack(t *testing.T) {
	tests := []struct {
		name  string
		setup func(b *fakeBinder)
	}{
		{name: "probe binds nothing", setup: func(b *fakeBinder) { b.probeBindsNothing = true }},
		{name: "unbind fails", setup: func(b *fakeBinder) { b.failOn["unbind"] = errors.New("busy") }},
		{name: "probe binds nothing on a VF without autoprobe", setup: func(b *fakeBinder) {
			b.probeBindsNothing = true
			b.autoprobeOff = true
		}},
		{name: "VFIO group device missing", setup: func(b *fakeBinder) { b.devCharsErr = errors.New("no /dev/vfio/42") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newFakeBinder()
			tt.setup(b)
			np, _ := newVFIOTestDriver(t, b)
			if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err == nil {
				t.Fatal("prepare succeeded, want an error")
			}
			if d := b.devices[testPCI]; d.driver != "bnxt_en" || d.override != "" {
				t.Errorf("device after a failed prepare = %+v, want bnxt_en without override", d)
			}
			if _, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice); ok {
				t.Errorf("record kept after the function was bound back")
			}
		})
	}
}

func TestVFIORestore(t *testing.T) {
	tests := []struct {
		name         string
		device       *fakePCIDevice
		autoprobeOff bool
		unloaded     string
		failProbe    bool
		wantErr      bool
		wantDriver   string
		wantOverride string
		wantOps      []string
	}{
		{
			name:       "bound to vfio-pci",
			device:     &fakePCIDevice{driver: "vfio-pci", override: "vfio-pci", native: "bnxt_en", exists: true},
			wantDriver: "bnxt_en",
			wantOps:    []string{"override bnxt_en", "unbind", "probe", "override "},
		},
		{
			name:         "VF whose PF has autoprobe disabled",
			device:       &fakePCIDevice{driver: "vfio-pci", override: "vfio-pci", native: "bnxt_en", exists: true},
			autoprobeOff: true,
			wantDriver:   "bnxt_en",
			wantOps:      []string{"override bnxt_en", "unbind", "probe", "override "},
		},
		{
			name:       "driverless with a stale override",
			device:     &fakePCIDevice{override: "vfio-pci", native: "bnxt_en", exists: true},
			wantDriver: "bnxt_en",
			wantOps:    []string{"override bnxt_en", "probe", "override "},
		},
		{
			name:       "already on the original driver",
			device:     &fakePCIDevice{driver: "bnxt_en", native: "bnxt_en", exists: true},
			wantDriver: "bnxt_en",
		},
		{
			name:       "on the original driver with the override left from an interrupted restore",
			device:     &fakePCIDevice{driver: "bnxt_en", override: "bnxt_en", native: "bnxt_en", exists: true},
			wantDriver: "bnxt_en",
			wantOps:    []string{"override "},
		},
		{
			name:   "device gone after a PF driver reload",
			device: &fakePCIDevice{exists: false},
		},
		{
			name:         "probe fails",
			device:       &fakePCIDevice{driver: "vfio-pci", override: "vfio-pci", native: "bnxt_en", exists: true},
			failProbe:    true,
			wantErr:      true,
			wantOverride: "bnxt_en",
			wantOps:      []string{"override bnxt_en", "unbind", "probe"},
		},
		{
			name:         "original driver not loaded",
			device:       &fakePCIDevice{driver: "vfio-pci", override: "vfio-pci", native: "bnxt_en", exists: true},
			unloaded:     "bnxt_en",
			wantErr:      true,
			wantOverride: "bnxt_en",
			wantOps:      []string{"override bnxt_en", "unbind", "probe"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newFakeBinder()
			b.devices[testPCI] = tt.device
			b.autoprobeOff = tt.autoprobeOff
			b.unloaded = tt.unloaded
			if tt.failProbe {
				b.failOn["probe"] = errors.New("no driver")
			}
			err := vfioRestore(b, testPCI, "bnxt_en")
			if (err != nil) != tt.wantErr {
				t.Fatalf("vfioRestore() = %v, wantErr %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(b.ops, tt.wantOps) {
				t.Errorf("ops = %v, want %v", b.ops, tt.wantOps)
			}
			if d := b.devices[testPCI]; d.exists && (d.driver != tt.wantDriver || d.override != tt.wantOverride) {
				t.Errorf("device = %+v, want driver %q and override %q", d, tt.wantDriver, tt.wantOverride)
			}
		})
	}
}

func TestPrepareVFIORequiresPersistentStore(t *testing.T) {
	b := newFakeBinder()
	np, _ := newVFIOTestDriver(t, b)
	store, err := NewPodConfigStore("")
	if err != nil {
		t.Fatal(err)
	}
	np.podConfigStore = store
	err = prepareVFIO(np, vfioClaim("pod-1", testDevice))
	if err == nil || !strings.Contains(err.Error(), "--db-path") {
		t.Fatalf("prepare = %v, want the persistent store error", err)
	}
	if len(b.ops) != 0 {
		t.Errorf("sysfs written without a persistent store: %v", b.ops)
	}
	if _, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice); ok {
		t.Errorf("record stored without a persistent store")
	}
}

func TestPrepareVFIORecordsOriginalDriverBeforeFirstWrite(t *testing.T) {
	b := newFakeBinder()
	np, _ := newVFIOTestDriver(t, b)
	checked := false
	b.beforeWrite = func() {
		if checked {
			return
		}
		checked = true
		cfg, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice)
		if !ok || cfg.VFIO == nil || cfg.VFIO.OriginalDriver != "bnxt_en" || cfg.VFIO.Bound {
			t.Errorf("first sysfs write happened before the original driver was checkpointed: %+v", cfg.VFIO)
		}
	}
	if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("prepare did not write sysfs")
	}
}

func TestPrepareVFIO(t *testing.T) {
	b := newFakeBinder()
	np, _ := newVFIOTestDriver(t, b)
	claim := vfioClaim("pod-1", testDevice)
	if err := prepareVFIO(np, claim); err != nil {
		t.Fatal(err)
	}
	cfg, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice)
	if !ok || cfg.VFIO == nil {
		t.Fatalf("no VFIO record after prepare: %+v", cfg)
	}
	want := VFIOState{PCIAddress: testPCI, OriginalDriver: "bnxt_en", Bound: true, DevChars: b.devChars}
	if !reflect.DeepEqual(*cfg.VFIO, want) {
		t.Errorf("VFIO record = %+v, want %+v", *cfg.VFIO, want)
	}
	wantMetadata := DeviceMetadata{Request: "nic", Pool: "node-a", ClaimUID: "claim-uid"}
	if cfg.Metadata == nil || *cfg.Metadata != wantMetadata {
		t.Errorf("metadata = %+v, want %+v for the device metadata file", cfg.Metadata, wantMetadata)
	}
	if cfg.NetworkInterfaceConfigInHost.Interface.Name != "" || cfg.NetworkInterfaceConfigInPod.Interface.Name != "" {
		t.Errorf("VFIO device has an interface name, the NRI hooks would treat it as a netdev: %+v", cfg)
	}
	if b.devices[testPCI].driver != inventory.VFIODriver {
		t.Errorf("driver = %q, want vfio-pci", b.devices[testPCI].driver)
	}

	opsAfterPrepare := len(b.ops)
	if err := prepareVFIO(np, claim); err != nil {
		t.Fatalf("repeated prepare = %v", err)
	}
	if len(b.ops) != opsAfterPrepare {
		t.Errorf("repeated prepare wrote sysfs again: %v", b.ops[opsAfterPrepare:])
	}
}

func TestPrepareVFIORefusesUnsafeDevices(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(b *fakeBinder)
		wantErr string
	}{
		{
			name:    "shared IOMMU group",
			setup:   func(b *fakeBinder) { b.blocker = "its IOMMU group 42 is shared with 0000:3b:00.3 (bnxt_en)" },
			wantErr: "IOMMU group 42 is shared",
		},
		{
			name:    "host addresses",
			setup:   func(b *fakeBinder) { b.hostAddresses = []string{"10.0.0.5/24"} },
			wantErr: "host addresses",
		},
		{
			name:    "already on vfio-pci without a record",
			setup:   func(b *fakeBinder) { b.devices[testPCI].driver = inventory.VFIODriver },
			wantErr: "not to a kernel network driver",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newFakeBinder()
			tt.setup(b)
			np, _ := newVFIOTestDriver(t, b)
			err := prepareVFIO(np, vfioClaim("pod-1", testDevice))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("prepare = %v, want an error containing %q", err, tt.wantErr)
			}
			if len(b.ops) != 0 {
				t.Errorf("sysfs written for a refused device: %v", b.ops)
			}
			if _, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice); ok {
				t.Errorf("record stored for a refused device")
			}
		})
	}
}

func TestPrepareVFIOResumesInterruptedBind(t *testing.T) {
	tests := []struct {
		name    string
		device  *fakePCIDevice
		wantOps []string
	}{
		{
			name:    "unbound with the override set",
			device:  &fakePCIDevice{override: inventory.VFIODriver, native: "bnxt_en", exists: true},
			wantOps: []string{"probe"},
		},
		{
			name:   "bound to vfio-pci before the record was confirmed",
			device: &fakePCIDevice{driver: inventory.VFIODriver, override: inventory.VFIODriver, native: "bnxt_en", exists: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newFakeBinder()
			b.devices[testPCI] = tt.device
			np, _ := newVFIOTestDriver(t, b)
			storeVFIORecord(t, np, VFIOState{PCIAddress: testPCI, OriginalDriver: "bnxt_en"})
			if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err != nil {
				t.Fatal(err)
			}
			cfg, _ := np.podConfigStore.GetDeviceConfig("pod-1", testDevice)
			if !cfg.VFIO.Bound || cfg.VFIO.OriginalDriver != "bnxt_en" || b.devices[testPCI].driver != inventory.VFIODriver {
				t.Errorf("resumed prepare: record %+v, driver %q", cfg.VFIO, b.devices[testPCI].driver)
			}
			if !reflect.DeepEqual(b.ops, tt.wantOps) {
				t.Errorf("ops = %v, want %v", b.ops, tt.wantOps)
			}
		})
	}
}

func TestPrepareVFIOResumeChecksTheFunctionAgain(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(b *fakeBinder)
		wantErr string
	}{
		{
			name:    "IOMMU group shared since the interrupted prepare",
			setup:   func(b *fakeBinder) { b.blocker = "its IOMMU group 42 is shared with 0000:3b:00.3 (bnxt_en)" },
			wantErr: "IOMMU group 42 is shared",
		},
		{
			name:    "host addresses configured since the interrupted prepare",
			setup:   func(b *fakeBinder) { b.hostAddresses = []string{"10.0.0.5/24"} },
			wantErr: "host addresses",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newFakeBinder()
			b.devices[testPCI].override = inventory.VFIODriver
			tt.setup(b)
			np, _ := newVFIOTestDriver(t, b)
			storeVFIORecord(t, np, VFIOState{PCIAddress: testPCI, OriginalDriver: "bnxt_en"})
			err := prepareVFIO(np, vfioClaim("pod-1", testDevice))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("prepare = %v, want an error containing %q", err, tt.wantErr)
			}
			if want := []string{"override "}; !reflect.DeepEqual(b.ops, want) {
				t.Errorf("ops = %v, want %v: only the override left by the interrupted prepare is cleared", b.ops, want)
			}
			if d := b.devices[testPCI]; d.driver != "bnxt_en" || d.override != "" {
				t.Errorf("device = %+v, want bnxt_en without override", d)
			}
			if _, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice); ok {
				t.Errorf("record kept for a refused function")
			}
		})
	}
}

// TestPrepareVFIOAfterReboot covers a confirmed record whose function is back
// on its kernel driver, as after a node reboot, when kubelet prepares the claim
// again.
func TestPrepareVFIOAfterReboot(t *testing.T) {
	stale := []LinuxDevice{{Path: "/dev/vfio/42", Type: "c", Major: 240, Minor: 0}}

	t.Run("binds the function again with fresh character devices", func(t *testing.T) {
		b := newFakeBinder()
		np, _ := newVFIOTestDriver(t, b)
		storeVFIORecord(t, np, VFIOState{PCIAddress: testPCI, OriginalDriver: "bnxt_en", Bound: true, DevChars: stale})
		if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err != nil {
			t.Fatal(err)
		}
		if d := b.devices[testPCI]; d.driver != inventory.VFIODriver || d.override != inventory.VFIODriver {
			t.Errorf("device = %+v, want bound to vfio-pci", d)
		}
		cfg, _ := np.podConfigStore.GetDeviceConfig("pod-1", testDevice)
		if !cfg.VFIO.Bound || !reflect.DeepEqual(cfg.VFIO.DevChars, b.devChars) {
			t.Errorf("record = %+v, want bound with DevChars %v", cfg.VFIO, b.devChars)
		}
	})

	t.Run("refuses a function that has host addresses again", func(t *testing.T) {
		b := newFakeBinder()
		b.hostAddresses = []string{"10.0.0.5/24"}
		np, _ := newVFIOTestDriver(t, b)
		storeVFIORecord(t, np, VFIOState{PCIAddress: testPCI, OriginalDriver: "bnxt_en", Bound: true, DevChars: stale})
		err := prepareVFIO(np, vfioClaim("pod-1", testDevice))
		if err == nil || !strings.Contains(err.Error(), "host addresses") {
			t.Fatalf("prepare = %v, want the host addresses error", err)
		}
		if len(b.ops) != 0 {
			t.Errorf("sysfs written for a refused function: %v", b.ops)
		}
		if _, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice); ok {
			t.Errorf("record kept for a refused function")
		}
	})
}

func TestPrepareVFIOConfirmedRecordOnVFIO(t *testing.T) {
	stale := []LinuxDevice{{Path: "/dev/vfio/42", Type: "c", Major: 240, Minor: 0}}
	onVFIO := func() *fakePCIDevice {
		return &fakePCIDevice{driver: inventory.VFIODriver, override: inventory.VFIODriver, native: "bnxt_en", exists: true}
	}

	t.Run("refreshes the character devices without writing sysfs", func(t *testing.T) {
		b := newFakeBinder()
		b.devices[testPCI] = onVFIO()
		np, _ := newVFIOTestDriver(t, b)
		storeVFIORecord(t, np, VFIOState{PCIAddress: testPCI, OriginalDriver: "bnxt_en", Bound: true, DevChars: stale})
		if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err != nil {
			t.Fatal(err)
		}
		if len(b.ops) != 0 {
			t.Errorf("sysfs written for a function already on vfio-pci: %v", b.ops)
		}
		cfg, _ := np.podConfigStore.GetDeviceConfig("pod-1", testDevice)
		if !reflect.DeepEqual(cfg.VFIO.DevChars, b.devChars) {
			t.Errorf("DevChars = %v, want %v", cfg.VFIO.DevChars, b.devChars)
		}
	})

	t.Run("a failure leaves the function on vfio-pci for the Pod", func(t *testing.T) {
		b := newFakeBinder()
		b.devices[testPCI] = onVFIO()
		b.devCharsErr = errors.New("no /dev/vfio/42")
		np, _ := newVFIOTestDriver(t, b)
		storeVFIORecord(t, np, VFIOState{PCIAddress: testPCI, OriginalDriver: "bnxt_en", Bound: true, DevChars: stale})
		if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err == nil {
			t.Fatal("prepare succeeded, want the character device error")
		}
		if len(b.ops) != 0 {
			t.Errorf("sysfs written for a function the Pod may be using: %v", b.ops)
		}
		if cfg, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice); !ok || !cfg.VFIO.Bound {
			t.Errorf("record = %+v, want the confirmed record kept", cfg.VFIO)
		}
	})
}

// boundRecordFails fails to persist a VFIO record once it is marked bound.
type boundRecordFails struct{}

func (boundRecordFails) GetOrCreate() (map[types.UID]map[string]DeviceConfig, error) {
	return map[types.UID]map[string]DeviceConfig{}, nil
}
func (boundRecordFails) Store(_ types.UID, _ string, config DeviceConfig) error {
	if config.VFIO != nil && config.VFIO.Bound {
		return errors.New("disk full")
	}
	return nil
}
func (boundRecordFails) DeletePod(types.UID) error            { return nil }
func (boundRecordFails) DeleteDevice(types.UID, string) error { return nil }
func (boundRecordFails) Close() error                         { return nil }

func TestPrepareVFIOFailedCheckpointLeavesRecordUnconfirmed(t *testing.T) {
	b := newFakeBinder()
	np, _ := newVFIOTestDriver(t, b)
	store, err := newPodConfigStoreWithCheckpointer(boundRecordFails{})
	if err != nil {
		t.Fatal(err)
	}
	np.podConfigStore = store
	if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err == nil {
		t.Fatal("prepare succeeded although the checkpoint write failed")
	}
	cfg, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice)
	if !ok || cfg.VFIO == nil || cfg.VFIO.Bound {
		t.Errorf("in-memory record = %+v, want the unconfirmed record that is on disk", cfg.VFIO)
	}
}

func TestPrepareVFIOFailedRollbackKeepsRecordForRelease(t *testing.T) {
	b := newFakeBinder()
	b.failOn["probe"] = errors.New("probe failed")
	np, _ := newVFIOTestDriver(t, b)
	if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err == nil {
		t.Fatal("prepare succeeded, want an error")
	}
	cfg, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice)
	if !ok || cfg.VFIO == nil || cfg.VFIO.Bound || cfg.VFIO.OriginalDriver != "bnxt_en" {
		t.Fatalf("record after a failed bind and rollback = %+v, want an unconfirmed record with the original driver", cfg.VFIO)
	}
	delete(b.failOn, "probe")
	if err := np.unprepareResourceClaim(context.Background(), kubeletplugin.NamespacedObject{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "vm-nic"}, UID: "claim-uid",
	}); err != nil {
		t.Fatal(err)
	}
	if b.devices[testPCI].driver != "bnxt_en" || b.devices[testPCI].override != "" {
		t.Errorf("device after release = %+v, want bnxt_en without override", b.devices[testPCI])
	}
}

func TestUnprepareVFIO(t *testing.T) {
	claimRef := kubeletplugin.NamespacedObject{NamespacedName: types.NamespacedName{Namespace: "default", Name: "vm-nic"}, UID: "claim-uid"}

	t.Run("restores the original driver", func(t *testing.T) {
		b := newFakeBinder()
		np, db := newVFIOTestDriver(t, b)
		if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err != nil {
			t.Fatal(err)
		}
		results, err := np.unprepareResourceClaims(context.Background(), []kubeletplugin.NamespacedObject{claimRef})
		if err != nil || results[claimRef.UID] != nil {
			t.Fatalf("unprepare: err=%v, claim result=%v", err, results[claimRef.UID])
		}
		if d := b.devices[testPCI]; d.driver != "bnxt_en" || d.override != "" {
			t.Errorf("device after unprepare = %+v, want bnxt_en without override", d)
		}
		if _, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice); ok {
			t.Errorf("record kept after a successful restore")
		}
		if db.rescanCalls.Load() == 0 {
			t.Errorf("no rescan requested after the function returned to its kernel driver")
		}
	})

	t.Run("a failed restore keeps the record and is retried", func(t *testing.T) {
		b := newFakeBinder()
		np, _ := newVFIOTestDriver(t, b)
		if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err != nil {
			t.Fatal(err)
		}
		b.failOn["probe"] = errors.New("bnxt_en probe failed")
		if err := np.unprepareResourceClaim(context.Background(), claimRef); err == nil {
			t.Fatal("unprepare succeeded, want the restore error so kubelet retries")
		}
		cfg, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice)
		if !ok || cfg.VFIO == nil || cfg.VFIO.OriginalDriver != "bnxt_en" {
			t.Fatalf("record after a failed restore = %+v, want it kept", cfg.VFIO)
		}
		delete(b.failOn, "probe")
		if err := np.unprepareResourceClaim(context.Background(), claimRef); err != nil {
			t.Fatalf("retried unprepare = %v", err)
		}
		if b.devices[testPCI].driver != "bnxt_en" {
			t.Errorf("driver after the retry = %q, want bnxt_en", b.devices[testPCI].driver)
		}
	})

	t.Run("a function removed by a PF driver reload", func(t *testing.T) {
		b := newFakeBinder()
		np, _ := newVFIOTestDriver(t, b)
		if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err != nil {
			t.Fatal(err)
		}
		b.devices[testPCI].exists = false
		opsBefore := len(b.ops)
		if err := np.unprepareResourceClaim(context.Background(), claimRef); err != nil {
			t.Fatal(err)
		}
		if len(b.ops) != opsBefore {
			t.Errorf("sysfs written for a function that no longer exists: %v", b.ops[opsBefore:])
		}
		if _, ok := np.podConfigStore.GetDeviceConfig("pod-1", testDevice); ok {
			t.Errorf("record kept for a function that no longer exists")
		}
	})

	t.Run("restores only the functions of the unprepared claim", func(t *testing.T) {
		const otherPCI, otherDevice = "0000:3b:00.3", "pci-0000-3b-00-3"
		b := newFakeBinder()
		b.devices[otherPCI] = &fakePCIDevice{driver: "bnxt_en", native: "bnxt_en", exists: true}
		np, db := newVFIOTestDriver(t, b)
		db.GetDeviceFunc = func(name string) (resourcev1.Device, bool) {
			pci := testPCI
			if name == otherDevice {
				pci = otherPCI
			}
			return resourcev1.Device{Name: name, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
				apis.AttrPCIAddress: {StringValue: ptr.To(pci)},
			}}, true
		}
		first := vfioClaim("pod-1", testDevice)
		second := vfioClaim("pod-1", otherDevice)
		second.Name, second.UID = "vm-nic-2", "claim-uid-2"
		for _, c := range []*resourcev1.ResourceClaim{first, second} {
			if err := prepareVFIO(np, c); err != nil {
				t.Fatal(err)
			}
		}
		if err := np.unprepareResourceClaim(context.Background(), claimRef); err != nil {
			t.Fatal(err)
		}
		if d := b.devices[testPCI]; d.driver != "bnxt_en" || d.override != "" {
			t.Errorf("%s after unprepare = %+v, want bnxt_en without override", testPCI, d)
		}
		if d := b.devices[otherPCI]; d.driver != inventory.VFIODriver {
			t.Errorf("%s = %+v after the other claim was unprepared, want it kept on vfio-pci", otherPCI, d)
		}
		if _, ok := np.podConfigStore.GetDeviceConfig("pod-1", otherDevice); !ok {
			t.Fatalf("record of %s dropped with the other claim, its unprepare could not restore it", otherDevice)
		}
		if err := np.unprepareResourceClaim(context.Background(), kubeletplugin.NamespacedObject{
			NamespacedName: types.NamespacedName{Namespace: "default", Name: "vm-nic-2"}, UID: "claim-uid-2",
		}); err != nil {
			t.Fatal(err)
		}
		for _, pci := range []string{testPCI, otherPCI} {
			if d := b.devices[pci]; d.driver != "bnxt_en" || d.override != "" {
				t.Errorf("%s after unprepare = %+v, want bnxt_en without override", pci, d)
			}
		}
	})

	t.Run("a failed restore releases nothing else", func(t *testing.T) {
		b := newFakeBinder()
		np, db := newVFIOTestDriver(t, b)
		if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err != nil {
			t.Fatal(err)
		}
		if err := np.podConfigStore.SetDeviceConfig("pod-1", "eth-dev", DeviceConfig{
			Claim:                       types.NamespacedName{Namespace: "default", Name: "vm-nic"},
			NetworkInterfaceConfigInPod: apis.NetworkConfig{Profile: "default"},
		}); err != nil {
			t.Fatal(err)
		}
		b.failOn["probe"] = errors.New("bnxt_en probe failed")
		if err := np.unprepareResourceClaim(context.Background(), claimRef); err == nil {
			t.Fatal("unprepare succeeded, want the restore error")
		}
		if n := db.releaseProfileCalls.Load(); n != 0 {
			t.Errorf("profile released %d times before the restore succeeded, want 0 so a retry does not release it twice", n)
		}
	})
}

func TestCreateContainerInjectsVFIODevices(t *testing.T) {
	np := &NetworkDriver{}
	group := func(n int64) LinuxDevice {
		return LinuxDevice{Path: fmt.Sprintf("/dev/vfio/%d", n), Type: "c", Major: 243, Minor: n}
	}
	container := LinuxDevice{Path: vfioContainerDevice, Type: "c", Major: 10, Minor: 196}
	podConfig := PodConfig{DeviceConfigs: map[string]DeviceConfig{
		"dev-a": {VFIO: &VFIOState{Bound: true, DevChars: []LinuxDevice{group(42), container}}},
		"dev-b": {VFIO: &VFIOState{Bound: true, DevChars: []LinuxDevice{group(43), container}}},
	}}
	adjust, _, err := np.createContainer(context.Background(), &api.PodSandbox{}, &api.Container{}, podConfig)
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, d := range adjust.Linux.Devices {
		count[d.Path]++
	}
	want := map[string]int{"/dev/vfio/42": 1, "/dev/vfio/43": 1, vfioContainerDevice: 1}
	if !reflect.DeepEqual(count, want) {
		t.Errorf("injected devices = %v, want %v", count, want)
	}
}

func TestRunPodSandboxReportsVFIODeviceReady(t *testing.T) {
	tests := []struct {
		name      string
		bound     bool
		wantReady bool
	}{
		{name: "bound", bound: true, wantReady: true},
		{name: "record not confirmed", bound: false, wantReady: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewClientset()
			patches := make(chan string, 1)
			client.PrependReactor("patch", "resourceclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
				patches <- string(action.(k8stesting.PatchAction).GetPatch())
				return true, &resourcev1.ResourceClaim{}, nil
			})
			np, _ := newVFIOTestDriver(t, newFakeBinder())
			np.kubeClient = client
			podConfig := PodConfig{DeviceConfigs: map[string]DeviceConfig{
				testDevice: {
					Claim: types.NamespacedName{Namespace: "default", Name: "vm-nic"},
					VFIO:  &VFIOState{PCIAddress: testPCI, OriginalDriver: "bnxt_en", Bound: tt.bound},
				},
			}}
			pod := &api.PodSandbox{Uid: "pod-1", Name: "virt-launcher", Namespace: "default", Linux: &api.LinuxPodSandbox{
				Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/var/run/netns/test"}},
			}}
			if err := np.runPodSandbox(context.Background(), pod, podConfig); err != nil {
				t.Fatal(err)
			}
			select {
			case patch := <-patches:
				if got := strings.Contains(patch, `"reason":"VFIODeviceReady"`); got != tt.wantReady {
					t.Errorf("VFIODeviceReady in status = %v, want %v: %s", got, tt.wantReady, patch)
				}
				wantConditions := 0
				if tt.wantReady {
					wantConditions = 1
				}
				if got := strings.Count(patch, `"reason":`); got != wantConditions {
					t.Errorf("status has %d conditions, want %d: %s", got, wantConditions, patch)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no status update for the claim")
			}
		})
	}
}

func TestRunPodSandboxWritesVFIODeviceMetadata(t *testing.T) {
	np, _ := newVFIOTestDriver(t, newFakeBinder())
	np.kubeClient = fake.NewClientset()
	np.metadataDir = t.TempDir()
	if err := prepareVFIO(np, vfioClaim("pod-1", testDevice)); err != nil {
		t.Fatal(err)
	}
	podConfig, _ := np.podConfigStore.GetPodConfig("pod-1")
	pod := &api.PodSandbox{Uid: "pod-1", Name: "virt-launcher", Namespace: "default", Linux: &api.LinuxPodSandbox{
		Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/var/run/netns/test"}},
	}}
	if err := np.runPodSandbox(context.Background(), pod, podConfig); err != nil {
		t.Fatal(err)
	}
	dm, _ := decodeAndValidateMetadataFile(t, np.metadataHostPath(types.NamespacedName{Namespace: "default", Name: "vm-nic"}, "nic"))
	if len(dm.Requests) != 1 || len(dm.Requests[0].Devices) != 1 {
		t.Fatalf("metadata requests = %+v, want one device", dm.Requests)
	}
	bus := dm.Requests[0].Devices[0].Attributes[deviceattribute.StandardDeviceAttributePCIBusID]
	if bus.StringValue == nil || *bus.StringValue != testPCI {
		t.Errorf("pciBusID in the metadata file = %v, want %s", bus.StringValue, testPCI)
	}
}
