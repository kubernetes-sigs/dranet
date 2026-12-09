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

// Command cdi-metadata-driver is a minimal DRA driver used by integration tests
// to verify that DRANET's NRI-based KEP-5304 metadata mounts coexist cleanly
// with a standard CDI-based KEP-5304 DRA driver serving the same Pod and
// ResourceClaim request directory.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	metadatav1alpha1 "k8s.io/dynamic-resource-allocation/api/metadata/v1alpha1"
	metadatav1beta1 "k8s.io/dynamic-resource-allocation/api/metadata/v1beta1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

type mockDriver struct {
	driverName string
	nodeName   string
}

func (d *mockDriver) PrepareResourceClaims(_ context.Context, claims []*resourceapi.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	results := make(map[types.UID]kubeletplugin.PrepareResult, len(claims))
	for _, claim := range claims {
		var devs []kubeletplugin.Device
		if claim.Status.Allocation != nil {
			for _, res := range claim.Status.Allocation.Devices.Results {
				if res.Driver != d.driverName {
					continue
				}
				devs = append(devs, kubeletplugin.Device{
					Requests:   []string{res.Request},
					PoolName:   res.Pool,
					DeviceName: res.Device,
					Metadata: &kubeletplugin.DeviceMetadata{
						Attributes: map[string]resourceapi.DeviceAttribute{
							d.driverName + "/model": {StringValue: ptr.To("mock-cdi-device")},
						},
					},
				})
			}
		}
		results[claim.UID] = kubeletplugin.PrepareResult{Devices: devs}
	}
	return results, nil
}

func (d *mockDriver) UnprepareResourceClaims(_ context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	results := make(map[types.UID]error, len(claims))
	for _, claim := range claims {
		results[claim.UID] = nil
	}
	return results, nil
}

func (d *mockDriver) HandleError(_ context.Context, err error, msg string) {
	klog.Errorf("%s: %v", msg, err)
}

func (d *mockDriver) WatchHealthStatus(_ context.Context, _ chan<- kubeletplugin.DeviceHealthReport) error {
	return kubeletplugin.ErrHealthNotSupported
}

func main() {
	var (
		driverName     string
		nodeName       string
		kubeconfigPath string
		kubeletRootDir string
		deviceCount    int
	)
	flag.StringVar(&driverName, "driver-name", "mock.cdi.example.com", "DRA driver name")
	flag.StringVar(&nodeName, "node-name", "", "Node name")
	flag.StringVar(&kubeconfigPath, "kubeconfig", "/etc/kubernetes/admin.conf", "Path to kubeconfig")
	flag.StringVar(&kubeletRootDir, "kubelet-root-dir", "/var/lib/kubelet", "Kubelet root directory")
	flag.IntVar(&deviceCount, "devices", 4, "Number of synthetic devices to publish")
	klog.InitFlags(nil)
	flag.Parse()

	if nodeName == "" {
		klog.Fatal("--node-name is required")
	}

	restCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		klog.Fatalf("build kubeconfig: %v", err)
	}
	client, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		klog.Fatalf("create kube client: %v", err)
	}

	pluginDir := filepath.Join(kubeletRootDir, "plugins", driverName)
	if err := os.MkdirAll(pluginDir, 0o750); err != nil {
		klog.Fatalf("mkdir plugin dir %s: %v", pluginDir, err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	drv := &mockDriver{driverName: driverName, nodeName: nodeName}
	helper, err := kubeletplugin.Start(
		ctx,
		drv,
		kubeletplugin.DriverName(driverName),
		kubeletplugin.NodeName(nodeName),
		kubeletplugin.KubeClient(client),
		kubeletplugin.RegistrarDirectoryPath(filepath.Join(kubeletRootDir, "plugins_registry")),
		kubeletplugin.PluginDataDirectoryPath(pluginDir),
		kubeletplugin.HealthService(false),
		kubeletplugin.EnableDeviceMetadata(true, []schema.GroupVersion{
			metadatav1beta1.SchemeGroupVersion,
			metadatav1alpha1.SchemeGroupVersion,
		}),
	)
	if err != nil {
		klog.Fatalf("start kubeletplugin: %v", err)
	}
	defer helper.Stop()

	devices := make([]resourceapi.Device, 0, deviceCount)
	for i := range deviceCount {
		devName := fmt.Sprintf("cdi-dev-%d", i)
		devices = append(devices, resourceapi.Device{
			Name: devName,
			Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				resourceapi.QualifiedName(driverName + "/id"):    {StringValue: ptr.To(devName)},
				resourceapi.QualifiedName(driverName + "/model"): {StringValue: ptr.To("mock-cdi-device")},
			},
		})
	}
	if err := helper.PublishResources(ctx, resourceslice.DriverResources{
		Pools: map[string]resourceslice.Pool{
			nodeName: {Slices: []resourceslice.Slice{{Devices: devices}}},
		},
	}); err != nil {
		klog.Fatalf("publish resources: %v", err)
	}

	klog.Infof("mock CDI metadata driver %s started on node %s with %d devices", driverName, nodeName, deviceCount)
	<-ctx.Done()
}
