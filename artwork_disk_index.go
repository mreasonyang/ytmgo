package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The flat records remain the source of truth. Both d.mu and the OS lock
// protect this snapshot. A cold index read needs names only. The first write
// measures the managed groups, then each change remeasures just its own URL.
type artworkDiskIndex struct {
	dir, version os.FileInfo
	groups       map[string]*artworkDiskGroup
	other        []string
	unit, total  int64
}

type artworkDiskGroup struct {
	id    string
	names []string
	size  int64
	used  time.Time
}

func (index *artworkDiskIndex) names(group string) []string {
	if g := index.groups[group]; g != nil {
		return g.names
	}
	return nil
}

func (d *artworkDisk) loadIndex(lock *os.File) (*artworkDiskIndex, error) {
	dir, err := os.Lstat(d.dir)
	if err != nil || !dir.IsDir() {
		return nil, errArtworkStorage
	}
	version, err := lock.Stat()
	if err != nil {
		return nil, err
	}
	if index := d.index; index != nil &&
		os.SameFile(index.dir, dir) && index.dir.ModTime().Equal(dir.ModTime()) &&
		os.SameFile(index.version, version) && index.version.ModTime().Equal(version.ModTime()) {
		return index, nil
	}
	d.index = nil
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return nil, err
	}
	index := &artworkDiskIndex{dir: dir, version: version, groups: make(map[string]*artworkDiskGroup)}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		id, ok := artworkRecordName(name)
		if !ok {
			index.other = append(index.other, name)
			continue
		}
		g := index.groups[id]
		if g == nil {
			g = &artworkDiskGroup{id: id}
			index.groups[id] = g
		}
		g.names = append(g.names, name)
	}
	d.index = index
	return index, nil
}

// Advance the empty lock file's mtime under the exclusive lock *before*
// changing any names. Directory timestamps can coalesce, including on a
// same-name replacement. Verify the advance even on coarse filesystems.
// A crash, partial eviction or failed rename leaves no reusable snapshot.
func (d *artworkDisk) beginChange(lock *os.File, index *artworkDiskIndex) error {
	d.index = nil
	prev := index.version.ModTime()
	for _, tick := range []time.Duration{time.Microsecond, 2 * time.Second} {
		now := time.Now()
		next := prev.Add(tick)
		if now.After(next) {
			next = now
		}
		if err := os.Chtimes(lock.Name(), now, next); err != nil {
			return err
		}
		version, err := lock.Stat()
		if err != nil {
			return err
		}
		if version.ModTime().After(prev) {
			index.version = version
			return nil
		}
	}
	return errArtworkStorage
}

func (d *artworkDisk) finishChange(index *artworkDiskIndex, group string, names []string) {
	if old := index.groups[group]; old != nil {
		index.total -= old.size
		delete(index.groups, group)
	}
	if len(names) != 0 {
		g := &artworkDiskGroup{id: group, names: names}
		if index.unit != 0 && !g.measure(d.dir, index.unit) {
			return // The change is already on disk. Rebuild on the next access.
		}
		index.groups[group] = g
		index.total += g.size
	}
	dir, err := os.Lstat(d.dir)
	if err == nil && os.SameFile(index.dir, dir) {
		index.dir = dir
		d.index = index
	}
}

func artworkAllocated(info os.FileInfo, unit int64) int64 {
	return max((info.Size()+unit-1)/unit*unit, artworkFileCharge(info))
}

func (g *artworkDiskGroup) measure(dir string, unit int64) bool {
	g.size, g.used = 0, time.Time{}
	for _, name := range g.names {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		g.size += artworkAllocated(info, unit)
		if info.ModTime().After(g.used) {
			g.used = info.ModTime()
		}
	}
	return true
}

// Charge both old and incoming files during atomic replacement. Each format
// and Vary representation contributes its allocated bytes to the same limit.
func (d *artworkDisk) makeRoom(index *artworkDiskIndex, incoming string, need int64) bool {
	unit := index.unit
	if unit == 0 {
		var err error
		unit, err = artworkAllocationUnit(d.dir)
		if err != nil || unit <= 0 {
			return false
		}
	}
	// Other files can grow in place outside the writer protocol. Count them
	// on every admission, but only remove abandoned writes and v1 records.
	var other int64
	keep := index.other[:0]
	for _, name := range index.other {
		path := filepath.Join(d.dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		legacy := len(name) == 64 && strings.Trim(name, "0123456789abcdef") == ""
		if legacy || strings.HasPrefix(name, ".write-") {
			if os.Remove(path) != nil {
				return false
			}
			continue
		}
		other += artworkAllocated(info, unit)
		keep = append(keep, name)
	}
	index.other = keep
	freeSpace := d.freeSpace
	if freeSpace == nil {
		freeSpace = artworkFreeSpace
	}
	free, err := freeSpace(d.dir)
	if err != nil {
		return false
	}
	need = max((need+unit-1)/unit*unit, artworkWriteCharge(need))
	required := uint64(need) + artworkDiskReserve
	if index.unit != 0 && index.total+other+need <= artworkDiskBudget && free >= required {
		return true
	}

	// Cold admission or pressure. Body hits in other processes touch the
	// records directly, so sample the real timestamps before choosing victims.
	index.unit, index.total = unit, 0
	for _, g := range index.groups {
		if !g.measure(d.dir, unit) {
			return false
		}
		index.total += g.size
	}
	if index.total+other+need <= artworkDiskBudget && free >= required {
		return true
	}
	byteTarget := int64(artworkDiskBudget)
	if index.total+other+need > byteTarget {
		byteTarget = byteTarget * 4 / 5
	}
	oldest := make([]*artworkDiskGroup, 0, len(index.groups))
	for _, g := range index.groups {
		if g.id != incoming {
			oldest = append(oldest, g)
		}
	}
	sort.Slice(oldest, func(i, j int) bool { return oldest[i].used.Before(oldest[j].used) })
	for _, g := range oldest {
		for _, name := range g.names {
			if os.Remove(filepath.Join(d.dir, name)) != nil {
				return false
			}
		}
		delete(index.groups, g.id)
		index.total -= g.size
		// Snapshots and open handles can retain blocks after unlink.
		if free < required {
			free, err = freeSpace(d.dir)
			if err != nil {
				return false
			}
		}
		if index.total+other+need <= byteTarget && free >= required {
			return true
		}
	}
	return false
}
