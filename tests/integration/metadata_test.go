//go:build integration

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

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/dynamic-resource-allocation/api/metadata"
	metadatav1alpha1 "k8s.io/dynamic-resource-allocation/api/metadata/v1alpha1"
	metadatav1beta1 "k8s.io/dynamic-resource-allocation/api/metadata/v1beta1"
	"k8s.io/dynamic-resource-allocation/devicemetadata"
	"k8s.io/utils/ptr"
)

const (
	mockCDIDriverName = "mock.cdi.example.com"
	mockCDIUnit       = "mock-cdi-metadata-driver"
	mockCDIPath       = "/usr/local/bin/cdi-metadata-driver"
)

func waitForDevicePublished(t *testing.T, ctx context.Context, ifName string) {
	t.Helper()
	err := wait.PollUntilContextTimeout(ctx, pollInterval, sliceTimeout, true, func(ctx context.Context) (bool, error) {
		_, ok, err := deviceByIfName(ctx, ifName)
		return ok, err
	})
	if err != nil {
		t.Fatalf("device %s not published: %v", ifName, err)
	}
}

func waitPodRunning(t *testing.T, ctx context.Context, ns, name string) *v1.Pod {
	t.Helper()
	var pod *v1.Pod
	err := wait.PollUntilContextTimeout(ctx, pollInterval, podTimeout, true, func(ctx context.Context) (bool, error) {
		var err error
		pod, err = tc.client.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return pod.Status.Phase == v1.PodRunning && len(pod.Status.ContainerStatuses) > 0 && pod.Status.ContainerStatuses[0].ContainerID != "", nil
	})
	if err != nil {
		t.Fatalf("pod %s/%s not Running: %v", ns, name, err)
	}
	return pod
}

func waitPodDeleted(t *testing.T, ctx context.Context, ns, name string) {
	t.Helper()
	if err := tc.client.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("delete pod %s/%s: %v", ns, name, err)
	}
	if err := wait.PollUntilContextTimeout(ctx, pollInterval, podTimeout, true, func(ctx context.Context) (bool, error) {
		_, err := tc.client.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), nil
	}); err != nil {
		t.Fatalf("pod %s/%s not deleted: %v", ns, name, err)
	}
}

func containerPID(t *testing.T, ctx context.Context, pod *v1.Pod) string {
	t.Helper()
	cid := strings.TrimPrefix(pod.Status.ContainerStatuses[0].ContainerID, "containerd://")
	out, err := tc.nodeExec(ctx, "crictl", "inspect", "--output", "go-template", "--template", "{{.info.pid}}", cid)
	if err != nil {
		t.Fatalf("crictl inspect %s: %v", cid, err)
	}
	pid := strings.TrimSpace(out)
	if pid == "" || pid == "0" {
		t.Fatalf("invalid pid %q for container %s", pid, cid)
	}
	return pid
}

