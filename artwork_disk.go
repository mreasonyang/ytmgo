package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bartventer/httpcache/store/driver"
	"ytmgo/internal/catalog"
)

const (
	artworkDiskBudget     = 512 << 20
	artworkDiskReserve    = 256 << 20
	artworkDiskEntryLimit = artworkDownloadLimit + 64<<10
	artworkRefLimit       = 16 << 10
)

var errArtworkStorage = errors.New("artwork cache admission declined")
var errArtworkRecordUnreadable = errors.New("cannot verify stored artwork")

// httpcache calls Set(responseID, body) then Set(urlKey, refs). Publish a
// representation's own reference and response together. A crash can leave
// only an uncommitted temp file. Independent Vary representations never
// overwrite each other's index.
type artworkDisk struct {
	dir       string
	freeSpace func(string) (uint64, error)
	artworkDiskPending
	withdrawals artworkDiskWithdrawals
}

type artworkDiskPending struct {
	mu           sync.Mutex
	pending      map[string][]byte
	pendingBytes int
}

type artworkDiskWithdrawals struct {
	mu         sync.Mutex
	versions   map[[sha256.Size]byte][][sha256.Size]byte
	count      int
	overflow   bool
	active     atomic.Bool
	generation atomic.Uint64
}

// A failed unlink cannot let a withdrawn response become reusable again.
// This ceiling covers the number of files the disk budget can hold. A client
// that accumulates more failed retirements falls back to uncached reads.
const artworkWithdrawalLimit = artworkDiskBudget / 4096

func (w *artworkDiskWithdrawals) remember(version artworkRecordVersion) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.overflow {
		return
	}
	id := sha256.Sum256([]byte(version.id))
	digests := w.versions[id]
	if slices.Contains(digests, version.digest) {
		return
	}
	if w.count == artworkWithdrawalLimit {
		w.overflow = true
		w.versions = nil
		w.count = 0
	} else {
		if w.versions == nil {
			w.versions = make(map[[sha256.Size]byte][][sha256.Size]byte)
		}
		w.versions[id] = append(digests, version.digest)
		w.count++
	}
	w.active.Store(true)
	w.generation.Add(1)
}

