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

package apis

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// These tests walk the NetworkConfig type with reflection, so a new field is
// covered without a field list. Every leaf gets a value that names its own path,
// so a merge that reads the wrong field shows up as a difference.

// leaf is one settable value: a scalar, a pointer to a scalar, a slice, or a map.
type leaf struct {
	path string
	// get returns the leaf inside root and allocates struct pointers on the way.
	get func(root reflect.Value) reflect.Value
}

func collectLeaves(t reflect.Type, path string, get func(reflect.Value) reflect.Value) []leaf {
	switch t.Kind() {
	case reflect.Struct:
		var out []leaf
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			childPath := field.Name
			if path != "" {
				childPath = path + "." + field.Name
			}
			out = append(out, collectLeaves(field.Type, childPath, func(root reflect.Value) reflect.Value {
				return get(root).Field(i)
			})...)
		}
		return out
	case reflect.Pointer:
		if t.Elem().Kind() != reflect.Struct {
			return []leaf{{path: path, get: get}}
		}
		return collectLeaves(t.Elem(), path, func(root reflect.Value) reflect.Value {
			v := get(root)
			if v.IsNil() {
				v.Set(reflect.New(t.Elem()))
			}
			return v.Elem()
		})
	case reflect.String, reflect.Bool, reflect.Slice, reflect.Map,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return []leaf{{path: path, get: get}}
	default:
		panic("collectLeaves: unsupported kind " + t.Kind().String() + " at " + path)
	}
}

var networkConfigLeaves = collectLeaves(reflect.TypeOf(NetworkConfig{}), "", func(root reflect.Value) reflect.Value { return root })

// setValue writes a value into v. Strings carry marker and path, bools are true,
// and each number takes the next value of the counter, so no two numbers are
// equal. With a nil counter, pointers are allocated but every value is zero.
func setValue(v reflect.Value, path, marker string, next *int64) {
	number := func() int64 {
		if next == nil {
			return 0
		}
		n := *next
		*next++
		return n
	}
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		setValue(v.Elem(), path, marker, next)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			setValue(v.Field(i), path+"."+v.Type().Field(i).Name, marker, next)
		}
	case reflect.String:
		if next != nil {
			v.SetString(marker + ":" + path)
		}
	case reflect.Bool:
		v.SetBool(next != nil)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n := number()
		if v.OverflowInt(n) {
			panic(fmt.Sprintf("setValue: %d does not fit in %s at %s", n, v.Type(), path))
		}
		v.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n := number()
		if n < 0 || v.OverflowUint(uint64(n)) {
			panic(fmt.Sprintf("setValue: %d does not fit in %s at %s", n, v.Type(), path))
		}
		v.SetUint(uint64(n))
	case reflect.Slice:
		elem := reflect.New(v.Type().Elem()).Elem()
		setValue(elem, path, marker, next)
		// Spare capacity lets the tests see an append that writes into an input.
		v.Set(reflect.Append(reflect.MakeSlice(v.Type(), 0, 4), elem))
	case reflect.Map:
		key := reflect.New(v.Type().Key()).Elem()
		setValue(key, path+"[key]", marker, next)
		val := reflect.New(v.Type().Elem()).Elem()
		setValue(val, path+"[value]", marker, next)
		m := reflect.MakeMap(v.Type())
		m.SetMapIndex(key, val)
		v.Set(m)
	default:
		panic("setValue: unsupported kind " + v.Kind().String() + " at " + path)
	}
}

// fixtureOffsets gives each fullConfig marker its own number range.
// TestFixtureNumbersAreUnique checks that no two ranges share a number.
var fixtureOffsets = map[string]int64{"user": 0, "x": 50, "cloud": 100}

// fullConfig sets every leaf. Numbers count up from the offset of the marker.
func fullConfig(marker string) *NetworkConfig {
	offset, ok := fixtureOffsets[marker]
	if !ok {
		panic("fullConfig: no offset for marker " + marker)
	}
	config := &NetworkConfig{}
	root := reflect.ValueOf(config).Elem()
	next := offset + 1
	for _, l := range networkConfigLeaves {
		setValue(l.get(root), l.path, marker, &next)
	}
	// The merge drops IPVlan unless the type is IPVLAN.
	config.Interface.Type = InterfaceTypeIPVLAN
	return config
}