func readContainerMetadata(t *testing.T, ctx context.Context, pid, containerPath string) (*metadata.DeviceMetadata, []schema.GroupVersion) {
	t.Helper()

	mountInfo, err := tc.nodeExec(ctx, "cat", fmt.Sprintf("/proc/%s/mountinfo", pid))
	if err != nil {
		t.Fatalf("read mountinfo: %v", err)
	}
	foundRO := false
	for _, line := range strings.Split(mountInfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 6 && fields[4] == containerPath {
			if slices.Contains(strings.Split(fields[5], ","), "ro") {
				foundRO = true
			} else {
				t.Errorf("mount %s is not read-only: %q", containerPath, fields[5])
			}
			break
		}
	}
	if !foundRO {
		t.Fatalf("read-only mount %s not found in /proc/%s/mountinfo", containerPath, pid)
	}

	procPath := fmt.Sprintf("/proc/%s/root%s", pid, containerPath)
	if perm, err := tc.nodeExec(ctx, "stat", "-c", "%a", procPath); err != nil {
		t.Fatalf("stat %s: %v", procPath, err)
	} else if got := strings.TrimSpace(perm); got != "644" {
		t.Errorf("mode(%s) = %s, want 644", containerPath, got)
	}

	raw, err := tc.nodeExec(ctx, "cat", procPath)
	if err != nil {
		t.Fatalf("read %s: %v", procPath, err)
	}

	var dm metadata.DeviceMetadata
	var valErr error
	if err := devicemetadata.DecodeMetadataFromStream(
		json.NewDecoder(strings.NewReader(raw)), &dm,
		devicemetadata.DecodeMetadataWithValidationResult(&valErr),
	); err != nil {
		t.Fatalf("DecodeMetadataFromStream(%s): %v", containerPath, err)
	}
	if valErr != nil {
		t.Errorf("validation failed for %s: %v", containerPath, valErr)
	}

	var alpha metadatav1alpha1.DeviceMetadata
	if err := devicemetadata.DecodeMetadataFromStream(json.NewDecoder(strings.NewReader(raw)), &alpha); err != nil {
		t.Fatalf("decode %s as v1alpha1: %v", containerPath, err)
	}

	var versions []schema.GroupVersion
	dec := json.NewDecoder(bytes.NewBufferString(raw))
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

func waitHostPathRemoved(t *testing.T, ctx context.Context, hostPath string) {
	t.Helper()
	if err := wait.PollUntilContextTimeout(ctx, pollInterval, podTimeout, true, func(ctx context.Context) (bool, error) {
		_, err := tc.nodeExec(ctx, "test", "-e", hostPath)
		return err != nil, nil
	}); err != nil {
		t.Errorf("host path %s still exists after cleanup", hostPath)
	}
}

func startMockCDIDriver(t *testing.T, ctx context.Context) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "cdi-metadata-driver")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, "sigs.k8s.io/dranet/tests/integration/cmd/cdi-metadata-driver")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build mock CDI driver: %v\n%s", err, out)
	}

	_, _ = tc.nodeExec(ctx, "systemctl", "stop", mockCDIUnit)
	_, _ = tc.nodeExec(ctx, "systemctl", "reset-failed", mockCDIUnit)
	if _, err := run(ctx, "docker", "cp", bin, tc.node+":"+mockCDIPath); err != nil {
		t.Fatalf("copy mock CDI driver: %v", err)
	}
	if _, err := tc.nodeExec(ctx,
		"systemd-run", "--unit", mockCDIUnit, "--property", "Restart=no",
		mockCDIPath, "--driver-name="+mockCDIDriverName, "--node-name="+tc.node,
		"--kubeconfig=/etc/kubernetes/admin.conf", "--devices=6",
	); err != nil {
		t.Fatalf("start mock CDI driver: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = tc.nodeExec(cleanCtx, "systemctl", "stop", mockCDIUnit)
		_, _ = tc.nodeExec(cleanCtx, "systemctl", "reset-failed", mockCDIUnit)
		_ = tc.client.ResourceV1().ResourceSlices().DeleteCollection(cleanCtx, metav1.DeleteOptions{},
			metav1.ListOptions{FieldSelector: "spec.driver=" + mockCDIDriverName})
	})

	if err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, true, func(ctx context.Context) (bool, error) {
		if _, err := tc.nodeExec(ctx, "systemctl", "is-active", "--quiet", mockCDIUnit); err != nil {
			logs, _ := tc.nodeExec(ctx, "journalctl", "--no-pager", "-u", mockCDIUnit)
			return false, fmt.Errorf("mock CDI driver inactive:\n%s", logs)
		}
		slices, err := tc.client.ResourceV1().ResourceSlices().List(ctx, metav1.ListOptions{
			FieldSelector: "spec.driver=" + mockCDIDriverName + ",spec.nodeName=" + tc.node,
		})
		return err == nil && len(slices.Items) > 0 && len(slices.Items[0].Spec.Devices) > 0, nil
	}); err != nil {
		t.Fatalf("mock CDI driver did not publish ResourceSlice: %v", err)
	}
}

func makePausePod(name, podClaimName string, claimName, tmplName *string, nonRoot bool) *v1.Pod {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PodSpec{
			TerminationGracePeriodSeconds: ptr.To[int64](5),
			ResourceClaims: []v1.PodResourceClaim{{
				Name:                      podClaimName,
				ResourceClaimName:         claimName,
				ResourceClaimTemplateName: tmplName,
			}},
			Containers: []v1.Container{{
				Name:      "pause",
				Image:     tc.pauseImage,
				Resources: v1.ResourceRequirements{Claims: []v1.ResourceClaim{{Name: podClaimName}}},
			}},
		},
	}
	if nonRoot {
		pod.Spec.SecurityContext = &v1.PodSecurityContext{
			RunAsNonRoot: ptr.To(true),
			RunAsUser:    ptr.To[int64](1000),
		}
	}
	return pod
}

