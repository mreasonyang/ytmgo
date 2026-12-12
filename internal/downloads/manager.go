package downloads

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"

	"ytmgo/internal/accountsession"
	"ytmgo/internal/audioquality"
	"ytmgo/internal/catalog"
	"ytmgo/internal/preference"
)

type State string

const (
	Queued      State = "queued"
	Downloading State = "downloading"
	Paused      State = "paused"
	Failed      State = "failed"
	Complete    State = "complete"
	Guest             = "guest"
)

type Entry struct {
	Item         catalog.Item
	Quality      audioquality.Quality
	State        State
	Bytes, Total int64
	Failure      string
}

func (e Entry) StoredBytes() int64 { return diskSize(e.Bytes) }

type record struct {
	Entry
	Asset    string
	Format   Format
	Wrapped  []byte
	HasCover bool
}

type job struct {
	record
	life        context.Context
	revoke      context.CancelFunc
	removeAfter string
	coverURL    string
	coverOrder  uint64
}

type Remote struct {
	Format Format
	Open   func(context.Context, int64) (io.ReadCloser, error)
	Close  func()
}

type Resolve func(context.Context, string, audioquality.Quality) (Remote, error)
type Extras func(context.Context, catalog.Item) (catalog.LyricsResult, []byte)

// Revision identifies the membership of one selected library. Progress and
// pause/resume do not invalidate a confirmation, but a replacement job does.
type Revision struct {
	owner *Manager
	id    uint64
}

var ErrLibraryChanged = errors.New("download_library_changed")

type Manager struct {
	mu                  sync.Mutex
	revision            uint64
	cleanup             sync.WaitGroup
	ctx                 context.Context
	cancel              context.CancelFunc
	collections         context.Context
	cancelCollections   context.CancelFunc
	done, wake, changes chan struct{}
	root, scope         string
	online              bool
	jobs                []*job
	byID                map[string]*job
	covers              atomic.Pointer[CoverIndex]
	coverMu             sync.RWMutex
	coverJobs           map[string][]*job
	coverOrder          uint64
	coverChanges        chan struct{}
	active              *job
	activeDir           string
	abort               context.CancelFunc
	resolve             Resolve
	extras              Extras
	secrets             accountsession.Secrets
	keyMu               sync.Mutex
	key                 cipher.AEAD
}

var scopeName = regexp.MustCompile("^(guest|[a-f0-9]{24})$")
var assetName = regexp.MustCompile("^[a-f0-9]{32}$")

func New(parent context.Context, root string, secrets accountsession.Secrets, resolve Resolve, extras Extras) (*Manager, error) {
	if os.MkdirAll(root, 0700) != nil || !realDirectory(root) {
		return nil, ErrStorage
	}
	ctx, cancel := context.WithCancel(parent)
	m := &Manager{ctx: ctx, cancel: cancel, root: root, secrets: secrets, resolve: resolve, extras: extras,
		done: make(chan struct{}), wake: make(chan struct{}, 1), changes: make(chan struct{}, 1), coverChanges: make(chan struct{}, 1)}
	scope := Guest
	if data, err := os.ReadFile(filepath.Join(root, "selection")); err == nil {
		scope = string(data)
		if !scopeName.MatchString(scope) {
			cancel()
			return nil, ErrStorage
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		cancel()
		return nil, ErrStorage
	}
	if err := m.load(scope, false); err != nil {
		cancel()
		return nil, err
	}
	go m.run()
	return m, nil
}

func (m *Manager) Changes() <-chan struct{} { return m.changes }

func signal(channel chan struct{}) {
	select {
	case channel <- struct{}{}:
	default:
	}
}

func realDirectory(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.IsDir()
}

func libraryDirectory(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return ErrStorage
	}
	if !realDirectory(path) {
		return ErrStorage
	}
	return nil
}