// zeroConfig allocates every pointer but leaves every value zero.
func zeroConfig() *NetworkConfig {
	config := &NetworkConfig{}
	root := reflect.ValueOf(config).Elem()
	for _, l := range networkConfigLeaves {
		setValue(l.get(root), l.path, "", nil)
	}
	config.Interface.Type = InterfaceTypeIPVLAN
	return config
}

// singleLeafConfig sets one leaf only. Its numbers count up from n.
func singleLeafConfig(l leaf, n int64) *NetworkConfig {
	config := &NetworkConfig{}
	setValue(l.get(reflect.ValueOf(config).Elem()), l.path, "x", &n)
	if strings.HasPrefix(l.path, "Interface.IPVlan") {
		config.Interface.Type = InterfaceTypeIPVLAN
	}
	return config
}

// oneSidedMerges are the ways to merge a single input with nothing.
var oneSidedMerges = []struct {
	name  string
	merge func(input *NetworkConfig) *NetworkConfig
}{
	{"user only", func(in *NetworkConfig) *NetworkConfig { return MergeNetworkConfig(in, &NetworkConfig{}) }},
	{"user only, nil cloud", func(in *NetworkConfig) *NetworkConfig { return MergeNetworkConfig(in, nil) }},
	{"cloud only", func(in *NetworkConfig) *NetworkConfig { return MergeNetworkConfig(&NetworkConfig{}, in) }},
	{"cloud only, nil user", func(in *NetworkConfig) *NetworkConfig { return MergeNetworkConfig(nil, in) }},
}

// A value set on one side only must survive the merge unchanged, for every
// field, and the merge must not change either input.
func TestMergeKeepsEveryFieldFromEitherSide(t *testing.T) {
	want := fullConfig("x")
	for _, tc := range []struct {
		name  string
		merge func(input, empty *NetworkConfig) *NetworkConfig
	}{
		{"user only", func(in, empty *NetworkConfig) *NetworkConfig { return MergeNetworkConfig(in, empty) }},
		{"cloud only", func(in, empty *NetworkConfig) *NetworkConfig { return MergeNetworkConfig(empty, in) }},
		{"user only, nil cloud", func(in, _ *NetworkConfig) *NetworkConfig { return MergeNetworkConfig(in, nil) }},
		{"cloud only, nil user", func(in, _ *NetworkConfig) *NetworkConfig { return MergeNetworkConfig(nil, in) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := fullConfig("x")
			empty := &NetworkConfig{}
			if diff := cmp.Diff(want, tc.merge(input, empty)); diff != "" {
				t.Errorf("merge lost or changed a field (-want +got):\n%s", diff)
			}
			assertInputUnchanged(t, "input", want, input)
			assertInputUnchanged(t, "empty input", &NetworkConfig{}, empty)
		})
	}
}

// One leaf at a time: the result must hold that leaf and nothing else, and must
// not share memory with the input. This catches a merge that reads a neighbor
// field, which whole-config fixtures cannot see when both fields hold the same
// value.
func TestMergeKeepsEachFieldAlone(t *testing.T) {
	for i, l := range networkConfigLeaves {
		want := singleLeafConfig(l, int64(i)+1)
		for _, tc := range oneSidedMerges {
			t.Run(l.path+"/"+tc.name, func(t *testing.T) {
				input := singleLeafConfig(l, int64(i)+1)
				got := tc.merge(input)
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("(-want +got):\n%s", diff)
				}
				assertNoSharedMemory(t, "input", reflect.ValueOf(got), reflect.ValueOf(input))
			})
		}
	}
}