// TestMetadataDirectResourceClaim verifies KEP-5304 metadata delivery via NRI
// for a direct ResourceClaim (non-root readable, read-only, matching
// ResourceClaim.status.devices[].networkData, and cleaned up on teardown).
func TestMetadataDirectResourceClaim(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	link := e.addDummyLink("192.168.81.10/24")
	waitForDevicePublished(t, ctx, link)

	const (
		claimName = "direct-meta-claim"
		reqName   = "nic-req"
		podIfName = "net99"
		podIP     = "169.254.181.13/24"
	)

	paramsRaw, err := json.Marshal(map[string]any{
		"interface": map[string]any{"name": podIfName, "addresses": []string{podIP}},
	})
	if err != nil {
		t.Fatalf("marshal parameters: %v", err)
	}

	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName},
		Spec: resourceapi.ResourceClaimSpec{
			Devices: resourceapi.DeviceClaim{
				Requests: []resourceapi.DeviceRequest{{
					Name: reqName,
					Exactly: &resourceapi.ExactDeviceRequest{
						DeviceClassName: driverName,
						Selectors: []resourceapi.DeviceSelector{{CEL: &resourceapi.CELDeviceSelector{
							Expression: fmt.Sprintf(`has(device.attributes["dra.net"].ifName) && device.attributes["dra.net"].ifName == %q`, link),
						}}},
					},
				}},
				Config: []resourceapi.DeviceClaimConfiguration{{
					Requests: []string{reqName},
					DeviceConfiguration: resourceapi.DeviceConfiguration{
						Opaque: &resourceapi.OpaqueDeviceConfiguration{
							Driver:     driverName,
							Parameters: runtime.RawExtension{Raw: paramsRaw},
						},
					},
				}},
			},
		},
	}
	createdClaim, err := tc.client.ResourceV1().ResourceClaims(e.ns).Create(ctx, claim, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create ResourceClaim: %v", err)
	}
	if _, err := tc.client.CoreV1().Pods(e.ns).Create(ctx, makePausePod("direct-meta-pod", "my-nic", ptr.To(claimName), nil, true), metav1.CreateOptions{}); err != nil {
		t.Fatalf("create Pod: %v", err)
	}
	runningPod := waitPodRunning(t, ctx, e.ns, "direct-meta-pod")

	dm, versions := readContainerMetadata(t, ctx, containerPID(t, ctx, runningPod), metadata.ResourceClaimFilePath(driverName, claimName, reqName))
	if diff := cmp.Diff([]schema.GroupVersion{metadatav1beta1.SchemeGroupVersion, metadatav1alpha1.SchemeGroupVersion}, versions); diff != "" {
		t.Errorf("versions mismatch (-want +got):\n%s", diff)
	}
	if dm.Name != claimName || dm.Namespace != e.ns || dm.UID != createdClaim.UID || dm.PodClaimName != nil || dm.Generation != 1 {
		t.Errorf("unexpected metadata header: %+v", dm.ObjectMeta)
	}
	dev := dm.Requests[0].Devices[0]
	if dev.Driver != driverName || dev.Pool != tc.node {
		t.Errorf("driver/pool = (%q, %q), want (%q, %q)", dev.Driver, dev.Pool, driverName, tc.node)
	}
	if dev.NetworkData == nil || dev.NetworkData.InterfaceName != podIfName || dev.NetworkData.HardwareAddress == "" || !slices.Contains(dev.NetworkData.IPs, podIP) {
		t.Fatalf("unexpected NetworkData: %+v", dev.NetworkData)
	}

	if err := wait.PollUntilContextTimeout(ctx, pollInterval, 15*time.Second, true, func(ctx context.Context) (bool, error) {
		latest, err := tc.client.ResourceV1().ResourceClaims(e.ns).Get(ctx, claimName, metav1.GetOptions{})
		if err != nil || len(latest.Status.Devices) == 0 {
			return false, err
		}
		return cmp.Equal(latest.Status.Devices[0].NetworkData, dev.NetworkData), nil
	}); err != nil {
		t.Errorf("ResourceClaim.status.devices[0].networkData did not match metadata: %v", err)
	}

	waitPodDeleted(t, ctx, e.ns, "direct-meta-pod")
	waitHostPathRemoved(t, ctx, filepath.Join("/var/lib/kubelet/plugins", driverName, "dra-device-metadata", e.ns+"_"+claimName))
}