// load stages the entire candidate before changing either selection. There
// must be no fallible steps between committing the marker and publishing it.
func (m *Manager) load(scope string, selecting bool) error {
	var records []record
	dir := filepath.Join(m.root, scope)
	if err := libraryDirectory(dir); err != nil {
		return err
	}
	// A cancelled transfer can outlive sign-out. Its index must have been
	// removed before the same account can open a fresh library.
	forgotten := m.active != nil && m.active.removeAfter == dir
	b, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if forgotten && !errors.Is(err, os.ErrNotExist) {
		return ErrStorage
	}
	if !errors.Is(err, os.ErrNotExist) && (err != nil || json.Unmarshal(b, &records) != nil) {
		return ErrStorage
	}
	jobs := make([]*job, 0, len(records))
	ids := make(map[string]*job, len(records))
	assets := make(map[string]bool, len(records))
	for _, rec := range records {
		if rec.Item.PlaybackMetadata().ID == "" || !assetName.MatchString(rec.Asset) || assets[rec.Asset] || ids[rec.Item.ID] != nil {
			return ErrStorage
		}
		assets[rec.Asset] = true
		switch rec.State {
		case Downloading, Queued:
			rec.State = Queued
		case Complete, Paused, Failed:
		default:
			return ErrStorage
		}
		if rec.Format.Length < 0 || rec.Format.Length > 64<<30 {
			return ErrStorage
		}
		rec.Total = rec.Format.Length
		var size int64
		if asset, statErr := os.Lstat(filepath.Join(dir, rec.Asset)); statErr == nil && !asset.IsDir() {
			return ErrStorage
		}
		st, err := os.Lstat(filepath.Join(dir, rec.Asset, "media"))
		if err == nil {
			if !st.Mode().IsRegular() {
				return ErrStorage
			}
			size = st.Size()
		}
		rec.Bytes = committed(size, rec.Total)
		if rec.State == Complete && (!rec.Format.valid() || size != diskSize(rec.Total) || len(rec.Wrapped) != 32+recordOverhead) {
			rec.State, rec.Failure = Failed, "media"
		}
		j := &job{record: rec, coverURL: coverURL(rec.Item.Artwork), coverOrder: uint64(len(jobs))}
		jobs = append(jobs, j)
		ids[j.Item.ID] = j
	}
	if selecting {
		if err := preference.WriteFile(filepath.Join(m.root, "selection"), []byte(scope)); err != nil {
			return ErrStorage
		}
		if forgotten {
			// The worker may finish deleting its own asset, never a new index.
			m.active.removeAfter = m.activeDir
		}
		m.retireLibrary()
	}
	// Removing a track commits its index first. Finish an interrupted cleanup
	// only within asset directories allocated by this library.
	if entries, readErr := os.ReadDir(dir); readErr == nil {
		for _, e := range entries {
			if e.IsDir() && assetName.MatchString(e.Name()) && !assets[e.Name()] {
				_ = os.RemoveAll(filepath.Join(dir, e.Name()))
			}
		}
	}
	m.scope, m.jobs, m.byID = scope, jobs, ids
	m.revision++
	for _, j := range jobs {
		j.life, j.revoke = context.WithCancel(m.ctx)
	}
	m.coverOrder = uint64(len(jobs))
	m.loadCovers()
	if selecting {
		signal(m.changes)
	}
	return nil
}

func (m *Manager) Scope() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scope
}

func (m *Manager) retireLibrary() {
	m.stopCollections()
	m.online = false
	if m.abort != nil {
		m.abort()
	}
	for _, j := range m.jobs {
		j.revoke()
	}
	m.scope, m.jobs, m.byID = "", nil, nil
	m.clearCovers()
}

// Switch publishes the new library before deleting explicitly abandoned account
// data. An ordinary failed switch keeps the previous library usable.
func (m *Manager) Switch(scope string, forget bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !scopeName.MatchString(scope) {
		return ErrStorage
	}
	if scope == m.scope {
		return nil
	}
	oldScope := m.scope
	err := m.load(scope, true)
	if forget && oldScope != "" && oldScope != Guest {
		// A sign-out/replacement explicitly revokes the old account, even if
		// the destination is unavailable. Never serve it to the new listener.
		if err != nil {
			m.retireLibrary()
			m.revision++
			signal(m.changes)
			_ = os.Remove(filepath.Join(m.root, "selection"))
		}
		oldDir := filepath.Join(m.root, oldScope)
		if m.active != nil && filepath.Dir(m.activeDir) == oldDir {
			m.active.removeAfter = oldDir
			// Only the open media file needs to wait for the worker. Retire
			// the old index now, including its wrapped keys and queue.
			if err := os.Remove(filepath.Join(oldDir, "index.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return ErrStorage
			}
		} else if err := os.RemoveAll(oldDir); err != nil {
			return ErrStorage
		}
	}
	return err
}

func (m *Manager) CanTransfer() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.online
}

func (m *Manager) Online(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.online = on
	if !on && m.abort != nil {
		m.abort()
		if j := m.active; j != nil && m.byID[j.Item.ID] == j && j.State == Downloading {
			j.State = Queued
		}
	}
	signal(m.wake)
	signal(m.changes)
}

func (m *Manager) save() error {
	return m.saveJobs(m.jobs)
}