// collectBlocks returns every pointer-to-struct field, such as Interface.VRF.
// get returns the pointer itself and allocates parent blocks on the way.
func collectBlocks(t reflect.Type, path string, get func(reflect.Value) reflect.Value) []leaf {
	switch t.Kind() {
	case reflect.Struct:
		var out []leaf
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			childPath := field.Name
			if path != "" {
				childPath = path + "." + field.Name
			}
			out = append(out, collectBlocks(field.Type, childPath, func(root reflect.Value) reflect.Value {
				return get(root).Field(i)
			})...)
		}
		return out
	case reflect.Pointer:
		if t.Elem().Kind() != reflect.Struct {
			return nil
		}
		return append([]leaf{{path: path, get: get}}, collectBlocks(t.Elem(), path, func(root reflect.Value) reflect.Value {
			v := get(root)
			if v.IsNil() {
				v.Set(reflect.New(t.Elem()))
			}
			return v.Elem()
		})...)
	case reflect.Slice, reflect.Map:
		// get cannot reach into an element, so such a block would be skipped.
		if hasBlock(t.Elem()) {
			panic("collectBlocks: " + path + " holds a pointer to a struct inside an element")
		}
	}
	return nil
}

// hasBlock reports whether t holds a pointer to a struct at any depth.
func hasBlock(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer:
		return t.Elem().Kind() == reflect.Struct || hasBlock(t.Elem())
	case reflect.Slice, reflect.Map:
		return hasBlock(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if hasBlock(t.Field(i).Type) {
				return true
			}
		}
	}
	return false
}

// emptyBlockConfig sets one block to a non-nil empty value, like `vrf: {}`.
func emptyBlockConfig(block leaf) *NetworkConfig {
	config := &NetworkConfig{}
	v := block.get(reflect.ValueOf(config).Elem())
	v.Set(reflect.New(v.Type().Elem()))
	if strings.HasPrefix(block.path, "Interface.IPVlan") {
		config.Interface.Type = InterfaceTypeIPVLAN
	}
	return config
}

// An empty block is not the same as an absent one. It must survive the merge as
// a new empty block, so validation still sees what the source sent.
func TestMergeKeepsEmptyNestedBlocks(t *testing.T) {
	blocks := collectBlocks(reflect.TypeOf(NetworkConfig{}), "", func(root reflect.Value) reflect.Value { return root })
	if len(blocks) == 0 {
		t.Fatal("found no pointer-to-struct field in NetworkConfig")
	}
	for _, block := range blocks {
		for _, tc := range oneSidedMerges {
			t.Run(block.path+"/"+tc.name, func(t *testing.T) {
				input := emptyBlockConfig(block)
				got := tc.merge(input)
				if diff := cmp.Diff(emptyBlockConfig(block), got); diff != "" {
					t.Errorf("(-want +got):\n%s", diff)
				}
				assertNoSharedMemory(t, "input", reflect.ValueOf(got), reflect.ValueOf(input))
				assertInputUnchanged(t, "input", emptyBlockConfig(block), input)
			})
		}
		// An empty block must not hide a set block on the other side.
		t.Run(block.path+"/empty user block over a full provider", func(t *testing.T) {
			user, cloud := emptyBlockConfig(block), fullConfig("cloud")
			if diff := cmp.Diff(fullConfig("cloud"), MergeNetworkConfig(user, cloud)); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
			assertInputUnchanged(t, "user input", emptyBlockConfig(block), user)
			assertInputUnchanged(t, "cloud input", fullConfig("cloud"), cloud)
		})
		t.Run(block.path+"/empty provider block under a full user", func(t *testing.T) {
			user, cloud := fullConfig("user"), emptyBlockConfig(block)
			if diff := cmp.Diff(fullConfig("user"), MergeNetworkConfig(user, cloud)); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
			assertInputUnchanged(t, "user input", fullConfig("user"), user)
			assertInputUnchanged(t, "cloud input", emptyBlockConfig(block), cloud)
		})
	}
}

