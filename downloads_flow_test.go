package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"ytmgo/internal/audioquality"
	"ytmgo/internal/catalog"
	"ytmgo/internal/downloads"
)

// Downloading keeps the listener where they asked, and asking again for a
// paused or failed song restarts it.
func TestDownloadStaysOnThePageAndResumes(t *testing.T) {
	fixture, _ := nativeViewFixture()
	app := &desktop{model: *fixture, historyIndex: -1, ctx: t.Context()}
	offline := func(context.Context, string, audioquality.Quality) (downloads.Remote, error) {
		return downloads.Remote{}, context.Canceled
	}
	library, err := downloads.New(t.Context(), t.TempDir(), nil, offline, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Close()
	app.downloads = library
	it := app.model.Queue[1]
	it.ID = "AAAAAAAAAAA" // the library keeps only real video IDs
	app.downloadItem(it)
	if app.model.Route != "home" || app.model.downloadStates[it.ID] != downloads.Queued {
		t.Fatalf("route %q, state %q after Download song", app.model.Route, app.model.downloadStates[it.ID])
	}
	if err := library.SetPaused(it.ID, true); err != nil {
		t.Fatal(err)
	}
	app.refreshDownloads()
	app.downloadItem(it)
	if app.model.downloadStates[it.ID] != downloads.Queued {
		t.Fatalf("downloading a paused song again left it %q", app.model.downloadStates[it.ID])
	}
}

// Remove all takes every download of the library, queued ones too.
func TestRemoveAllDownloads(t *testing.T) {
	fixture, _ := nativeViewFixture()
	app := &desktop{model: *fixture, historyIndex: -1, ctx: t.Context()}
	offline := func(context.Context, string, audioquality.Quality) (downloads.Remote, error) {
		return downloads.Remote{}, context.Canceled
	}
	library, err := downloads.New(t.Context(), t.TempDir(), nil, offline, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Close()
	app.downloads = library
	songs := app.model.Queue[1:4]
	for i := range songs {
		songs[i].ID = fmt.Sprintf("AAAAAAAAAA%d", i)
	}
	app.enqueueDownloads(songs)
	if len(app.model.Downloads) != 3 {
		t.Fatalf("%d downloads queued, want 3", len(app.model.Downloads))
	}
	app.removeAllDownloads()
	if n := len(library.Snapshot()); n != 0 || len(app.model.Downloads) != 0 || app.model.DownloadNotice != "" {
		t.Fatalf("%d downloads left, notice %q", n, app.model.DownloadNotice)
	}
}

func TestRemovingCurrentDownloadCancelsWakeAndNextPreparation(t *testing.T) {
	app := queueTestDesktop(t, UIModel{
		Current: catalog.Item{ID: "AAAAAAAAAAA"}, Position: 42, Playing: true,
	})
	app.powerPlaybackSuspended = true
	app.preparedID = "BBBBBBBBBBB"
	wake, cancelWake := context.WithCancel(t.Context())
	defer cancelWake()
	preparation, cancelPreparation := context.WithCancel(t.Context())
	defer cancelPreparation()
	app.resumeCancel, app.prepareCancel = cancelWake, cancelPreparation
	wakeGeneration := app.powerGeneration

	// The next song was not removed, but Stop also drops its decoder.
	app.releaseRemovedDownloads(true, false)
	if app.powerPlaybackSuspended || app.powerGeneration == wakeGeneration || wake.Err() == nil {
		t.Fatal("a pending wake still owns the deleted track")
	}
	if app.preparedID != "" || app.prepareCancel != nil || preparation.Err() == nil {
		t.Fatal("next song still appears prepared after stop")
	}
	if !app.restoredTrack || app.model.Playing || app.model.Position != 42 {
		t.Fatal("removal should leave a paused bookmark for explicit playback")
	}
}

// newTestDownloads is an offline library in a temporary directory.
func newTestDownloads(t *testing.T) *downloads.Manager {
	t.Helper()
	offline := func(context.Context, string, audioquality.Quality) (downloads.Remote, error) {
		return downloads.Remote{}, context.Canceled
	}
	library, err := downloads.New(t.Context(), t.TempDir(), nil, offline, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(library.Close)
	return library
}

func TestDownloadConfirmationBelongsToVisibleLibrary(t *testing.T) {
	const account = "0123456789abcdef01234567"
	m := newTestDownloads(t)
	fixture, actions := nativeViewFixture()
	app := &desktop{ctx: t.Context(), downloads: m, model: *fixture, historyIndex: -1}
	app.model.Route = "downloads"
	actions.DownloadRemoveAll = app.confirmRemoveAllDownloads
	actions.DownloadRemove = func(ids ...string) { app.removeDownloads(app.downloadRevision, ids) }
	actions.DownloadPause = app.pauseDownload
	items := []catalog.Item{{ID: "aaaaaaaaaaa", Title: "First"}, {ID: "bbbbbbbbbbb", Title: "Second"}, {ID: "ccccccccccc", Title: "Third"}}
	app.selectDownloads(account, false)
	app.enqueueDownloads(items)
	app.selectDownloads(downloads.Guest, false)
	app.enqueueDownloads(items[:1])
	tt := ui.NewTester(func(c *ui.Context) { nativeView(c, &app.model, actions) }, 1440, 900)
	tt.Frame()
	ask := func() *nativeConfirmation {
		t.Helper()
		if err := tt.Click(actions.Tr("nativeDownloadRemoveAll")); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
		q := app.model.confirm
		if q == nil || !tt.HasText(q.body) {
			t.Fatal("missing confirmation")
		}
		return q
	}
	old := ask()
	app.selectDownloads(account, false)
	tt.Frame()
	if app.model.confirm != nil || tt.HasText(old.body) {
		t.Fatal("the guest dialog is still on screen after switching")
	}
	old.run() // Even an already-dispatched click must be harmless.
	if n := len(m.Snapshot()); n != 3 {
		t.Fatalf("guest confirmation changed account library, got %d", n)
	}
	app.selectDownloads(downloads.Guest, false)
	tt.Frame()
	old = ask()
	app.enqueueDownloads(items[1:2])
	old.run()
	if app.model.confirm != nil || len(m.Snapshot()) != 2 {
		t.Fatal("the original confirmation included a new download")
	}
	tt.Frame()
	old = ask()
	// A worker finished before the corresponding refresh reached the UI.
	if err := m.Enqueue(downloads.Guest, items[2:], audioquality.Best); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click(old.action); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if len(m.Snapshot()) != 3 || len(app.model.Downloads) != 3 {
		t.Fatal("unpublished additions were silently removed")
	}
}

func TestDownloadSelectionMenuCannotRemoveRequeuedTrack(t *testing.T) {
	app := queueTestDesktop(t, UIModel{Route: "downloads"})
	app.downloads = newTestDownloads(t)
	items := []catalog.Item{{ID: "aaaaaaaaaaa"}, {ID: "bbbbbbbbbbb"}, {ID: "ccccccccccc"}}
	app.enqueueDownloads(items)
	menu := func() func() {
		t.Helper()
		actions := app.actions(&artworkFrame{})
		for _, cmd := range nativeSelectionItems(items[:2], app.model.Route, &app.model, actions) {
			if cmd.label == actions.Tr("nativeDownloadRemoveSongs") {
				return cmd.run
			}
		}
		t.Fatal("selected downloads have no remove action")
		return nil
	}

	stale := menu()
	actions := app.actions(&artworkFrame{})
	actions.DownloadRemove(items[0].ID)
	actions.DownloadMany(items[:1])
	preparing, cancel := context.WithCancel(t.Context())
	defer cancel()
	app.preparedID, app.prepareCancel = items[0].ID, cancel
	before := app.downloads.Snapshot()
	stale()
	if len(before) != 3 || !slices.Equal(app.model.Downloads, before) ||
		!slices.Equal(app.downloads.Snapshot(), before) || preparing.Err() != nil {
		t.Fatal("the old menu changed the requeued track or its playback preparation")
	}

	current := menu()
	// A state update for the same rows must not invalidate the selection.
	app.actions(&artworkFrame{}).DownloadPause(items[1].ID, true)
	if app.model.downloadStates[items[1].ID] != downloads.Paused {
		t.Fatal("the selected download did not pause")
	}
	current()
	left := app.downloads.Snapshot()
	if len(left) != 1 || left[0].Item.ID != items[2].ID || !slices.Equal(app.model.Downloads, left) ||
		preparing.Err() == nil || app.preparedID != "" || app.model.DownloadNotice != "" {
		t.Fatal("the current menu did not remove exactly the selection and release its preparation")
	}
}

func TestDownloadRemovalFailureKeepsPlaybackPreparation(t *testing.T) {
	root := t.TempDir()
	library, err := downloads.New(t.Context(), root, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Close()
	app := queueTestDesktop(t, UIModel{Route: "downloads"})
	app.downloads = library
	const id = "aaaaaaaaaaa"
	app.downloadItem(catalog.Item{ID: id})
	preparing, cancel := context.WithCancel(t.Context())
	defer cancel()
	app.preparedID, app.prepareCancel = id, cancel
	revision := app.downloadRevision
	index := filepath.Join(root, downloads.Guest, "index.json")
	if err := os.Rename(index, index+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(index, 0700); err != nil {
		t.Fatal(err)
	}
	app.removeDownloads(revision, []string{id})
	if app.model.DownloadNotice != "nativeDownloadStorageError" || app.downloadRevision != revision ||
		app.model.downloadStates[id] != downloads.Queued || app.preparedID != id || preparing.Err() != nil {
		t.Fatal("failed index write changed the displayed selection or stopped playback preparation")
	}
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(index+".old", index); err != nil {
		t.Fatal(err)
	}
	app.removeDownloads(revision, []string{id})
	if app.model.DownloadNotice != "" || len(app.model.Downloads) != 0 || preparing.Err() == nil {
		t.Fatal("retry did not complete the original removal")
	}
}

func TestCollectionPreparationUsesDisplayedSort(t *testing.T) {
	client := catalog.NewWithOptions(catalog.Options{HTTPClient: &http.Client{Transport: artworkTransport(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}})
	app := &desktop{ctx: t.Context(), catalog: client, downloads: newTestDownloads(t), historyIndex: -1}
	app.model.Route, app.browseParams = "browse:VLcollection", "one"
	app.refreshDownloads()
	app.pushHistory(true)
	app.downloadPage()
	app.model.Query, app.browseParams = "unsubmitted", ""
	app.downloadPage()
	if app.pendingCollections != 1 {
		t.Fatal("editing the search field duplicated the visible collection lookup")
	}
	app.browseParams = "two"
	app.pushHistory(true)
	if app.collectionDownloads[app.currentCollectionLocation()] != "" {
		t.Fatal("the new sort inherited another download notice")
	}
	app.downloadPage()
	if app.pendingCollections != 2 {
		t.Fatal("the previous sort blocked the new collection lookup")
	}
	app.removeAllDownloads()
	if app.pendingCollections != 0 || len(app.collectionDownloads) != 0 {
		t.Fatal("clearing the library left a sort in progress")
	}
}

func TestRemoveAllStopsPendingCollection(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	client := catalog.NewWithOptions(catalog.Options{HTTPClient: &http.Client{Transport: artworkTransport(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		close(stopped)
		return nil, r.Context().Err()
	})}})
	app := &desktop{ctx: t.Context(), catalog: client, downloads: newTestDownloads(t), historyIndex: -1}
	app.model.Route = "browse:VLcollection"
	app.downloadItem(catalog.Item{ID: "aaaaaaaaaaa"})
	app.downloadPage()
	app.downloadPage()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("collection preparation did not start")
	}
	if app.pendingCollections != 1 {
		t.Fatal("the same collection started twice")
	}
	app.confirmRemoveAllDownloads()
	if err := app.downloads.Enqueue(downloads.Guest, []catalog.Item{{ID: "bbbbbbbbbbb"}}, audioquality.Best); err != nil {
		t.Fatal(err)
	}
	app.model.confirm.run()
	if app.pendingCollections != 1 || app.model.DownloadNotice != "nativeDownloadPreparing" || len(app.model.Downloads) != 2 {
		t.Fatal("a stale confirmation canceled or cleared the ongoing collection")
	}
	app.confirmRemoveAllDownloads()
	app.model.confirm.run()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("remove all left collection preparation running")
	}
	if app.pendingCollections != 0 || len(app.collectionDownloads) != 0 || len(app.model.Downloads) != 0 || app.model.DownloadNotice != "" {
		t.Fatal("collection UI state survived the batch removal")
	}
}

func TestDownloadCollectionCommitsToOriginAfterNavigation(t *testing.T) {
	withDesktopDispatcher(t, 30*time.Second, func(t *testing.T, _ string) {
		const first, last = "aaaaaaaaaaa", "bbbbbbbbbbb"
		transport := artworkTransport(func(r *http.Request) (*http.Response, error) {
			var body string
			switch r.URL.Query().Get("continuation") {
			case "":
				body = `{"contents":{"sectionListRenderer":{"contents":[
					{"musicPlaylistShelfRenderer":{"contents":[{"playlistPanelVideoRenderer":{"videoId":"aaaaaaaaaaa","title":{"simpleText":"First"}}}],
					 "continuations":[{"nextContinuationData":{"continuation":"remaining"}}]}},
					{"musicShelfRenderer":{"contents":[{"playlistPanelVideoRenderer":{"videoId":"ccccccccccc","title":{"simpleText":"Related"}}}]}}
				],"continuations":[{"nextContinuationData":{"continuation":"recommendations"}}]}}}`
			case "remaining":
				body = `{"continuationContents":{"musicPlaylistShelfContinuation":{"contents":[
					{"playlistPanelVideoRenderer":{"videoId":"bbbbbbbbbbb","title":{"simpleText":"Last"}}}]}}}`
			default:
				t.Error("collection download followed a recommendation cursor")
				return nil, catalog.ErrInvalidResponse
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		client := catalog.NewWithOptions(catalog.Options{HTTPClient: &http.Client{Transport: transport}})
		app := &desktop{ctx: t.Context(), catalog: client, downloads: newTestDownloads(t), historyIndex: -1}
		mygo.RunOnMain(func() {
			app.model.Route = "browse:VLcollection"
			app.model.Page = catalog.Page{Items: []catalog.Item{{ID: first}}, Continuation: "pending"}
			app.pushHistory(true)
			app.downloadItem(app.model.Page.Items[0])
			app.pauseDownload(first, true)
			app.downloadPage()
			app.navigate("downloads") // The worker's UI callback can only run after this.
		})
		for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
			var ready bool
			mygo.RunOnMain(func() {
				ready = app.pendingCollections == 0
				if !ready {
					return
				}
				rows := app.model.Downloads
				if app.model.Route != "downloads" || len(app.model.Page.CompleteTrackIDs) != 0 || app.model.DownloadNotice != "" ||
					len(rows) != 2 || rows[0].Item.ID != first || rows[1].Item.ID != last || rows[0].State != downloads.Queued || rows[1].State != downloads.Queued {
					t.Error("collection lost a retry, included recommendations or updated the wrong page")
				}
				app.travel(-1)
				state := collectionHeaderState(&app.model)
				if !slices.Equal(app.model.Page.CompleteTrackIDs, []string{first, last}) || state.missing || !state.active {
					t.Error("returning to the collection lost its active download indicator")
				}
			})
			if ready {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("collection completion was never delivered")
	})
}

func BenchmarkDesktopRemoveAllDownloads(b *testing.B) {
	library, err := downloads.New(b.Context(), b.TempDir(), nil, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer library.Close()
	app := &desktop{downloads: library, historyIndex: -1}
	app.model.Route = "downloads"
	items := make([]catalog.Item, 1000)
	for i := range items {
		items[i] = catalog.Item{ID: fmt.Sprintf("a%010d", i), Title: fmt.Sprintf("Library track %d", i), Artist: "Example artist", Album: "Example collection", Kind: "song", Duration: 3 * time.Minute}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		app.enqueueDownloads(items)
		if len(app.model.Downloads) != len(items) {
			b.Fatal("batch setup failed")
		}
		b.StartTimer()
		app.removeAllDownloads()
		b.StopTimer()
		if len(app.model.Downloads) != 0 || app.model.DownloadNotice != "" {
			b.Fatal("batch deletion failed")
		}
	}
}
