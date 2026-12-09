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
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	runtimeserializer "k8s.io/apimachinery/pkg/runtime/serializer"
	runtimejson "k8s.io/apimachinery/pkg/runtime/serializer/json"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/api/metadata"
	"k8s.io/dynamic-resource-allocation/api/metadata/install"
	metadatav1alpha1 "k8s.io/dynamic-resource-allocation/api/metadata/v1alpha1"
	metadatav1beta1 "k8s.io/dynamic-resource-allocation/api/metadata/v1beta1"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/dynamic-resource-allocation/resourceclaim"
	"k8s.io/klog/v2"
	"sigs.k8s.io/dranet/pkg/apis"
)

const (
	// metadataSubDir is the subdirectory under the driver plugin directory
	// where KEP-5304 device metadata files are stored on the host, matching
	// k8s.io/dynamic-resource-allocation/kubeletplugin.
	metadataSubDir   = "dra-device-metadata"
	metadataFileName = "metadata.json"
)

var (
	metadataScheme     = install.NewScheme()
	metadataSerializer = runtimejson.NewSerializerWithOptions(
		runtimejson.DefaultMetaFactory, metadataScheme, metadataScheme,
		runtimejson.SerializerOptions{Pretty: true},
	)
	metadataCodecFactory = runtimeserializer.NewCodecFactory(metadataScheme)
	metadataVersions     = []schema.GroupVersion{
		metadatav1beta1.SchemeGroupVersion,
		metadatav1alpha1.SchemeGroupVersion,
	}
)

// DeviceMetadata records the claim and request identity needed to write a
// KEP-5304 device metadata file in RunPodSandbox and bind-mount it in
// CreateContainer.
type DeviceMetadata struct {
	// Request is DeviceRequestAllocationResult.Request (including any
	// "<request>/<subrequest>" suffix for FirstAvailable requests).
	Request string `json:"request"`

	// Pool is DeviceRequestAllocationResult.Pool.
	Pool string `json:"pool"`

	// ClaimUID is the UID of the ResourceClaim.
	ClaimUID types.UID `json:"claimUID"`

	// PodClaimName is the pod-level claim name from the
	// resource.kubernetes.io/pod-claim-name annotation for claims created
	// from a ResourceClaimTemplate; empty for directly referenced claims.
	PodClaimName string `json:"podClaimName,omitempty"`
}