// With both sides set, every scalar and pointer takes the user value, slices
// and maps combine, and neither input changes.
func TestMergeUserWinsEveryField(t *testing.T) {
	user := fullConfig("user")
	// Both sides name the same VRF. With different names the merge drops the
	// provider VRF, and no VRF field would be merged from two values.
	vrfName := user.Interface.VRF.Name
	newCloud := func() *NetworkConfig {
		config := fullConfig("cloud")
		config.Interface.VRF.Name = vrfName
		return config
	}
	cloud := newCloud()
	want := fullConfig("user")
	want.Interface.Addresses = append(append([]string{}, cloud.Interface.Addresses...), user.Interface.Addresses...)
	want.Routes = append(append([]RouteConfig{}, cloud.Routes...), user.Routes...)
	want.Rules = append(append([]RuleConfig{}, cloud.Rules...), user.Rules...)
	want.Neighbors = append(append([]NeighborConfig{}, cloud.Neighbors...), user.Neighbors...)
	want.Ethtool.Features = unionBoolMaps(cloud.Ethtool.Features, user.Ethtool.Features)
	want.Ethtool.PrivateFlags = unionBoolMaps(cloud.Ethtool.PrivateFlags, user.Ethtool.PrivateFlags)

	if diff := cmp.Diff(want, MergeNetworkConfig(user, cloud)); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
	assertInputUnchanged(t, "user input", fullConfig("user"), user)
	assertInputUnchanged(t, "cloud input", newCloud(), cloud)
}

// The merge drops IPVlan when the resolved type is not IPVLAN. The inputs must
// keep their IPVlan block on that path too.
func TestMergeDropsIPVlanWithoutChangingInputs(t *testing.T) {
	empty := func() *NetworkConfig { return &NetworkConfig{} }
	ipvlan := func() *NetworkConfig { return fullConfig("cloud") }
	passthrough := func(marker string) func() *NetworkConfig {
		return func() *NetworkConfig {
			config := fullConfig(marker)
			config.Interface.Type = InterfaceTypePassthrough
			return config
		}
	}
	for _, tc := range []struct {
		name  string
		user  func() *NetworkConfig
		cloud func() *NetworkConfig
	}{
		{"user only", passthrough("user"), empty},
		{"cloud only", empty, passthrough("cloud")},
		{"both sides", passthrough("user"), passthrough("cloud")},
		{"user type over a provider ipvlan type", passthrough("user"), ipvlan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user, cloud := tc.user(), tc.cloud()
			if user.Interface.IPVlan == nil && cloud.Interface.IPVlan == nil {
				t.Fatal("no input has an IPVlan block, so the test checks nothing")
			}
			got := MergeNetworkConfig(user, cloud)
			if got.Interface.Type != InterfaceTypePassthrough {
				t.Errorf("Type = %q, want %q", got.Interface.Type, InterfaceTypePassthrough)
			}
			if got.Interface.IPVlan != nil {
				t.Errorf("IPVlan = %+v, want nil", got.Interface.IPVlan)
			}
			assertInputUnchanged(t, "user input", tc.user(), user)
			assertInputUnchanged(t, "cloud input", tc.cloud(), cloud)
		})
	}
}

func unionBoolMaps(first, second map[string]bool) map[string]bool {
	out := map[string]bool{}
	for k, v := range first {
		out[k] = v
	}
	for k, v := range second {
		out[k] = v
	}
	return out
}

// A user pointer wins even when it points at a zero value (false, 0, ""), for
// every pointer field at any depth. mergo dropped such a value (issue 294).
func TestMergeUserZeroPointerWinsEveryField(t *testing.T) {
	user := zeroConfig()
	cloud := fullConfig("cloud")
	merged := MergeNetworkConfig(user, cloud)
	assertUserPointersKept(t, "", reflect.ValueOf(merged).Elem(), reflect.ValueOf(user).Elem())
	assertInputUnchanged(t, "user input", zeroConfig(), user)
	assertInputUnchanged(t, "cloud input", fullConfig("cloud"), cloud)
}

// The other direction: a user pointer to a set value wins over a provider
// pointer to a zero value. This catches a merge where a provider false wins.
func TestMergeUserPointerWinsOverZeroEveryField(t *testing.T) {
	user := fullConfig("user")
	cloud := zeroConfig()
	merged := MergeNetworkConfig(user, cloud)
	assertUserPointersKept(t, "", reflect.ValueOf(merged).Elem(), reflect.ValueOf(user).Elem())
	assertInputUnchanged(t, "user input", fullConfig("user"), user)
	assertInputUnchanged(t, "cloud input", zeroConfig(), cloud)
}