func (m *Manager) saveJobs(jobs []*job) error {
	records := make([]record, len(jobs))
	for i, j := range jobs {
		records[i] = j.record
	}
	b, err := json.Marshal(records)
	if err != nil || preference.WriteFile(filepath.Join(m.root, m.scope, "index.json"), b) != nil {
		return ErrStorage
	}
	return nil
}

func (m *Manager) Enqueue(scope string, items []catalog.Item, q audioquality.Quality) error {
	return m.EnqueueContext(m.ctx, scope, items, q)
}

// CollectionContext binds a full-page lookup to this selection. Only a
// committed clear or a retired library invalidates lookups in progress.
func (m *Manager) CollectionContext() (context.Context, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.collections == nil {
		m.collections, m.cancelCollections = context.WithCancel(m.ctx)
	}
	return m.collections, m.scope
}

func (m *Manager) stopCollections() {
	if m.cancelCollections != nil {
		m.cancelCollections()
		m.collections, m.cancelCollections = nil, nil
	}
}

// EnqueueContext commits additions and retries together. Check cancellation
// under the same lock as RemoveAll so a canceled collection cannot reappear.
func (m *Manager) EnqueueContext(ctx context.Context, scope string, items []catalog.Item, q audioquality.Quality) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if scope == "" || scope != m.scope || m.ctx.Err() != nil || ctx.Err() != nil {
		return context.Canceled
	}
	type retry struct {
		job     *job
		state   State
		failure string
	}
	var retries []retry
	n := len(m.jobs)
	order := m.coverOrder
	for _, it := range items {
		it = it.PlaybackMetadata()
		if it.ID == "" {
			continue
		}
		if j := m.byID[it.ID]; j != nil {
			if j.State == Paused || j.State == Failed {
				retries = append(retries, retry{j, j.State, j.Failure})
				j.State, j.Failure = Queued, ""
			}
			continue
		}
		var id [16]byte
		rand.Read(id[:])
		j := &job{record: record{Entry: Entry{Item: it, Quality: q.Normalize(), State: Queued}, Asset: hex.EncodeToString(id[:])}}
		j.life, j.revoke = context.WithCancel(m.ctx)
		j.coverURL, j.coverOrder = coverURL(it.Artwork), m.coverOrder
		m.coverOrder++
		m.jobs = append(m.jobs, j)
		m.byID[it.ID] = j
	}
	if n == len(m.jobs) && len(retries) == 0 {
		return nil
	}
	if err := m.save(); err != nil {
		for _, r := range retries {
			r.job.State, r.job.Failure = r.state, r.failure
		}
		for _, j := range m.jobs[n:] {
			j.revoke()
			delete(m.byID, j.Item.ID)
		}
		clear(m.jobs[n:])
		m.jobs, m.coverOrder = m.jobs[:n], order
		return err
	}
	if n != len(m.jobs) {
		m.revision++
	}
	signal(m.wake)
	signal(m.changes)
	return nil
}

func (m *Manager) SetPaused(id string, pause bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.byID[id]
	if j == nil || j.State == Complete {
		return nil
	}
	next := Queued
	if pause {
		next = Paused
	}
	old, failure := j.State, j.Failure
	j.State, j.Failure = next, ""
	if err := m.save(); err != nil {
		j.State, j.Failure = old, failure
		return err
	}
	if m.active == j && m.abort != nil {
		m.abort()
	}
	signal(m.wake)
	signal(m.changes)
	return nil
}

func (m *Manager) assetDir(j *job) string { return filepath.Join(m.root, m.scope, j.Asset) }

func (m *Manager) Remove(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.removeSelected([]string{id}, false)
}

// RemoveSelected commits the selected rows in one write. A selection may
// contain duplicate track IDs and never cancels unrelated collection reads.
func (m *Manager) RemoveSelected(expected Revision, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.current(expected) {
		return ErrLibraryChanged
	}
	return m.removeSelected(ids, true)
}

func (m *Manager) current(expected Revision) bool {
	return expected == (Revision{m, m.revision}) && m.scope != "" && m.ctx.Err() == nil
}

func (m *Manager) removeSelected(ids []string, async bool) error {
	gone := make(map[*job]bool, len(ids))
	for _, id := range ids {
		if j := m.byID[id]; j != nil {
			gone[j] = true
		}
	}
	if len(gone) == 0 {
		return nil
	}
	kept := make([]*job, 0, len(m.jobs)-len(gone))
	removed := make([]*job, 0, len(gone))
	for _, j := range m.jobs {
		if gone[j] {
			removed = append(removed, j)
		} else {
			kept = append(kept, j)
		}
	}
	if err := m.saveJobs(kept); err != nil {
		return err
	}
	m.jobs = kept
	for _, j := range removed {
		delete(m.byID, j.Item.ID)
	}
	m.removeCovers(gone)
	return m.retireJobs(removed, async)
}

