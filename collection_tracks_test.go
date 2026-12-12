package main

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
	"ytmgo/internal/catalog"
	"ytmgo/internal/downloads"
)

func BenchmarkCollectionHeader(b *testing.B) {
	m, actions := nativeViewFixture()
	actions.DownloadCollection = func() {}
	m.Route, m.Page = "browse:VLlist", catalog.Page{Title: "Collection"}
	m.downloadStates = make(map[string]downloads.State)
	for i := range 1000 {
		it := catalog.Item{ID: fmt.Sprintf("t%010d", i), Title: "Track"}
		m.Page.Items = append(m.Page.Items, it)
		m.downloadStates[it.ID] = downloads.Complete
	}
	for rows := range slices.Chunk(m.Page.Items, 100) {
		m.Page.Shelves = append(m.Page.Shelves, catalog.Shelf{Items: rows, PlaylistSection: catalog.PlaylistSectionTracks})
	}
	tt := ui.NewTester(func(c *ui.Context) { nativeCollectionHeader(c, m, actions, palette(true), false, 24, 900) }, 900, 460)
	tt.Frame()
	tt.Frame()
	b.ResetTimer()
	for b.Loop() {
		tt.Frame()
	}
}

func TestCollectionPlaybackFollowsChosenShelf(t *testing.T) {
	first, second := catalog.Item{ID: "one"}, catalog.Item{ID: "two"}
	related := []catalog.Item{{ID: "two", Title: "Other release"}, {ID: "three"}}
	tracks := []catalog.Item{first, second}
	all := slices.Concat(tracks, related)
	page := catalog.Page{
		Items: all,
		Shelves: []catalog.Shelf{
			{PlaylistSection: catalog.PlaylistSectionTracks, Items: []catalog.Item{first, {BrowseID: "VLnotPlayable"}}},
			{PlaylistSection: catalog.PlaylistSectionTracks, Items: []catalog.Item{second}},
			{PlaylistSection: catalog.PlaylistSectionExtras, Items: related},
		},
	}
	for _, route := range []string{"browse:VLordinary", "browse:MPRE_album", likedMusicRoute} {
		app := &desktop{model: UIModel{Route: route, Page: page}}
		app.playItem(second)
		if !slices.Equal(app.model.Queue, tracks) || app.queueIndex != 1 {
			t.Fatalf("%s track click produced queue %+v at %d", route, app.model.Queue, app.queueIndex)
		}
		for i, row := range related {
			app.playItem(row)
			if !slices.Equal(app.model.Queue, related) || app.queueIndex != i {
				t.Fatalf("%s recommendation produced queue %+v at %d", route, app.model.Queue, app.queueIndex)
			}
		}
	}
	for _, route := range []string{"home", "search", "library", "downloads", "browse:UCartist"} {
		if got := pagePlaybackItems(&UIModel{Route: route, Page: page}, first); !slices.Equal(got, all) {
			t.Fatalf("noncollection %s changed the existing playback order: %+v", route, got)
		}
	}
}

func TestNativeCollectionPlayIdenticalRows(t *testing.T) {
	fixture, actions := nativeViewFixture()
	app := queueTestDesktop(t, *fixture)
	m := &app.model
	first, repeated, next, related := m.Queue[1], m.Queue[2], m.Queue[3], m.Queue[4]
	m.Route = "browse:VLduplicates"
	m.Page = catalog.Page{Title: "Duplicates", Shelves: []catalog.Shelf{
		{PlaylistSection: catalog.PlaylistSectionTracks, Items: []catalog.Item{first, repeated}},
		{PlaylistSection: catalog.PlaylistSectionTracks, Items: []catalog.Item{repeated, next}},
		{PlaylistSection: catalog.PlaylistSectionExtras, Title: "Related", Items: []catalog.Item{repeated, related}},
	}}
	m.Page.Items = []catalog.Item{first, repeated, repeated, next, repeated, related}
	actions.Play = app.playItem
	actions.PlayCollectionRow = app.playCollectionRow
	tt := ui.NewTester(func(c *ui.Context) { nativeView(c, m, actions) }, 1440, 1400)
	tt.Frame()
	// Both target rows are exact copies. Address them relative to their
	// unique neighbours so label lookup cannot choose the first copy.
	after := rect(t, tt, nativeItemLabel(next))
	tt.ClickAt(after.X+after.W/2, after.Y-after.H/2)
	if app.queueIndex != 2 || m.Current != repeated || !slices.Equal(m.Queue, []catalog.Item{first, repeated, repeated, next}) {
		t.Errorf("later playlist occurrence started at %d of %d rows", app.queueIndex, len(m.Queue))
	}
	neighbour := rect(t, tt, nativeItemLabel(related))
	tt.RightClickAt(neighbour.X+neighbour.W/2, neighbour.Y-neighbour.H/2)
	if err := chooseAppMenuItem(tt, actions.Tr("shellPlay")); err != nil {
		t.Fatal(err)
	}
	if app.queueIndex != 0 || m.Current != repeated || !slices.Equal(m.Queue, []catalog.Item{repeated, related}) {
		t.Errorf("recommendation started at %d of %d rows", app.queueIndex, len(m.Queue))
	}
	m.Page.Shelves[0].Items[0] = next
	app.playCollectionRow(first, 0, 0)
	if app.queueIndex != 0 || m.Current != repeated || !slices.Equal(m.Queue, []catalog.Item{repeated, related}) {
		t.Fatal("a menu played the replacement for a row that disappeared")
	}
}