// assertUserPointersKept fails when a pointer that user set does not hold the
// user value in merged.
func assertUserPointersKept(t *testing.T, path string, merged, user reflect.Value) {
	t.Helper()
	switch merged.Kind() {
	case reflect.Struct:
		for i := 0; i < merged.NumField(); i++ {
			assertUserPointersKept(t, path+"."+merged.Type().Field(i).Name, merged.Field(i), user.Field(i))
		}
	case reflect.Pointer:
		if user.IsNil() {
			return
		}
		if merged.IsNil() {
			t.Errorf("%s: user set it, merged has nil", path)
			return
		}
		if merged.Elem().Kind() == reflect.Struct {
			assertUserPointersKept(t, path, merged.Elem(), user.Elem())
			return
		}
		if want, got := user.Elem().Interface(), merged.Elem().Interface(); got != want {
			t.Errorf("%s: user set %v, merged has %v", path, want, got)
		}
	}
}

// assertInputUnchanged fails when got differs from want, or when a slice in got
// holds a value between its length and its capacity. want must be a fresh value.
func assertInputUnchanged(t *testing.T, name string, want, got *NetworkConfig) {
	t.Helper()
	// A want that shares memory with got changes with it and hides the change.
	if shared := sharedMemory(reflect.ValueOf(want), reflect.ValueOf(got)); len(shared) > 0 {
		t.Fatalf("want for the %s is not a fresh value, it shares memory at %q", name, shared)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("merge changed the %s (-want +got):\n%s", name, diff)
	}
	written, _ := spareCapacity(reflect.ValueOf(got).Elem(), "")
	for _, path := range written {
		t.Errorf("merge wrote into the spare capacity of %s%s", name, path)
	}
}

// spareCapacity walks v and returns two lists of slice paths: slices with a
// non-zero element between length and capacity, and non-empty slices with no
// spare capacity. Equality checks stop at the length, so an append that writes
// into an input slice is only visible there.
func spareCapacity(v reflect.Value, path string) (written, full []string) {
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			w, f := spareCapacity(v.Field(i), path+"."+v.Type().Field(i).Name)
			written, full = append(written, w...), append(full, f...)
		}
	case reflect.Pointer:
		if !v.IsNil() {
			return spareCapacity(v.Elem(), path)
		}
	case reflect.Slice:
		if v.Len() > 0 && v.Cap() == v.Len() {
			full = append(full, path)
		}
		whole := v.Slice(0, v.Cap())
		for i := v.Len(); i < whole.Len(); i++ {
			if !whole.Index(i).IsZero() {
				written = append(written, path)
				break
			}
		}
		for i := 0; i < v.Len(); i++ {
			w, f := spareCapacity(v.Index(i), fmt.Sprintf("%s[%d]", path, i))
			written, full = append(written, w...), append(full, f...)
		}
	case reflect.Map:
		for iter := v.MapRange(); iter.Next(); {
			w, f := spareCapacity(iter.Value(), fmt.Sprintf("%s[%v]", path, iter.Key()))
			written, full = append(written, w...), append(full, f...)
		}
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
	default:
		panic("spareCapacity: unsupported kind " + v.Kind().String() + " at " + path)
	}
	return written, full
}