func encodeMetadataStream(dm *metadata.DeviceMetadata) ([]byte, error) {
	var buf bytes.Buffer
	for _, gv := range metadataVersions {
		enc := metadataCodecFactory.EncoderForVersion(metadataSerializer, gv)
		data, err := runtime.Encode(enc, dm)
		if err != nil {
			return nil, fmt.Errorf("encode metadata for %s: %w", gv, err)
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// metadataAttributes clones DeviceSnapshot.Attributes without mutating the
// snapshot and adds resource.kubernetes.io/pciBusID derived from
// dra.net/pciAddress when space remains under the 32-property schema cap.
func metadataAttributes(snapshot *resourceapi.Device) map[resourceapi.QualifiedName]resourceapi.DeviceAttribute {
	if snapshot == nil || len(snapshot.Attributes) == 0 {
		return nil
	}
	attrs := maps.Clone(snapshot.Attributes)
	if _, hasPCIBusID := attrs[deviceattribute.StandardDeviceAttributePCIBusID]; !hasPCIBusID {
		if pciAttr, ok := attrs[apis.AttrPCIAddress]; ok && pciAttr.StringValue != nil && *pciAttr.StringValue != "" {
			if stdAttr, err := deviceattribute.GetPCIBusIDAttribute(*pciAttr.StringValue); err == nil {
				if len(attrs) < resourceapi.ResourceSliceMaxAttributesAndCapacitiesPerDevice {
					attrs[stdAttr.Name] = stdAttr.Value
				} else {
					klog.V(4).Infof("Skipping derived %s for device %s: attribute map already at %d-property limit",
						stdAttr.Name, snapshot.Name, resourceapi.ResourceSliceMaxAttributesAndCapacitiesPerDevice)
				}
			}
		}
	}
	return attrs
}

func (np *NetworkDriver) claimMetadataDir(claimNs, claimName string) string {
	return filepath.Join(np.metadataDir, claimNs+"_"+claimName)
}

func (np *NetworkDriver) metadataHostPath(claim types.NamespacedName, request string) string {
	return filepath.Join(np.claimMetadataDir(claim.Namespace, claim.Name), resourceclaim.BaseRequestRef(request), metadataFileName)
}

func (np *NetworkDriver) metadataContainerPath(claimName string, m *DeviceMetadata) string {
	baseReq := resourceclaim.BaseRequestRef(m.Request)
	if m.PodClaimName != "" {
		return metadata.ResourceClaimTemplateFilePath(np.driverName, m.PodClaimName, baseReq)
	}
	return metadata.ResourceClaimFilePath(np.driverName, claimName, baseReq)
}

// writePodMetadata writes one KEP-5304 device metadata file per claim request
// for the pod during RunPodSandbox, including attributes and live NetworkData.
func (np *NetworkDriver) writePodMetadata(podConfig PodConfig, networkDataByDevice map[string]*resourceapi.NetworkDeviceData) error {
	if np.metadataDir == "" {
		return nil
	}

	type deviceEntry struct {
		name   string
		config DeviceConfig
	}
	byHostPath := make(map[string][]deviceEntry)
	for devName, cfg := range podConfig.DeviceConfigs {
		if cfg.Metadata == nil || cfg.Metadata.Request == "" {
			continue
		}
		hostPath := np.metadataHostPath(cfg.Claim, cfg.Metadata.Request)
		byHostPath[hostPath] = append(byHostPath[hostPath], deviceEntry{name: devName, config: cfg})
	}

	for hostPath, entries := range byHostPath {
		devices := make([]metadata.Device, 0, len(entries))
		for _, e := range entries {
			pool := e.config.Metadata.Pool
			if pool == "" {
				pool = np.nodeName
			}
			devices = append(devices, metadata.Device{
				Driver:      np.driverName,
				Pool:        pool,
				Name:        e.name,
				Attributes:  metadataAttributes(e.config.DeviceSnapshot),
				NetworkData: networkDataByDevice[e.name],
			})
		}
		slices.SortFunc(devices, func(a, b metadata.Device) int {
			if c := strings.Compare(a.Pool, b.Pool); c != 0 {
				return c
			}
			return strings.Compare(a.Name, b.Name)
		})

		first := entries[0].config
		var podClaimName *string
		if first.Metadata.PodClaimName != "" {
			podClaimName = &first.Metadata.PodClaimName
		}
		dm := &metadata.DeviceMetadata{
			ObjectMeta: metav1.ObjectMeta{
				Name:       first.Claim.Name,
				Namespace:  first.Claim.Namespace,
				UID:        first.Metadata.ClaimUID,
				Generation: 1,
			},
			PodClaimName: podClaimName,
			Requests: []metadata.DeviceMetadataRequest{{
				Name:    first.Metadata.Request,
				Devices: devices,
			}},
		}
		data, err := encodeMetadataStream(dm)
		if err != nil {
			return fmt.Errorf("encode metadata for %s: %w", hostPath, err)
		}
		if err := os.MkdirAll(filepath.Dir(hostPath), 0755); err != nil {
			return fmt.Errorf("create metadata directory for %s: %w", hostPath, err)
		}
		if err := os.WriteFile(hostPath, data, 0644); err != nil {
			return fmt.Errorf("write metadata file %s: %w", hostPath, err)
		}
		if err := os.Chmod(hostPath, 0644); err != nil {
			return fmt.Errorf("chmod metadata file %s: %w", hostPath, err)
		}
	}

	return nil
}

// cleanupClaimMetadata removes all host metadata files for a claim during
// UnprepareResourceClaims. It is a no-op if no files exist.
func (np *NetworkDriver) cleanupClaimMetadata(claimNs, claimName string) error {
	if np.metadataDir == "" {
		return nil
	}
	dir := np.claimMetadataDir(claimNs, claimName)
	if err := os.RemoveAll(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove metadata directory %s: %w", dir, err)
	}
	return nil
}