// Called after publishing under the directory lock. An exchange that still
// holds a withdrawn body checks the generation before handing it to its caller.
func (w *artworkDiskWithdrawals) forget(id string) {
	if !w.active.Load() {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.forgetID(sha256.Sum256([]byte(id)))
}

// A distinct on-disk version can be read immediately, including publications
// from another process. Caller holds the directory lock.
func (w *artworkDiskWithdrawals) blocksRead(version artworkRecordVersion) bool {
	if !w.active.Load() {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	id := sha256.Sum256([]byte(version.id))
	digests := w.versions[id]
	if w.overflow || slices.Contains(digests, version.digest) {
		return true
	}
	if len(digests) != 0 {
		w.forgetID(id)
	}
	return false
}

func (w *artworkDiskWithdrawals) forgetID(id [sha256.Size]byte) {
	w.count -= len(w.versions[id])
	delete(w.versions, id)
	if w.count == 0 && !w.overflow {
		w.versions = nil
		w.active.Store(false)
	}
}

func artworkDiskKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !artworkURL(u) || u.ForceQuery || u.Fragment != "" {
		return ""
	}
	if u.RawQuery != "" && !catalog.IsPublicArtworkQuery(u) {
		return ""
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func artworkRecord(key string) (group, variant string) {
	base, v, hasVariant := strings.Cut(key, "#")
	if hasVariant {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil || strconv.FormatUint(n, 10) != v {
			return "", ""
		}
	}
	return artworkDiskKey(base), v
}

func artworkRecordName(name string) (string, bool) {
	group, variant, ok := strings.Cut(name, ".")
	if !ok || len(group) != sha256.Size*2 || strings.Trim(group, "0123456789abcdef") != "" {
		return "", false
	}
	n, err := strconv.ParseUint(variant, 10, 64)
	return group, err == nil && strconv.FormatUint(n, 10) == variant
}

// Serialize filesystem operations across loaders and app instances. Nothing
// waits for HTTP or image decoding while holding this OS-released lock.
func (d *artworkDisk) lock(create bool) (*os.File, error) {
	if create {
		if err := os.MkdirAll(d.dir, 0700); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(d.dir)
	if err != nil || !info.IsDir() {
		return nil, driver.ErrNotExist
	}
	path := filepath.Join(d.dir, ".lock")
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, errArtworkStorage
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	info, err = os.Lstat(path)
	opened, statErr := f.Stat()
	if err != nil || statErr != nil || !info.Mode().IsRegular() || !os.SameFile(info, opened) {
		f.Close()
		return nil, errArtworkStorage
	}
	if err := lockArtworkFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Each record starts with the length of its JSON index row, then the row,
// then the library's serialized HTTP response. Index reads skip image bytes.
func readArtworkRecord(path string, body bool) ([]byte, error) {
	return readArtworkRecordPart(path, body, nil, 0)
}

type artworkIndexVersion struct {
	file os.FileInfo
	meta [80]byte // The HTTP entry's requested and received timestamps.
	vary string
}

func (v artworkIndexVersion) matches(other artworkIndexVersion) bool {
	return v.sameFile(other.file) && v.meta == other.meta
}

func (v artworkIndexVersion) sameFile(info os.FileInfo) bool {
	return v.file != nil && info != nil && v.file.Size() == info.Size() && os.SameFile(v.file, info)
}

func readArtworkRecordPart(path string, body bool, version *artworkIndexVersion, idLength int) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, driver.ErrNotExist
		}
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, driver.ErrNotExist
	}
	if info.Size() < 6 || info.Size() > 4+artworkRefLimit+artworkDiskEntryLimit {
		return nil, errArtworkStorage
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errArtworkStorage
	}
	var header [4]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return nil, errArtworkStorage
	}
	n := int64(binary.BigEndian.Uint32(header[:]))
	remaining := info.Size() - 4 - n
	if n <= 0 || n > artworkRefLimit || remaining <= 0 || remaining > artworkDiskEntryLimit {
		return nil, errArtworkStorage
	}
	if body {
		if _, err := f.Seek(n, io.SeekCurrent); err != nil {
			return nil, err
		}
		n = remaining
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, err
	}
	if version != nil {
		version.file = opened
		// The serialized entry begins with its ID and two RFC3339Nano times.
		// Use the immutable prefix rather than mtime, which LRU reads touch.
		if length := min(remaining-int64(idLength), int64(len(version.meta))); length > 0 {
			if _, err := f.ReadAt(version.meta[:length], 4+n+int64(idLength)); err != nil {
				return nil, err
			}
		}
	}
	return data, nil
}

type artworkRef struct {
	ID   string `json:"id"`
	Vary string `json:"vary"`
}

func parseArtworkRef(row json.RawMessage) artworkRef {
	var ref artworkRef
	if json.Unmarshal(row, &ref) != nil {
		return artworkRef{}
	}
	return ref
}

func (d *artworkDisk) Get(key string) ([]byte, error) {
	return d.get(key, nil, nil)
}

type artworkDiskSelection struct {
	key     string
	refs    map[string]artworkIndexVersion // Physical versions seen at lookup.
	matched artworkRecordVersion           // Body selected by httpcache, if any.
	vary    string                         // Vary fields of that same stored body.
}

func (d *artworkDisk) get(key string, refs *map[string]artworkIndexVersion, record *artworkRecordVersion) ([]byte, error) {
	group, variant := artworkRecord(key)
	if group == "" {
		return nil, driver.ErrNotExist
	}
	lock, err := d.lock(false)
	if err != nil {
		return nil, driver.ErrNotExist
	}
	defer lock.Close()
	if variant != "" {
		path := filepath.Join(d.dir, group+"."+variant)
		data, err := readArtworkRecord(path, true)
		if err != nil {
			return nil, err
		}
		if d.withdrawals.active.Load() {
			v := artworkRecordVersion{key, sha256.Sum256(data)}
			if d.withdrawals.blocksRead(v) {
				return nil, driver.ErrNotExist
			}
			if record != nil {
				*record = v
			}
		}
		now := time.Now()
		_ = os.Chtimes(path, now, now)
		return data, nil
	}
	rows, err := d.readRefs(key, group, refs, false)
	if err != nil {
		return nil, err
	}
	return json.Marshal(rows)
}

// Caller holds the directory lock. The optional snapshot records the versions
// httpcache could select, even when none matches the request's Vary fields.
func (d *artworkDisk) readRefs(key, group string, refs *map[string]artworkIndexVersion, includeHidden bool) ([]json.RawMessage, error) {
	read := func(variant string) ([]byte, artworkRef, error) {
		var version artworkIndexVersion
		var snapshot *artworkIndexVersion
		if refs != nil {
			snapshot = &version
		}
		row, err := readArtworkRecordPart(filepath.Join(d.dir, group+"."+variant), false, snapshot, len(key)+1+len(variant))
		if err != nil {
			return nil, artworkRef{}, err
		}
		ref := parseArtworkRef(row)
		if ref.ID != key+"#"+variant {
			return nil, artworkRef{}, errArtworkStorage
		}
		if refs != nil {
			if *refs == nil {
				*refs = make(map[string]artworkIndexVersion)
			}
			version.vary = ref.Vary
			(*refs)[variant] = version
		}
		return row, ref, nil
	}
	// httpcache uses variant 0 for responses without Vary. Writers retire
	// the old Vary scheme under this same lock before publishing a new one.
	if !includeHidden {
		if row, ref, err := read("0"); err == nil && ref.Vary == "" {
			return []json.RawMessage{row}, nil
		}
	}
	names, err := fs.Glob(os.DirFS(d.dir), group+".*")
	if err != nil {
		return nil, err
	}
	var rows []json.RawMessage
	for _, name := range names {
		path := filepath.Join(d.dir, name)
		if _, ok := artworkRecordName(name); !ok {
			continue
		}
		row, _, err := read(name[len(group)+1:])
		if err != nil {
			if errors.Is(err, errArtworkStorage) {
				_ = os.Remove(path)
			}
			continue
		}
		rows = append(rows, json.RawMessage(row))
	}
	if len(rows) == 0 {
		return nil, driver.ErrNotExist
	}
	return rows, nil
}

func (d *artworkDisk) Set(key string, data []byte) error {
	return d.setIfCurrent(key, data, &d.artworkDiskPending, nil)
}

func (d *artworkDisk) setIfCurrent(key string, data []byte, p *artworkDiskPending, selection *artworkDiskSelection) (result error) {
	var writing bool
	defer func() {
		if result != nil && !writing && selection != nil && selection.matched.id != "" {
			result = errors.Join(result, d.withdraw(selection.key, *selection))
		}
	}()
	group, variant := artworkRecord(key)
	if group == "" || len(data) == 0 || len(data) > artworkDiskEntryLimit {
		return errArtworkStorage
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if variant != "" {
		if p.pending == nil {
			p.pending = make(map[string][]byte)
		}
		// Only the interval between httpcache's two Set calls needs staging.
		cost := p.pendingBytes - cap(p.pending[key]) + cap(data)
		if cost > artworkWorkers*artworkDiskEntryLimit || len(p.pending) >= artworkWorkers*2 && p.pending[key] == nil {
			return errArtworkStorage
		}
		p.pending[key] = data
		p.pendingBytes = cost
		return nil
	}
	var refs []json.RawMessage
	if json.Unmarshal(data, &refs) != nil {
		return errArtworkStorage
	}
	for _, row := range refs {
		ref := parseArtworkRef(row)
		body := p.pending[ref.ID]
		if body == nil {
			continue
		}
		g, v := artworkRecord(ref.ID)
		if g != group || v == "" {
			continue
		}
		delete(p.pending, ref.ID)
		p.pendingBytes -= cap(body)
		if len(row) > artworkRefLimit {
			return errArtworkStorage
		}
		writing = true
		if err := d.write(group, v, ref, row, body, selection); err != nil {
			return err
		}
	}
	return nil
}

func (d *artworkDisk) write(group, variant string, ref artworkRef, row, body []byte, selection *artworkDiskSelection) (result error) {
	var matched artworkRecordVersion
	if selection != nil {
		matched = selection.matched
	}
	lock, err := d.lock(true)
	if err != nil {
		if matched.id != "" {
			d.withdrawals.remember(matched)
			return errors.Join(errArtworkRecordUnreadable, err)
		}
		return err
	}
	defer lock.Close()
	if matched.id != "" {
		if err := d.checkRecord(matched); err != nil {
			if errors.Is(err, errArtworkRecordUnreadable) {
				d.withdrawals.remember(matched)
			}
			return err
		}
		defer func() {
			if result != nil && !errors.Is(result, errArtworkRecordChanged) {
				// The replacement's policy supersedes the old response even if
				// the new body can only be used for the current request.
				_ = d.removeRecord(matched)
			}
		}()
	}
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return err
	}
	// Same-scheme siblings are independent. Check every file this write
	// would replace or retire against the original lookup before changing it.
	base, _, _ := strings.Cut(ref.ID, "#")
	var retired []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, group+".") {
			continue
		}
		if _, ok := artworkRecordName(name); !ok {
			continue
		}
		v := name[len(group)+1:]
		if v == variant && (selection == nil || ref.ID == matched.id) {
			continue
		}
		path := filepath.Join(d.dir, name)
		var version artworkIndexVersion
		var snapshot *artworkIndexVersion
		if selection != nil {
			snapshot = &version
		}
		expectedID := base + "#" + v
		existing, readErr := readArtworkRecordPart(path, false, snapshot, len(expectedID))
		if readErr != nil {
			if errors.Is(readErr, driver.ErrNotExist) || errors.Is(readErr, fs.ErrNotExist) {
				continue
			}
			// A sibling can become unreadable while the origin validates this
			// representation. Its own observed Vary and file identity establish
			// whether this write can leave it alone. Old directories may contain
			// mixed schemes, so inspect each readable sibling individually.
			if selection != nil && v != variant {
				prior, seen := selection.refs[v]
				info, _ := entry.Info()
				if seen && prior.sameFile(info) && artworkSameVary(prior.vary, ref.Vary) {
					continue
				}
				if !seen && matched.id == ref.ID && artworkSameVary(selection.vary, ref.Vary) {
					// Leave an unobserved sibling alone while updating only
					// the exact representation verified under this lock.
					continue
				}
			}
			return errors.Join(errArtworkRecordUnreadable, readErr)
		}
		old := parseArtworkRef(existing)
		sameScheme := artworkSameVary(ref.Vary, old.Vary)
		if v != variant && sameScheme {
			continue
		}
		if selection != nil && expectedID != matched.id && !selection.refs[v].matches(version) {
			return errArtworkRecordChanged
		}
		if v != variant {
			retired = append(retired, expectedID)
		}
	}
	// The new Vary scheme supersedes these exact siblings even if quota
	// or I/O prevents publishing the replacement. All comparisons above
	// have succeeded and the directory lock still protects their identities.
	defer func() {
		if result != nil {
			_ = d.retireVariants(retired)
		}
	}()
	need := int64(4 + len(row) + len(body))
	if !d.makeRoom(entries, group, need) {
		return errArtworkStorage
	}
	f, err := os.CreateTemp(d.dir, ".write-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(row)))
	_, err = io.Copy(f, io.MultiReader(bytes.NewReader(header[:]), bytes.NewReader(row), bytes.NewReader(body)))
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	// Retire a previous Vary scheme before publishing the new one. For
	// example, a formerly unvaried response must not satisfy a second
	// language once this URL starts varying by Accept-Language.
	err = d.retireVariants(retired)
	retired = nil
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(d.dir, group+"."+variant)); err != nil {
		return err
	}
	d.withdrawals.forget(ref.ID)
	return nil
}