func TestNativeCollectionHeaderTracksOnlyAndDownloadExtent(t *testing.T) {
	fixture, actions := nativeViewFixture()
	app := &desktop{historyIndex: -1, model: *fixture}
	m := &app.model
	first, last, rec := m.Queue[1], m.Queue[2], m.Current
	m.Route = "browse:VLordinary"
	m.Page = catalog.Page{Title: "Playlist", Items: []catalog.Item{first, rec},
		Shelves: []catalog.Shelf{
			{PlaylistSection: catalog.PlaylistSectionTracks, Items: []catalog.Item{first}},
			{Title: "Related", PlaylistSection: catalog.PlaylistSectionExtras, Items: []catalog.Item{rec}},
		},
		Continuation: "next-track", ContinuationSection: catalog.PlaylistSectionTracks,
	}
	app.pushHistory(true)
	m.downloadStates = map[string]downloads.State{first.ID: downloads.Complete}
	requests := 0
	actions.LoadMore = nil
	actions.Play = func(item catalog.Item) { m.Current, m.Playing = item, true }
	actions.Toggle = func() { m.Playing = !m.Playing }
	actions.DownloadCollection = func() { requests++ }
	tt := ui.NewTester(func(c *ui.Context) { nativeView(c, m, actions) }, 1280, 900)
	checkDownload := func(key string) string {
		t.Helper()
		tt.Frame()
		label := actions.Tr(key)
		if key != "nativeDownloadCollection" {
			label += " · " + actions.Tr("nativeShowDownloads")
		}
		label += " · Playlist"
		nativeAssertVisible(t, tt, label, 1280, 900)
		return label
	}
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
	}
	// Playing a recommendation must not turn the playlist button into Pause.
	click(actions.Tr("shellPlay") + " · Playlist")
	if m.Current != first || !m.Playing {
		t.Fatal("collection play toggled the recommendation")
	}
	click(actions.Tr("shellPause") + " · Playlist")
	if m.Playing {
		t.Fatal("collection did not pause its own track")
	}
	click(checkDownload("nativeDownloadCollection"))
	if requests != 1 {
		t.Fatal("downloading a complete first page did not request the remaining tracks")
	}
	actions.collectionDownloadNotice = "nativeDownloadPreparing"
	checkDownload("nativeDownloading")
	actions.collectionDownloadNotice = ""
	app.rememberCollectionTracks(app.currentCollectionLocation(), []catalog.Item{first, last})
	m.Current, m.Playing = last, true
	checkDownload("nativeDownloadCollection")
	click(actions.Tr("shellPause") + " · Playlist")
	if m.Playing {
		t.Fatal("the last known track was missing from the collection before scrolling")
	}
	m.downloadStates[last.ID] = downloads.Queued
	checkDownload("nativeDownloading")
	m.downloadStates[last.ID] = downloads.Complete
	checkDownload("nativeDownloaded")
	m.downloadStates[last.ID] = downloads.Failed
	checkDownload("nativeDownloadCollection")
	app.finishPageContinuation(0, catalog.Page{
		Items: []catalog.Item{last}, Shelves: []catalog.Shelf{{PlaylistSection: catalog.PlaylistSectionTracks, Items: []catalog.Item{last}}},
		Continuation: "outer", ContinuationSection: catalog.PlaylistSectionExtras,
	}, false, nil)
	if m.Page.HasMoreTracks() || len(m.Page.CompleteTrackIDs) != 0 || !slices.Equal(m.Page.Items, []catalog.Item{first, last, rec}) ||
		!slices.Equal(m.Page.CollectionTracks(), []catalog.Item{first, last}) {
		t.Fatalf("late tracks did not precede recommendations: %+v", m.Page)
	}
	m.downloadStates[last.ID] = downloads.Complete
	checkDownload("nativeDownloaded")
	app.finishPageContinuation(0, catalog.Page{
		Items: m.Queue[3:4], Shelves: []catalog.Shelf{{PlaylistSection: catalog.PlaylistSectionExtras, Items: m.Queue[3:4]}},
	}, false, nil)
	checkDownload("nativeDownloaded")
}

