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

package inventory

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/vishvananda/netlink"
	resourceapi "k8s.io/api/resource/v1"
	"sigs.k8s.io/dranet/pkg/apis"
)

// TestAddLinkAttributesAliasLengthCap checks that an interface alias longer
// than DRA's per-attribute limit is truncated. The kernel accepts aliases of
// up to 255 bytes, and a longer attribute value makes the API server reject
// the whole ResourceSlice.
func TestAddLinkAttributesAliasLengthCap(t *testing.T) {
	tests := []struct {
		name  string
		alias string
		want  string
	}{
		{
			name:  "short alias is kept",
			alias: "uplink to tor-1",
			want:  "uplink to tor-1",
		},
		{
			name:  "alias at the limit is kept",
			alias: strings.Repeat("a", resourceapi.DeviceAttributeMaxValueLength),
			want:  strings.Repeat("a", resourceapi.DeviceAttributeMaxValueLength),
		},
		{
			name:  "long alias is truncated",
			alias: strings.Repeat("b", 255),
			want:  strings.Repeat("b", resourceapi.DeviceAttributeMaxValueLength),
		},
		{
			// 63 ASCII bytes followed by a 3-byte rune: a cut at 64 bytes
			// would split the rune.
			name:  "truncation keeps whole runes",
			alias: strings.Repeat("c", resourceapi.DeviceAttributeMaxValueLength-1) + "\u20ac" + "tail",
			want:  strings.Repeat("c", resourceapi.DeviceAttributeMaxValueLength-1),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The link only has to exist in memory: addLinkAttributes reads its
			// attributes and treats a failed address or filter lookup as none.
			link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "dranet-alias0", Index: -1, Alias: tt.alias}}
			device := &resourceapi.Device{
				Name:       "dranet-alias0",
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{},
			}
			addLinkAttributes(device, link)

			got := device.Attributes[apis.AttrAlias].StringValue
			if got == nil {
				t.Fatalf("%s not set", apis.AttrAlias)
			}
			if *got != tt.want {
				t.Errorf("%s = %q, want %q", apis.AttrAlias, *got, tt.want)
			}
			if len(*got) > resourceapi.DeviceAttributeMaxValueLength {
				t.Errorf("%s is %d bytes, more than the DRA limit of %d", apis.AttrAlias, len(*got), resourceapi.DeviceAttributeMaxValueLength)
			}
			if !utf8.ValidString(*got) {
				t.Errorf("%s = %q is not valid UTF-8", apis.AttrAlias, *got)
			}
		})
	}
}

func TestJoinAttributeValues(t *testing.T) {
	// BPF object names are at most 15 bytes; five of them need 79 bytes.
	many := []string{"cil_to_netdev", "cil_from_netdev", "tc_ingress_prog", "tc_egress_prog", "xdp_redirect"}
	tests := []struct {
		name  string
		names []string
		want  string
	}{
		{
			name:  "no names",
			names: nil,
			want:  "",
		},
		{
			name:  "names are sorted",
			names: []string{"zeta", "alpha", "mid"},
			want:  "alpha,mid,zeta",
		},
		{
			name:  "names past the limit are dropped",
			names: many,
			want:  "cil_from_netdev,cil_to_netdev,tc_egress_prog,tc_ingress_prog",
		},
		{
			name:  "a single name past the limit gives an empty value",
			names: []string{strings.Repeat("x", resourceapi.DeviceAttributeMaxValueLength+1)},
			want:  "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := append([]string(nil), tt.names...)
			got := joinAttributeValues(apis.AttrTCXProgramNames, "eth0", in)
			if got != tt.want {
				t.Errorf("joinAttributeValues(%q) = %q, want %q", tt.names, got, tt.want)
			}
			if len(got) > resourceapi.DeviceAttributeMaxValueLength {
				t.Errorf("joined value is %d bytes, more than the DRA limit of %d", len(got), resourceapi.DeviceAttributeMaxValueLength)
			}
			for i := range in {
				if in[i] != tt.names[i] {
					t.Errorf("input slice was modified: %q, want %q", in, tt.names)
					break
				}
			}
		})
	}
}