// TestMetadataResourceClaimTemplate verifies the resourceclaimtemplates layout
// and PodClaimName field for template-generated ResourceClaims.
func TestMetadataResourceClaimTemplate(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	const cidr = "192.168.82.10/24"
	link := e.addDummyLink(cidr)
	waitForDevicePublished(t, ctx, link)

	tmpl := &resourceapi.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "meta-tpl"},
		Spec: resourceapi.ResourceClaimTemplateSpec{
			Spec: resourceapi.ResourceClaimSpec{
				Devices: resourceapi.DeviceClaim{
					Requests: []resourceapi.DeviceRequest{{
						Name: "nic",
						Exactly: &resourceapi.ExactDeviceRequest{
							DeviceClassName: driverName,
							Selectors: []resourceapi.DeviceSelector{{CEL: &resourceapi.CELDeviceSelector{
								Expression: fmt.Sprintf(`has(device.attributes["dra.net"].ifName) && device.attributes["dra.net"].ifName == %q`, link),
							}}},
						},
					}},
				},
			},
		},
	}
	if _, err := tc.client.ResourceV1().ResourceClaimTemplates(e.ns).Create(ctx, tmpl, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create template: %v", err)
	}
	if _, err := tc.client.CoreV1().Pods(e.ns).Create(ctx, makePausePod("tpl-meta-pod", "tpl-nic", nil, ptr.To(tmpl.Name), false), metav1.CreateOptions{}); err != nil {
		t.Fatalf("create Pod: %v", err)
	}
	runningPod := waitPodRunning(t, ctx, e.ns, "tpl-meta-pod")

	var generatedClaim string
	for _, s := range runningPod.Status.ResourceClaimStatuses {
		if s.Name == "tpl-nic" && s.ResourceClaimName != nil {
			generatedClaim = *s.ResourceClaimName
		}
	}
	if generatedClaim == "" {
		t.Fatalf("missing generated claim name in pod status: %+v", runningPod.Status.ResourceClaimStatuses)
	}

	dm, _ := readContainerMetadata(t, ctx, containerPID(t, ctx, runningPod), metadata.ResourceClaimTemplateFilePath(driverName, "tpl-nic", "nic"))
	if dm.Name != generatedClaim || dm.PodClaimName == nil || *dm.PodClaimName != "tpl-nic" || dm.Generation != 1 {
		t.Errorf("unexpected template metadata: name=%s podClaimName=%v gen=%d", dm.Name, dm.PodClaimName, dm.Generation)
	}
	netData := dm.Requests[0].Devices[0].NetworkData
	if netData == nil || netData.InterfaceName != link || !slices.Contains(netData.IPs, cidr) {
		t.Errorf("unexpected NetworkData: %+v", netData)
	}

	waitPodDeleted(t, ctx, e.ns, "tpl-meta-pod")
	waitHostPathRemoved(t, ctx, filepath.Join("/var/lib/kubelet/plugins", driverName, "dra-device-metadata", e.ns+"_"+generatedClaim))
}