// RemoveAll publishes the empty index before revoking the current library's
// pending collection lookups. Failed writes leave the old selection intact.
func (m *Manager) RemoveAll(expected Revision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.current(expected) {
		return ErrLibraryChanged
	}
	if len(m.jobs) == 0 {
		m.stopCollections()
		return nil
	}
	if err := m.saveJobs(nil); err != nil {
		return err
	}
	m.stopCollections()
	removed := m.jobs
	m.jobs, m.byID, m.coverOrder = nil, make(map[string]*job), 0
	m.clearCovers()
	return m.retireJobs(removed, true)
}

// Revoke sources before returning. The worker owns cleanup of its open file.
// Other asset paths are unique even if the same track is re-enqueued.
func (m *Manager) retireJobs(removed []*job, async bool) error {
	dirs := make([]string, 0, len(removed))
	for _, j := range removed {
		j.revoke()
		if m.active == j && m.abort != nil {
			j.removeAfter = m.assetDir(j)
			m.abort()
		} else {
			dirs = append(dirs, m.assetDir(j))
		}
	}
	m.revision++
	signal(m.changes)
	if len(dirs) == 0 {
		return nil
	}
	cleanup := func() error {
		var err error
		for _, dir := range dirs {
			if os.RemoveAll(dir) != nil {
				err = ErrStorage
			}
		}
		return err
	}
	if !async {
		return cleanup()
	}
	m.cleanup.Go(func() {
		if cleanup() != nil {
			// The next load also removes unreferenced assets after a crash.
			log.Print("ytmgo: download cleanup incomplete, will retry on library load")
		}
	})
	return nil
}

func (m *Manager) Snapshot() []Entry {
	out, _ := m.SnapshotWithRevision()
	return out
}

func (m *Manager) SnapshotWithRevision() ([]Entry, Revision) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Entry, len(m.jobs))
	for i, j := range m.jobs {
		out[i] = j.Entry
	}
	return out, Revision{m, m.revision}
}

func (m *Manager) Has(id string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.byID[id]
	return j != nil && j.State == Complete
}

func (m *Manager) OpenTrack(id string) (*Source, Format, error) {
	m.mu.Lock()
	j := m.byID[id]
	if j == nil || j.State != Complete {
		m.mu.Unlock()
		return nil, Format{}, nil
	}
	life := j.life
	s := &Source{damage: func() { m.damaged(j, life) }, life: life, dir: m.assetDir(j), format: j.Format, bind: binding(m.scope, j.Asset, id, j.Format)}
	wrapped := j.Wrapped
	m.mu.Unlock()
	master, err := m.master(false)
	if err != nil {
		return nil, Format{}, err
	}
	s.aead, err = unwrap(master, wrapped, s.bind)
	if err != nil {
		s.damaged()
		return nil, Format{}, err
	}
	if err = s.life.Err(); err != nil {
		return nil, Format{}, err
	}
	return s, s.format, nil
}

func (m *Manager) damaged(j *job, life context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byID[j.Item.ID] != j || j.life != life || j.State != Complete {
		return
	}
	j.revoke()
	j.life, j.revoke = context.WithCancel(m.ctx)
	j.State, j.Failure = Failed, "media"
	m.removeCover(j)
	_ = m.save()
	signal(m.changes)
}

func (m *Manager) Lyrics(id string) (catalog.LyricsResult, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.byID[id]
	if j == nil || j.State != Complete {
		return catalog.LyricsResult{}, false
	}
	var result catalog.LyricsResult
	if b, err := os.ReadFile(filepath.Join(m.assetDir(j), "lyrics.json")); err == nil {
		_ = json.Unmarshal(b, &result)
	}
	return result, true
}

func (m *Manager) Cover(raw string) []byte {
	for m.ctx.Err() == nil {
		a := m.Covers().Source(raw).Asset
		if a == nil {
			break
		}
		b, err := a.Read(m.ctx)
		if !errors.Is(err, ErrInvalidCover) {
			return b
		}
		a.Reject(m.ctx)
	}
	return nil
}

func (m *Manager) Close() {
	// Serialize cancellation with the last possible cleanup.Go.
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	<-m.done
	m.cleanup.Wait()
}
