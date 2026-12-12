package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bartventer/httpcache/store/driver"
)

// The fixtures using this check contain only records and the empty lock file.
func checkArtworkDiskCharges(t *testing.T, d *artworkDisk) {
	t.Helper()
	groups, size, temps := artworkDiskInventory(t, d.dir)
	if d.index == nil || d.index.unit == 0 {
		t.Fatal("successful write left no measured index")
	}
	if len(d.index.groups) != groups || d.index.total != size || temps != 0 {
		t.Fatalf("cached %d groups/%d bytes, disk has %d groups/%d bytes and %d temps",
			len(d.index.groups), d.index.total, groups, size, temps)
	}
}

func TestArtworkDiskWarmIndexUsesOnlyChangedGroup(t *testing.T) {
	d := &artworkDisk{dir: t.TempDir()}
	const first = "https://i.ytimg.com/unrelated"
	const raw = "https://i.ytimg.com/changed"
	put := func(url, variant string, size int) {
		t.Helper()
		if err := setArtworkRecord(d, url, variant, make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		checkArtworkDiskCharges(t, d)
	}
	put(first, "1", 256)
	index := d.index
	// A cold scan or remeasurement of the unrelated group would pick up
	// this timestamp. A normal write has no reason to refresh it.
	group := artworkDiskKey(first)
	used := index.groups[group].used
	old := used.Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(d.dir, group+".1"), old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Get(raw); !errors.Is(err, driver.ErrNotExist) {
		t.Fatalf("unexpected miss: %v", err)
	}
	put(raw, "2", 4096)
	put(raw, "10", 9000)
	put(raw, "2", 64<<10)
	put(raw, "2", 1)
	data, err := d.Get(raw)
	var refs []artworkRef
	if err != nil || json.Unmarshal(data, &refs) != nil || len(refs) != 2 ||
		refs[0].ID != raw+"#10" || refs[1].ID != raw+"#2" {
		t.Fatalf("replacement changed sorted references: %s, %v", data, err)
	}
	for _, key := range []string{raw + "#2", raw} {
		if err := d.Delete(key); err != nil {
			t.Fatal(err)
		}
		checkArtworkDiskCharges(t, d)
	}
	if d.index != index || !d.index.groups[group].used.Equal(used) {
		t.Fatal("warm lookup or mutation rebuilt the inventory or measured an unrelated URL")
	}
}

func TestArtworkDiskWarmPressureUsesOtherReadersLRU(t *testing.T) {
	dir := t.TempDir()
	d := &artworkDisk{dir: dir}
	const hot = "https://i.ytimg.com/old-but-read"
	const cold = "https://i.ytimg.com/evict"
	old := time.Now().Add(-time.Hour)
	seedArtworkSparseRecord(t, dir, hot, 8192, old)
	seedArtworkSparseRecord(t, dir, cold, 8192, old.Add(time.Minute))
	if err := setArtworkRecord(d, "https://i.ytimg.com/warm", "1", []byte("warm")); err != nil {
		t.Fatal(err)
	}
	peer := &artworkDisk{dir: dir}
	if _, err := peer.Get(hot + "#1"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	d.freeSpace = func(string) (uint64, error) {
		calls++
		if calls == 1 {
			return artworkDiskReserve, nil
		}
		return 1 << 40, nil
	}
	if err := setArtworkRecord(d, "https://i.ytimg.com/new", "1", []byte("new")); err != nil {
		t.Fatal(err)
	}
	checkArtworkDiskCharges(t, d)
	if _, err := d.Get(cold); !errors.Is(err, driver.ErrNotExist) || calls != 2 {
		t.Fatal("pressure did not reclaim exactly the least recently used URL")
	}
	if _, err := d.Get(hot); err != nil {
		t.Fatal("another reader's body hit was ignored")
	}
}

func TestArtworkDiskWarmUnknownFileGrowthAndRecovery(t *testing.T) {
	d := &artworkDisk{dir: t.TempDir(), freeSpace: func(string) (uint64, error) { return 1 << 40, nil }}
	path := filepath.Join(d.dir, "unowned")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	const raw = "https://i.ytimg.com/replace"
	if err := setArtworkRecord(d, raw, "1", []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, artworkDiskBudget); err != nil {
		t.Fatal(err)
	}
	if err := setArtworkRecord(d, raw, "1", []byte("over budget")); !errors.Is(err, errArtworkStorage) {
		t.Fatalf("growth outside the cache was not charged: %v", err)
	}
	if got, err := d.Get(raw + "#1"); err != nil || string(got) != "original" {
		t.Fatal("failed admission damaged the old body")
	}
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	if err := setArtworkRecord(d, raw, "1", []byte("recovered")); err != nil {
		t.Fatal(err)
	}
}

func TestArtworkDiskWarmFailedEvictionInvalidatesBothWriters(t *testing.T) {
	d := &artworkDisk{dir: t.TempDir()}
	peer := &artworkDisk{dir: d.dir}
	const cold = "https://i.ytimg.com/partial-eviction"
	const raw = "https://i.ytimg.com/preserved"
	seedArtworkSparseRecord(t, d.dir, cold, 8192, time.Now().Add(-time.Hour))
	if err := setArtworkRecord(d, raw, "1", []byte("original")); err != nil {
		t.Fatal(err)
	}
	// Force a failure after unlinking the first victim but before publishing.
	calls := 0
	peer.freeSpace = func(string) (uint64, error) {
		calls++
		if calls == 1 {
			return artworkDiskReserve, nil
		}
		return 0, errors.New("space recheck failed")
	}
	if err := setArtworkRecord(peer, raw, "1", []byte("failed")); !errors.Is(err, errArtworkStorage) || calls != 2 {
		t.Fatalf("did not fail after unlink: %v, checks=%d", err, calls)
	}
	if got, err := d.Get(raw + "#1"); err != nil || string(got) != "original" {
		t.Fatal("failed replacement lost the previous body")
	}
	peer.freeSpace = nil
	for _, writer := range []*artworkDisk{d, peer} {
		if err := setArtworkRecord(writer, raw, "1", []byte("retry")); err != nil {
			t.Fatal(err)
		}
		checkArtworkDiskCharges(t, writer)
		if _, err := writer.Get(cold); !errors.Is(err, driver.ErrNotExist) {
			t.Fatal("removed victim survived recovery")
		}
	}
}

func TestArtworkDiskWarmCorruptionRebuildsCharges(t *testing.T) {
	d := &artworkDisk{dir: t.TempDir()}
	const raw = "https://i.ytimg.com/damaged"
	for _, v := range []string{"1", "2"} {
		if err := setArtworkRecord(d, raw, v, make([]byte, 32768)); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(d.dir, artworkDiskKey(raw)+".1")
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := d.Get(raw)
	var refs []artworkRef
	if err != nil || json.Unmarshal(data, &refs) != nil || len(refs) != 1 || refs[0].ID != raw+"#2" {
		t.Fatalf("corrupt variant damaged its sibling: %s, %v", data, err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("corrupt variant survived index repair")
	}
	if err := setArtworkRecord(d, raw, "3", []byte("recovered")); err != nil {
		t.Fatal(err)
	}
	checkArtworkDiskCharges(t, d)
}

// Populate the existing flat on-disk format outside the measured loops.
// Include both a small and a large directory to expose work per unrelated URL.
func BenchmarkArtworkDiskWarm(b *testing.B) {
	for _, count := range []int{64, 5000} {
		b.Run(fmt.Sprintf("files=%d", count), func(b *testing.B) {
			d := &artworkDisk{dir: b.TempDir()}
			raw := func(i int) string { return fmt.Sprintf("https://i.ytimg.com/bench-%d", i) }
			now := time.Now()
			for i := range count {
				seedArtworkSparseRecord(b, d.dir, raw(i), 8192, now)
			}
			hit, miss := raw(count/2), raw(count)
			body := make([]byte, 8192)
			if err := setArtworkRecord(d, hit, "1", body); err != nil {
				b.Fatal(err)
			}
			b.Run("IndexHit", func(b *testing.B) {
				for b.Loop() {
					if _, err := d.Get(hit); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("IndexMiss", func(b *testing.B) {
				for b.Loop() {
					if _, err := d.Get(miss); !errors.Is(err, driver.ErrNotExist) {
						b.Fatalf("unexpected miss result: %v", err)
					}
				}
			})
			b.Run("Replace", func(b *testing.B) {
				for b.Loop() {
					if err := setArtworkRecord(d, hit, "1", body); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