// TestMetadataCDICoexistenceAndNoRace runs a real upstream kubeletplugin CDI
// metadata driver alongside DRANET and launches concurrent Pods sharing a
// single request directory ("shared-req") across both drivers.
func TestMetadataCDICoexistenceAndNoRace(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	startMockCDIDriver(t, ctx)

	const (
		combinedClass = "combined-dranet-and-cdi"
		sharedReq     = "shared-req"
		podCount      = 3
	)

	class := &resourceapi.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: combinedClass},
		Spec: resourceapi.DeviceClassSpec{
			Selectors: []resourceapi.DeviceSelector{{CEL: &resourceapi.CELDeviceSelector{
				Expression: fmt.Sprintf(`device.driver == %q || device.driver == %q`, driverName, mockCDIDriverName),
			}}},
		},
	}
	if _, err := tc.client.ResourceV1().DeviceClasses().Create(ctx, class, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create DeviceClass: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = tc.client.ResourceV1().DeviceClasses().Delete(cleanCtx, combinedClass, metav1.DeleteOptions{})
	})

	links := make([]string, podCount)
	cidrs := make([]string, podCount)
	for i := range podCount {
		cidrs[i] = fmt.Sprintf("192.168.83.%d/24", 10+i)
		links[i] = e.addDummyLink(cidrs[i])
	}
	for _, link := range links {
		waitForDevicePublished(t, ctx, link)
	}

	for i := range podCount {
		claimName := fmt.Sprintf("coexist-claim-%d", i)
		selExpr := fmt.Sprintf(
			`(device.driver == %q && has(device.attributes["dra.net"].ifName) && device.attributes["dra.net"].ifName == %q) || `+
				`(device.driver == %q && has(device.attributes[%q].id) && device.attributes[%q].id == "cdi-dev-%d")`,
			driverName, links[i], mockCDIDriverName, mockCDIDriverName, mockCDIDriverName, i,
		)
		claim := &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: claimName},
			Spec: resourceapi.ResourceClaimSpec{
				Devices: resourceapi.DeviceClaim{
					Requests: []resourceapi.DeviceRequest{{
						Name: sharedReq,
						Exactly: &resourceapi.ExactDeviceRequest{
							DeviceClassName: combinedClass,
							AllocationMode:  resourceapi.DeviceAllocationModeExactCount,
							Count:           2,
							Selectors:       []resourceapi.DeviceSelector{{CEL: &resourceapi.CELDeviceSelector{Expression: selExpr}}},
						},
					}},
				},
			},
		}
		if _, err := tc.client.ResourceV1().ResourceClaims(e.ns).Create(ctx, claim, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create ResourceClaim %s: %v", claimName, err)
		}
		if _, err := tc.client.CoreV1().Pods(e.ns).Create(ctx, makePausePod(fmt.Sprintf("coexist-pod-%d", i), "shared", ptr.To(claimName), nil, false), metav1.CreateOptions{}); err != nil {
			t.Fatalf("create Pod %d: %v", i, err)
		}
	}

	for i := range podCount {
		podName := fmt.Sprintf("coexist-pod-%d", i)
		claimName := fmt.Sprintf("coexist-claim-%d", i)
		pid := containerPID(t, ctx, waitPodRunning(t, ctx, e.ns, podName))

		dranetDM, _ := readContainerMetadata(t, ctx, pid, metadata.ResourceClaimFilePath(driverName, claimName, sharedReq))
		dranetDev := dranetDM.Requests[0].Devices[0]
		if dranetDev.Driver != driverName || dranetDev.NetworkData == nil || dranetDev.NetworkData.InterfaceName != links[i] || !slices.Contains(dranetDev.NetworkData.IPs, cidrs[i]) {
			t.Errorf("pod %s: unexpected dranet metadata device: %+v", podName, dranetDev)
		}

		cdiDM, _ := readContainerMetadata(t, ctx, pid, metadata.ResourceClaimFilePath(mockCDIDriverName, claimName, sharedReq))
		cdiDev := cdiDM.Requests[0].Devices[0]
		if cdiDev.Driver != mockCDIDriverName {
			t.Errorf("pod %s: CDI device driver = %q, want %q", podName, cdiDev.Driver, mockCDIDriverName)
		}
	}

	for i := range podCount {
		waitPodDeleted(t, ctx, e.ns, fmt.Sprintf("coexist-pod-%d", i))
	}
	for i := range podCount {
		claimName := fmt.Sprintf("coexist-claim-%d", i)
		waitHostPathRemoved(t, ctx, filepath.Join("/var/lib/kubelet/plugins", driverName, "dra-device-metadata", e.ns+"_"+claimName))
		waitHostPathRemoved(t, ctx, filepath.Join("/var/lib/kubelet/plugins", mockCDIDriverName, "dra-device-metadata", e.ns+"_"+claimName))
	}
}
