package downloads

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"ytmgo/internal/audioquality"
	"ytmgo/internal/catalog"
)

const otherLibrary = "0123456789abcdef01234567"

func offlineLibrary(t testing.TB, root string) *Manager {
	t.Helper()
	m, err := New(t.Context(), root, &testKeys{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func TestSwitchKeepsLastGoodSelectionOnFailure(t *testing.T) {
	for _, reason := range []string{"index", "marker"} {
		t.Run(reason, func(t *testing.T) {
			root := t.TempDir()
			m := offlineLibrary(t, root)
			if err := m.Switch(otherLibrary, false); err != nil {
				t.Fatal(err)
			}
			if err := m.Enqueue(otherLibrary, []catalog.Item{song}, audioquality.Best); err != nil {
				t.Fatal(err)
			}
			before, mark := m.SnapshotWithRevision()
			lookup, _ := m.CollectionContext()
			cover := m.Covers()
			path := filepath.Join(root, "selection")
			switch reason {
			case "index":
				if err := os.WriteFile(filepath.Join(root, Guest, "index.json"), []byte("["), 0600); err != nil {
					t.Fatal(err)
				}
			case "marker":
				if err := os.Rename(path, path+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.Switch(Guest, false); !errors.Is(err, ErrStorage) {
				t.Fatalf("switch returned %v", err)
			}
			got, current := m.SnapshotWithRevision()
			if m.Scope() != otherLibrary || current != mark || !slices.Equal(before, got) || m.Covers() != cover || lookup.Err() != nil {
				t.Fatal("failed switch disturbed a live library")
			}
			m.Close()
			if reason == "marker" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".saved", path); err != nil {
					t.Fatal(err)
				}
			}
			reopened := offlineLibrary(t, root)
			if reopened.Scope() != otherLibrary || !slices.Equal(reopened.Snapshot(), before) {
				t.Fatal("restart lost the last usable selection")
			}
		})
	}
}

func TestExplicitSignOutRevokesAccountEvenIfGuestCannotOpen(t *testing.T) {
	root := t.TempDir()
	m := offlineLibrary(t, root)
	if err := m.Switch(otherLibrary, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enqueue(otherLibrary, []catalog.Item{song}, audioquality.Best); err != nil {
		t.Fatal(err)
	}
	lookup, _ := m.CollectionContext()
	_, previous := m.SnapshotWithRevision()
	guestIndex := filepath.Join(root, Guest, "index.json")
	if err := os.WriteFile(guestIndex, []byte("["), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Switch(Guest, true); !errors.Is(err, ErrStorage) {
		t.Fatalf("expected unreadable guest library, got %v", err)
	}
	entries, current := m.SnapshotWithRevision()
	if m.Scope() != "" || len(entries) != 0 || previous == current || lookup.Err() == nil || m.CanTransfer() {
		t.Fatal("the signed-out library is still selected")
	}
	for _, path := range []string{filepath.Join(root, otherLibrary), filepath.Join(root, "selection")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("sign-out left the account or its selection on disk")
		}
	}
	if err := os.WriteFile(guestIndex, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Switch(Guest, false); err != nil || m.Scope() != Guest {
		t.Fatal("could not reopen the repaired guest library")
	}
}

func TestSignInAgainBeforeForgottenTransferReturns(t *testing.T) {
	root := t.TempDir()
	started, release := make(chan struct{}), make(chan struct{})
	resolve := func(context.Context, string, audioquality.Quality) (Remote, error) {
		return remoteFixture(audioFixture(), "1", func(ctx context.Context, _ int64) (io.ReadCloser, error) {
			close(started)
			<-release // the old worker still has its media file open
			return nil, ctx.Err()
		}), nil
	}
	m, err := New(t.Context(), root, &testKeys{}, resolve, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	if err := m.Switch(otherLibrary, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enqueue(otherLibrary, []catalog.Item{song}, audioquality.Best); err != nil {
		t.Fatal(err)
	}
	m.Online(true)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("transfer did not start")
	}
	if err := m.Switch(Guest, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Switch(otherLibrary, false); err != nil {
		t.Fatal(err)
	}
	if entries := m.Snapshot(); len(entries) != 0 {
		t.Error("sign-in restored a forgotten download")
	}
	if err := m.Enqueue(otherLibrary, []catalog.Item{song}, audioquality.Saver); err != nil {
		t.Fatal(err)
	}
	unblock()
	m.Close()
	reopened := offlineLibrary(t, root)
	if entries := reopened.Snapshot(); len(entries) != 1 || entries[0].Quality != audioquality.Saver {
		t.Fatal("late transfer cleanup removed the new account index")
	}
}

func TestRemoveAllRejectsStaleConfirmation(t *testing.T) {
	m := offlineLibrary(t, t.TempDir())
	add := func(id string) {
		t.Helper()
		if err := m.Enqueue(m.Scope(), []catalog.Item{{ID: id}}, audioquality.Standard); err != nil {
			t.Fatal(err)
		}
	}
	add(song.ID)
	_, original := m.SnapshotWithRevision()
	add("ABCDEFGHIJK")
	if err := m.RemoveAll(original); !errors.Is(err, ErrLibraryChanged) || len(m.Snapshot()) != 2 {
		t.Fatal("a late addition was removed")
	}
	_, beforeRequeue := m.SnapshotWithRevision()
	if err := m.Remove(song.ID); err != nil {
		t.Fatal(err)
	}
	add(song.ID)
	if err := m.RemoveAll(beforeRequeue); !errors.Is(err, ErrLibraryChanged) {
		t.Fatal("re-adding the same ID accepted an obsolete confirmation")
	}
	_, guest := m.SnapshotWithRevision()
	lookup, _ := m.CollectionContext()
	if err := m.Switch(otherLibrary, false); err != nil {
		t.Fatal(err)
	}
	add(song.ID)
	if err := m.RemoveAll(guest); !errors.Is(err, ErrLibraryChanged) || len(m.Snapshot()) != 1 {
		t.Fatal("guest confirmation applied to another library")
	}
	if err := m.Switch(Guest, false); err != nil {
		t.Fatal(err)
	}
	if lookup.Err() == nil {
		t.Fatal("the old collection lookup survived switching away and back")
	}
	if err := m.RemoveAll(guest); !errors.Is(err, ErrLibraryChanged) || len(m.Snapshot()) != 2 {
		t.Fatal("returning to the same selection revived its old confirmation")
	}
}

func TestRemoveAllRollsBackOnWriteFailure(t *testing.T) {
	root := t.TempDir()
	m := offlineLibrary(t, root)
	if err := m.Enqueue(Guest, []catalog.Item{song}, audioquality.Standard); err != nil {
		t.Fatal(err)
	}
	_, mark := m.SnapshotWithRevision()
	if err := m.SetPaused(song.ID, true); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, Guest, "index.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	lookup, _ := m.CollectionContext()
	if err := m.RemoveSelected(mark, []string{song.ID}); !errors.Is(err, ErrStorage) {
		t.Fatalf("selected removal returned %v", err)
	}
	if err := m.RemoveAll(mark); !errors.Is(err, ErrStorage) || lookup.Err() != nil {
		t.Fatalf("removal returned %v", err)
	}
	if err := m.Enqueue(Guest, []catalog.Item{song, {ID: "ABCDEFGHIJK"}}, audioquality.Standard); !errors.Is(err, ErrStorage) {
		t.Fatalf("retry returned %v", err)
	}
	got, after := m.SnapshotWithRevision()
	if after != mark || len(got) != 1 || got[0].State != Paused || m.byID[song.ID].life.Err() != nil {
		t.Fatal("failed batch mutated the queue, source or confirmation")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveAll(mark); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "[]" {
		t.Fatalf("empty index was not published: %s %v", b, err)
	}
}

func TestRemoveSelectedPublishesOneCoverSnapshotAndKeepsOtherSources(t *testing.T) {
	m := offlineLibrary(t, t.TempDir())
	items := []catalog.Item{
		{ID: "aaaaaaaaaaa", Artwork: "https://lh3.googleusercontent.com/shared=s64"},
		{ID: "bbbbbbbbbbb", Artwork: "https://lh3.googleusercontent.com/shared=s128"},
		{ID: "ccccccccccc", Artwork: "https://lh3.googleusercontent.com/other=s128"},
		{ID: "ddddddddddd", Artwork: "https://lh3.googleusercontent.com/keep=s128"},
	}
	if err := m.Enqueue(Guest, items, audioquality.Best); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	all := slices.Clone(m.jobs)
	for _, j := range all {
		j.State, j.HasCover = Complete, true
		m.addCover(j)
	}
	m.mu.Unlock()
	before := m.Covers()
	_, revision := m.SnapshotWithRevision()
	pending, _ := m.CollectionContext()
	ids := []string{items[1].ID, items[2].ID, items[1].ID, "unknown"}
	if err := m.RemoveSelected(revision, ids); err != nil {
		t.Fatal(err)
	}
	after := m.Covers()
	if after.Revocation() != before.Revocation()+1 || after.Source(items[3].Artwork) != before.Source(items[3].Artwork) {
		t.Fatal("removal republished unaffected covers or published more than once")
	}
	shared := after.Source(items[0].Artwork).Asset
	if shared == nil || shared.job != all[0] || after.Source(items[2].Artwork).Asset != nil || before.Source(items[1].Artwork).Asset.job != all[1] {
		t.Fatal("the new cover index lost the fallback or changed the old snapshot")
	}
	if pending.Err() != nil || all[0].life.Err() != nil || all[3].life.Err() != nil || all[1].life.Err() == nil || all[2].life.Err() == nil {
		t.Fatal("partial removal retired the wrong sources")
	}
	entries := m.Snapshot()
	if len(entries) != 2 || entries[0].Item.ID != items[0].ID || entries[1].Item.ID != items[3].ID {
		t.Fatal("partial removal lost retained rows or changed their order")
	}
	if err := m.RemoveSelected(revision, []string{items[3].ID}); !errors.Is(err, ErrLibraryChanged) {
		t.Fatal("a stale menu could remove another row")
	}
}

func TestRemoveAllRetiresSourcesAndLeavesRequeuedAssetsAlone(t *testing.T) {
	root := t.TempDir()
	m := offlineLibrary(t, root)
	add := func() string {
		t.Helper()
		if err := m.Enqueue(Guest, []catalog.Item{song}, audioquality.Best); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		j := m.byID[song.ID]
		dir := m.assetDir(j)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		j.State, j.HasCover = Complete, true
		m.addCover(j)
		return dir
	}
	first := add()
	_, mark := m.SnapshotWithRevision()
	job := m.byID[song.ID]
	old := m.Covers()
	if err := m.RemoveAll(mark); err != nil {
		t.Fatal(err)
	}
	if job.life.Err() == nil || m.Has(song.ID) || m.Covers().Revocation() <= old.Revocation() || len(m.Covers().byURL) > 0 {
		t.Fatal("old sources or covers are still available")
	}
	next := add()
	if len(m.Covers().byURL) != 1 {
		t.Fatal("cover publication did not recover after bulk deletion")
	}
	m.Close()
	if _, err := os.Stat(first); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cleanup did not finish by close")
	}
	if _, err := os.Stat(next); err != nil {
		t.Fatal("cleanup touched a replacement job")
	}
}

func TestRemoveAllCancelsTransferAndLateCollection(t *testing.T) {
	root := t.TempDir()
	started := make(chan struct{})
	m, err := New(t.Context(), root, &testKeys{}, func(context.Context, string, audioquality.Quality) (Remote, error) {
		return remoteFixture(audioFixture(), "101", func(ctx context.Context, _ int64) (io.ReadCloser, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}), nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Enqueue(Guest, []catalog.Item{song}, audioquality.Standard); err != nil {
		t.Fatal(err)
	}
	_, mark := m.SnapshotWithRevision()
	m.Online(true)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("transfer did not start")
	}
	ctx, _ := m.CollectionContext()
	if err := m.RemoveAll(mark); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		t.Fatal("the former lookup is still valid")
	}
	if next, scope := m.CollectionContext(); next.Err() != nil || scope != Guest {
		t.Fatal("a new lookup cannot start after removal")
	}
	if err := m.EnqueueContext(ctx, Guest, []catalog.Item{song}, audioquality.Best); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled collection entered the empty library")
	}
	m.Close()
	files, err := os.ReadDir(filepath.Join(root, Guest))
	if err != nil || len(files) != 1 || files[0].Name() != "index.json" {
		t.Fatal("active transfer retained files after removal")
	}
}

func BenchmarkRemoveAllQueued(b *testing.B) {
	benchmarkRemoveAll(b, false)
}

func BenchmarkRemoveAllWithFiles(b *testing.B) {
	benchmarkRemoveAll(b, true)
}

func benchmarkRemoveAll(b *testing.B, withFiles bool) {
	m := offlineLibrary(b, b.TempDir())
	items := make([]catalog.Item, 1000)
	for i := range items {
		items[i] = catalog.Item{ID: fmt.Sprintf("a%010d", i), Title: "Benchmark", Kind: "song"}
	}
	var commit, drain time.Duration
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := m.Enqueue(Guest, items, audioquality.Best); err != nil {
			b.Fatal(err)
		}
		if withFiles {
			for _, j := range m.jobs {
				dir := m.assetDir(j)
				if err := os.Mkdir(dir, 0700); err != nil {
					b.Fatal(err)
				}
				for _, name := range []string{"media", "cover"} {
					if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0600); err != nil {
						b.Fatal(err)
					}
				}
			}
		}
		_, mark := m.SnapshotWithRevision()
		b.StartTimer()
		start := time.Now()
		if err := m.RemoveAll(mark); err != nil {
			b.Fatal(err)
		}
		returned := time.Now()
		m.cleanup.Wait()
		commit += returned.Sub(start)
		drain += time.Since(returned)
		b.StopTimer()
	}
	b.ReportMetric(float64(commit.Nanoseconds())/float64(b.N), "ns/commit")
	b.ReportMetric(float64(drain.Nanoseconds())/float64(b.N), "ns/cleanup")
}