// The walk itself is tested here, because a correct merge never writes into
// spare capacity, so the merge tests alone cannot show that the check works.
func TestSpareCapacityWalk(t *testing.T) {
	type item struct{ Ints []int }
	type box struct {
		Ints  []int
		Items []item
		M     map[string][]int
		P     *item
	}
	roomy := func() []int { return append(make([]int, 0, 4), 1) }
	// written has a value between its length and its capacity.
	written := func() []int { return append(roomy(), 2)[:1] }
	for _, tc := range []struct {
		name        string
		value       box
		wantWritten []string
		wantFull    []string
	}{
		{name: "empty"},
		{name: "spare capacity untouched", value: box{Ints: roomy(), Items: append(make([]item, 0, 4), item{Ints: roomy()})}},
		{name: "no spare capacity", value: box{Ints: []int{1}}, wantFull: []string{".Ints"}},
		{name: "value past the length", value: box{Ints: written()}, wantWritten: []string{".Ints"}},
		{name: "inside a slice element", value: box{Items: append(make([]item, 0, 4), item{Ints: written()})}, wantWritten: []string{".Items[0].Ints"}},
		{name: "inside a map value", value: box{M: map[string][]int{"k": written()}}, wantWritten: []string{".M[k]"}},
		{name: "behind a pointer", value: box{P: &item{Ints: written()}}, wantWritten: []string{".P.Ints"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotWritten, gotFull := spareCapacity(reflect.ValueOf(tc.value), "")
			if diff := cmp.Diff(tc.wantWritten, gotWritten); diff != "" {
				t.Errorf("written (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantFull, gotFull); diff != "" {
				t.Errorf("full (-want +got):\n%s", diff)
			}
		})
	}
}

// Two equal numbers hide a merge that reads the wrong field, so no number may
// repeat within a fixture or across fixtures.
func TestFixtureNumbersAreUnique(t *testing.T) {
	seen := map[int64]string{}
	for marker := range fixtureOffsets {
		walkNumbers(reflect.ValueOf(fullConfig(marker)).Elem(), marker, func(n int64, path string) {
			if other, ok := seen[n]; ok {
				t.Errorf("%s and %s both hold %d", other, path, n)
			}
			seen[n] = path
		})
	}
	if len(seen) == 0 {
		t.Fatal("the fixtures hold no number, so the test checks nothing")
	}
}

// walkNumbers calls visit for every integer in v, at any depth.
func walkNumbers(v reflect.Value, path string, visit func(n int64, path string)) {
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			walkNumbers(v.Field(i), path+"."+v.Type().Field(i).Name, visit)
		}
	case reflect.Pointer:
		if !v.IsNil() {
			walkNumbers(v.Elem(), path, visit)
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			walkNumbers(v.Index(i), fmt.Sprintf("%s[%d]", path, i), visit)
		}
	case reflect.Map:
		for iter := v.MapRange(); iter.Next(); {
			walkNumbers(iter.Key(), path+"[key]", visit)
			walkNumbers(iter.Value(), fmt.Sprintf("%s[%v]", path, iter.Key()), visit)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		visit(v.Int(), path)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		visit(int64(v.Uint()), path)
	case reflect.String, reflect.Bool:
	default:
		panic("walkNumbers: unsupported kind " + v.Kind().String() + " at " + path)
	}
}

// The spare capacity check needs fixtures whose slices have room to append.
func TestFixtureSlicesHaveSpareCapacity(t *testing.T) {
	for name, config := range map[string]*NetworkConfig{"fullConfig": fullConfig("x"), "zeroConfig": zeroConfig()} {
		if _, full := spareCapacity(reflect.ValueOf(config).Elem(), ""); len(full) > 0 {
			t.Errorf("%s has slices without spare capacity: %v", name, full)
		}
	}
}

// assertNoSharedMemory fails on any memory that merged shares with input. Both
// are pointers to a config, so a merge that returns its input is seen too.
// Whole-struct equality cannot see aliasing, so this check is separate.
func assertNoSharedMemory(t *testing.T, name string, merged, input reflect.Value) {
	t.Helper()
	for _, path := range sharedMemory(merged, input) {
		t.Errorf("merged%s shares memory with the %s", path, name)
	}
}

// sharedMemory returns the paths in result that point at memory reachable from
// input: a pointer target, a map, or a slice element. It walks into slice
// elements and map values, and it does not rely on index alignment, because
// append and dedupe move elements. It compares start addresses only, so it does
// not see a pointer into the middle of a struct or a slice element.
func sharedMemory(result, input reflect.Value) []string {
	refs := map[uintptr]bool{}
	walkRefs(input, "", func(addr uintptr, _ string) bool {
		refs[addr] = true
		return true
	})
	var shared []string
	walkRefs(result, "", func(addr uintptr, path string) bool {
		if refs[addr] {
			shared = append(shared, path)
		}
		// Do not report everything below a shared reference again.
		return !refs[addr]
	})
	slices.Sort(shared)
	return slices.Compact(shared)
}

