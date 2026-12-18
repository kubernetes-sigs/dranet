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

package pcidb

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	jaypipespcidb "github.com/jaypipes/pcidb"
)

func resetCache(t *testing.T) {
	t.Helper()
	cacheMu.Lock()
	cachedPath = ""
	cachedDB = nil
	cacheMu.Unlock()
	t.Cleanup(func() {
		cacheMu.Lock()
		cachedPath = ""
		cachedDB = nil
		cacheMu.Unlock()
	})
}

func writeTestPCIIDs(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestGetCachesDatabase(t *testing.T) {
	resetCache(t)

	path := writeTestPCIIDs(t, t.TempDir(), "pci.ids",
		"1234  Vendor A\n\t5678  Device A\n\t\t1234 0001  Subsys A\n\nC 02  Network controller\n\t00  Ethernet controller\n",
	)
	t.Setenv("PCIDB_PATH", path)

	db1, err := Get()
	if err != nil {
		t.Fatalf("first Get() error = %v", err)
	}
	if db1 == nil {
		t.Fatal("first Get() returned nil DB")
	}
	if v := db1.Vendors["1234"]; v == nil || v.Name != "Vendor A" {
		t.Fatalf("vendor 1234 = %+v, want Vendor A", v)
	}
	if p := db1.Products["12345678"]; p == nil || p.Name != "Device A" {
		t.Fatalf("product 12345678 = %+v, want Device A", p)
	}
	if c := db1.Classes["02"]; c == nil || c.Name != "Network controller" {
		t.Fatalf("class 02 = %+v, want Network controller", c)
	}

	db2, err := Get()
	if err != nil {
		t.Fatalf("second Get() error = %v", err)
	}
	if db1 != db2 {
		t.Fatalf("second Get() returned a different instance (%p != %p), expected cached DB", db2, db1)
	}
}

func TestGetReloadsOnPathChange(t *testing.T) {
	resetCache(t)
	dir := t.TempDir()

	pathA := writeTestPCIIDs(t, dir, "a.ids", "1234  Vendor A\n\t5678  Device A\n")
	pathB := writeTestPCIIDs(t, dir, "b.ids", "1234  Vendor B\n\t5678  Device B\n")

	t.Setenv("PCIDB_PATH", pathA)
	dbA, err := Get()
	if err != nil {
		t.Fatalf("Get(pathA) error = %v", err)
	}
	if got := dbA.Vendors["1234"].Name; got != "Vendor A" {
		t.Fatalf("Get(pathA) vendor = %q, want %q", got, "Vendor A")
	}

	t.Setenv("PCIDB_PATH", pathB)
	dbB, err := Get()
	if err != nil {
		t.Fatalf("Get(pathB) error = %v", err)
	}
	if dbB == dbA {
		t.Fatal("Get(pathB) returned stale DB from pathA")
	}
	if got := dbB.Vendors["1234"].Name; got != "Vendor B" {
		t.Fatalf("Get(pathB) vendor = %q, want %q", got, "Vendor B")
	}

	// Pointing PCIDB_PATH at a missing file must return an error rather than
	// silently serving the previously cached database.
	t.Setenv("PCIDB_PATH", filepath.Join(dir, "missing.ids"))
	if dbMissing, err := Get(); err == nil || dbMissing != nil {
		t.Fatalf("Get(missing) = (%v, %v), want (nil, error)", dbMissing, err)
	}

	// Restoring a valid path after an error must succeed.
	t.Setenv("PCIDB_PATH", pathB)
	dbB2, err := Get()
	if err != nil {
		t.Fatalf("Get(pathB) after error = %v", err)
	}
	if dbB2 != dbB {
		t.Fatalf("Get(pathB) after error returned new instance (%p != %p)", dbB2, dbB)
	}
}

func TestGetEmbeddedGzipNoRepeatedFDLeak(t *testing.T) {
	resetCache(t)

	gzPath := filepath.Join(t.TempDir(), "pci.ids.gz")
	if err := os.WriteFile(gzPath, pcidb, 0o644); err != nil {
		t.Fatalf("write embedded pci.ids.gz: %v", err)
	}
	t.Setenv("PCIDB_PATH", gzPath)

	db, err := Get()
	if err != nil {
		t.Fatalf("Get(embedded gz) error = %v", err)
	}
	if c := db.Classes["02"]; c == nil {
		t.Fatal("expected class 02 in embedded PCI DB")
	}

	entriesBefore, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("/proc/self/fd unavailable: %v", err)
	}
	for range 50 {
		got, err := Get()
		if err != nil {
			t.Fatalf("repeated Get() error = %v", err)
		}
		if got != db {
			t.Fatalf("repeated Get() returned different instance (%p != %p)", got, db)
		}
	}
	entriesAfter, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	if len(entriesAfter) != len(entriesBefore) {
		t.Fatalf("open FDs changed across repeated cached Get() calls: before=%d after=%d", len(entriesBefore), len(entriesAfter))
	}
}

func TestGetConcurrent(t *testing.T) {
	resetCache(t)

	path := writeTestPCIIDs(t, t.TempDir(), "pci.ids", "1234  Concurrent Vendor\n\t5678  Concurrent Device\n")
	t.Setenv("PCIDB_PATH", path)

	const goroutines = 16
	const iters = 50

	results := make([]*jaypipespcidb.PCIDB, goroutines)
	errs := make([]error, goroutines)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range goroutines {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			var first *jaypipespcidb.PCIDB
			for range iters {
				db, err := Get()
				if err != nil {
					errs[idx] = err
					return
				}
				if first == nil {
					first = db
				} else if db != first {
					errs[idx] = os.ErrInvalid
					return
				}
			}
			results[idx] = first
		}(i)
	}
	close(start)
	wg.Wait()

	var want *jaypipespcidb.PCIDB
	for i := range goroutines {
		if errs[i] != nil {
			t.Fatalf("goroutine %d failed: %v", i, errs[i])
		}
		if results[i] == nil {
			t.Fatalf("goroutine %d returned nil DB", i)
		}
		if want == nil {
			want = results[i]
		} else if results[i] != want {
			t.Fatalf("goroutine %d returned different DB instance (%p != %p)", i, results[i], want)
		}
	}
}