func TestCollectionDownloadManifestFollowsHistoryAndValidatesPrefix(t *testing.T) {
	tracks := []catalog.Item{{ID: "first"}, {ID: "last"}}
	page := catalog.Page{Items: slices.Clone(tracks[:1]), Continuation: "pending"}
	app := &desktop{historyIndex: -1, browseParams: "one", model: UIModel{Route: "browse:VLlist", Page: page}}
	app.pushHistory(true)
	origin := app.currentCollectionLocation()
	app.browseParams = "two"
	app.pushHistory(true)
	app.rememberCollectionTracks(origin, tracks)
	tracks[1].ID = "edited"
	app.model.downloadStates = map[string]downloads.State{"first": downloads.Complete, "last": downloads.Complete, "edited": downloads.Complete}
	if !collectionHeaderState(&app.model).missing {
		t.Fatal("an incomplete page reused another sort order's download manifest")
	}
	app.travel(-1)
	if state := collectionHeaderState(&app.model); state.missing || state.done != 2 || state.total != 2 {
		t.Fatalf("returning to the original page lost the full read: %+v", state)
	}
	app.model.Page.Items = tracks
	if !collectionHeaderState(&app.model).missing {
		t.Fatal("a changed playlist retained stale completion status")
	}
}

func TestCollectionReplayKeepsOuterContinuationSeparate(t *testing.T) {
	first, last, extra := catalog.Item{ID: "first"}, catalog.Item{ID: "last"}, catalog.Item{ID: "extra"}
	previous := catalog.Page{Continuation: "expired", Items: []catalog.Item{first, extra}, Shelves: []catalog.Shelf{
		{PlaylistSection: catalog.PlaylistSectionTracks, Items: []catalog.Item{first}},
		{PlaylistSection: catalog.PlaylistSectionExtras, Items: []catalog.Item{extra}},
	}}
	source := recoverySource{
		first: func(context.Context, pageLocation) (catalog.Page, error) {
			page := previous
			page.Continuation, page.ContinuationSection = "next-track", catalog.PlaylistSectionTracks
			return page, nil
		},
		next: func(_ context.Context, handle string) (catalog.Page, error) {
			switch handle {
			case "expired":
				return catalog.Page{}, catalog.ErrExpiredContinuation
			case "next-track":
				return catalog.Page{Items: []catalog.Item{last}, Shelves: []catalog.Shelf{{PlaylistSection: catalog.PlaylistSectionTracks, Items: []catalog.Item{last}}},
					Continuation: "recommendations", ContinuationSection: catalog.PlaylistSectionExtras}, nil
			default:
				t.Fatal("replay fetched unrelated recommendations")
				return catalog.Page{}, catalog.ErrInvalidID
			}
		},
	}
	got, replace, err := continuePage(t.Context(), source, pageLocation{route: "browse:VLordinary"}, previous)
	if err != nil || !replace || got.HasMoreTracks() || got.Continuation != "recommendations" ||
		!slices.Equal(got.CollectionTracks(), []catalog.Item{first, last}) || !slices.Equal(got.Items, []catalog.Item{first, last, extra}) {
		t.Fatalf("replay published the wrong extent: %+v, %v", got, err)
	}
}