// walkRefs calls visit with the address of every pointer target, map, and slice
// element reachable from v, including the spare capacity of a slice. It walks
// below a reference only when visit returns true.
func walkRefs(v reflect.Value, path string, visit func(addr uintptr, path string) bool) {
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			walkRefs(v.Field(i), path+"."+v.Type().Field(i).Name, visit)
		}
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		// Every zero-size value has the same address, so it proves nothing.
		if v.Type().Elem().Size() == 0 || visit(v.Pointer(), path) {
			walkRefs(v.Elem(), path, visit)
		}
	case reflect.Map:
		if v.IsNil() || !visit(v.Pointer(), path) {
			return
		}
		for iter := v.MapRange(); iter.Next(); {
			entry := fmt.Sprintf("%s[%v]", path, iter.Key())
			walkRefs(iter.Key(), entry, visit)
			walkRefs(iter.Value(), entry, visit)
		}
	case reflect.Slice:
		whole := v.Slice(0, v.Cap())
		for i := 0; i < whole.Len(); i++ {
			if v.Type().Elem().Size() != 0 && !visit(whole.Index(i).Addr().Pointer(), path) {
				return
			}
		}
		for i := 0; i < v.Len(); i++ {
			walkRefs(v.Index(i), fmt.Sprintf("%s[%d]", path, i), visit)
		}
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
	default:
		panic("walkRefs: unsupported kind " + v.Kind().String() + " at " + path)
	}
}

// The walk itself is tested here, because no NetworkConfig type holds a pointer
// inside a slice element or a map value today.
func TestSharedMemoryWalk(t *testing.T) {
	type item struct{ P *int }
	type box struct {
		P     *int
		Items []item
		Ints  []int
		M     map[string]*int
	}
	newInt := func(n int) *int { return &n }
	input := box{
		P:     newInt(1),
		Items: []item{{P: newInt(2)}},
		Ints:  append(make([]int, 0, 4), 3, 4),
		M:     map[string]*int{"k": newInt(5)},
	}
	for _, tc := range []struct {
		name   string
		result box
		want   []string
	}{
		{
			name: "deep copy",
			result: box{
				P:     newInt(1),
				Items: []item{{P: newInt(2)}},
				Ints:  []int{3, 4},
				M:     map[string]*int{"k": newInt(5)},
			},
		},
		{name: "same pointer", result: box{P: input.P}, want: []string{".P"}},
		{name: "pointer inside a slice element", result: box{Items: []item{{P: input.Items[0].P}}}, want: []string{".Items[0].P"}},
		{name: "pointer inside a moved slice element", result: box{Items: []item{{}, {P: input.Items[0].P}}}, want: []string{".Items[1].P"}},
		{name: "pointer as a map value", result: box{M: map[string]*int{"k": input.M["k"]}}, want: []string{".M[k]"}},
		{name: "same map", result: box{M: input.M}, want: []string{".M"}},
		{name: "same backing array", result: box{Ints: input.Ints}, want: []string{".Ints"}},
		{name: "sub-slice with a different start", result: box{Ints: input.Ints[1:]}, want: []string{".Ints"}},
		{name: "append into spare capacity", result: box{Ints: append(input.Ints, 9)[2:]}, want: []string{".Ints"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sharedMemory(reflect.ValueOf(tc.result), reflect.ValueOf(input))
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}

	t.Run("same root pointer", func(t *testing.T) {
		got := sharedMemory(reflect.ValueOf(&input), reflect.ValueOf(&input))
		if diff := cmp.Diff([]string{""}, got); diff != "" {
			t.Errorf("(-want +got):\n%s", diff)
		}
	})
}

// The result must not share memory with either input, including when the other
// input is nil, because a merge can take a shortcut on that path.
func TestMergeSharesNoMemoryWithInputs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		user, cloud *NetworkConfig
	}{
		{"user only", fullConfig("x"), &NetworkConfig{}},
		{"user only, nil cloud", fullConfig("x"), nil},
		{"cloud only", &NetworkConfig{}, fullConfig("x")},
		{"cloud only, nil user", nil, fullConfig("x")},
		{"both", fullConfig("user"), fullConfig("cloud")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merged := MergeNetworkConfig(tc.user, tc.cloud)
			for name, input := range map[string]*NetworkConfig{"user input": tc.user, "cloud input": tc.cloud} {
				if input == nil {
					continue
				}
				assertNoSharedMemory(t, name, reflect.ValueOf(merged), reflect.ValueOf(input))
			}
		})
	}
}