func artworkSameVary(a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	fields := func(vary string) []string {
		var names []string
		for field := range strings.SplitSeq(vary, ",") {
			if name := strings.ToLower(strings.TrimSpace(field)); name != "" {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		return slices.Compact(names)
	}
	return slices.Equal(fields(a), fields(b))
}

type artworkDiskGroup struct {
	id    string
	files []string
	size  int64
	used  time.Time
}

// Charge both old and incoming files during atomic replacement. Each format
// and Vary representation contributes its allocated bytes to the same limit.
func (d *artworkDisk) makeRoom(entries []os.DirEntry, incoming string, need int64) bool {
	unit, err := artworkAllocationUnit(d.dir)
	if err != nil || unit <= 0 {
		return false
	}
	charge := func(n int64) int64 { return (n + unit - 1) / unit * unit }
	groups := make(map[string]*artworkDiskGroup)
	var total int64
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(d.dir, name)
		id, ok := artworkRecordName(name)
		if !ok {
			// v1 stored a bare SHA-256 filename, with no HTTP validators.
			legacy := len(name) == 64 && strings.Trim(name, "0123456789abcdef") == ""
			if legacy || strings.HasPrefix(name, ".write-") {
				if os.Remove(path) != nil {
					return false
				}
				continue
			}
			// Include unknown regular files in the size ceiling; eviction only
			// owns files matching a cache format.
			info, err := entry.Info()
			if err != nil {
				return false
			}
			total += max(charge(info.Size()), artworkFileCharge(info))
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return false
		}
		g := groups[id]
		if g == nil {
			g = &artworkDiskGroup{id: id}
			groups[id] = g
		}
		g.files = append(g.files, path)
		size := max(charge(info.Size()), artworkFileCharge(info))
		g.size += size
		total += size
		if info.ModTime().After(g.used) {
			g.used = info.ModTime()
		}
	}
	freeSpace := d.freeSpace
	if freeSpace == nil {
		freeSpace = artworkFreeSpace
	}
	free, err := freeSpace(d.dir)
	if err != nil {
		return false
	}
	need = max(charge(need), artworkWriteCharge(need))
	required := uint64(need) + artworkDiskReserve
	if total+need <= artworkDiskBudget && free >= required {
		return true
	}

	// Recover headroom when crossing the byte limit. Re-read actual
	// volume space after unlinking: snapshots and open handles can retain blocks.
	byteTarget := int64(artworkDiskBudget)
	if total+need > byteTarget {
		byteTarget = byteTarget * 4 / 5
	}
	oldest := make([]*artworkDiskGroup, 0, len(groups))
	for _, g := range groups {
		if g.id != incoming {
			oldest = append(oldest, g)
		}
	}
	sort.Slice(oldest, func(i, j int) bool { return oldest[i].used.Before(oldest[j].used) })
	for _, g := range oldest {
		for _, path := range g.files {
			if os.Remove(path) != nil {
				return false
			}
		}
		total -= g.size
		if free < required {
			free, err = freeSpace(d.dir)
			if err != nil {
				return false
			}
		}
		if total+need <= byteTarget && free >= required {
			return true
		}
	}
	return false
}

func (d *artworkDisk) Delete(key string) error {
	group, variant := artworkRecord(key)
	if group == "" {
		return driver.ErrNotExist
	}
	lock, err := d.lock(false)
	if err != nil {
		return driver.ErrNotExist
	}
	defer lock.Close()
	if variant != "" {
		return os.Remove(filepath.Join(d.dir, group+"."+variant))
	}
	names, err := fs.Glob(os.DirFS(d.dir), group+".*")
	if err != nil {
		return err
	}
	for _, name := range names {
		path := filepath.Join(d.dir, name)
		if _, ok := artworkRecordName(name); ok {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *artworkDisk) withdraw(key string, selection artworkDiskSelection) error {
	group, _ := artworkRecord(key)
	if group == "" || (key != selection.key && key != selection.matched.id) {
		return driver.ErrNotExist
	}
	lock, err := d.lock(false)
	if err != nil {
		if selection.matched.id != "" {
			d.withdrawals.remember(selection.matched)
			return errors.Join(errArtworkRecordUnreadable, err)
		}
		return err
	}
	defer lock.Close()
	if selection.matched.id != "" {
		if err := d.checkRecord(selection.matched); err != nil {
			if errors.Is(err, errArtworkRecordUnreadable) {
				d.withdrawals.remember(selection.matched)
			}
			return err
		}
		return d.removeRecord(selection.matched)
	}
	// With no selected representation there is nothing to unlink. Retry if
	// anything arrived meanwhile so httpcache can select the current Vary match.
	var current map[string]artworkIndexVersion
	if _, err := d.readRefs(key, group, &current, false); err != nil && !errors.Is(err, driver.ErrNotExist) {
		return err
	}
	if len(current) != len(selection.refs) {
		return errArtworkRecordChanged
	}
	for variant, version := range current {
		if !selection.refs[variant].matches(version) {
			return errArtworkRecordChanged
		}
	}
	return nil
}

func (d *artworkDisk) retireVariants(ids []string) error {
	var err error
	for _, id := range ids {
		err = errors.Join(err, d.removeRecord(artworkRecordVersion{id: id}))
	}
	return err
}

// Caller holds the directory lock and has already checked the body or index
// version. An obsolete Vary sibling only needs its digest if the unlink fails.
func (d *artworkDisk) removeRecord(version artworkRecordVersion) error {
	group, variant := artworkRecord(version.id)
	path := filepath.Join(d.dir, group+"."+variant)
	err := os.Remove(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		d.withdrawals.generation.Add(1)
		d.withdrawals.forget(version.id)
		return nil
	}
	if version.digest == ([sha256.Size]byte{}) {
		body, readErr := readArtworkRecord(path, true)
		if readErr != nil {
			return errors.Join(err, readErr)
		}
		version.digest = sha256.Sum256(body)
	}
	d.withdrawals.remember(version)
	return err
}

// Caller holds the directory lock. A read error cannot prove that another
// writer won. Keep an independently downloaded 200 available to its caller.
func (d *artworkDisk) checkRecord(version artworkRecordVersion) error {
	group, variant := artworkRecord(version.id)
	if group == "" || variant == "" {
		return errArtworkRecordChanged
	}
	data, err := readArtworkRecord(filepath.Join(d.dir, group+"."+variant), true)
	if errors.Is(err, driver.ErrNotExist) || errors.Is(err, fs.ErrNotExist) {
		return errArtworkRecordChanged
	}
	if err != nil {
		return errors.Join(errArtworkRecordUnreadable, err)
	}
	if sha256.Sum256(data) != version.digest || d.withdrawals.blocksRead(version) {
		return errArtworkRecordChanged
	}
	return nil
}

// Conservatively round pending writes to filesystem blocks.
func artworkWriteCharge(n int64) int64 { return (n + 4095) / 4096 * 4096 }
