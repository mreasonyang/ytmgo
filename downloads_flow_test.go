package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"testing"

	"ytmgo/internal/audioquality"
	"ytmgo/internal/catalog"
	"ytmgo/internal/downloads"
)

func TestDownloadExtrasOnlySavesFreshPublicCover(t *testing.T) {
	const raw = "https://i.ytimg.com/download-cover"
	body := artworkTestPNG(t, 64, 48)
	for _, tc := range []struct {
		name, control, age string
		wantCover          bool
	}{
		{"fresh", "public, max-age=3600", "0", true},
		{"stale-if-error", "public, max-age=10, stale-if-error=120", "20", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			loadHTTPArtwork(t, dir, raw, func(*http.Request) (*http.Response, error) {
				return artworkHTTPResponse(body, http.Header{"Cache-Control": {tc.control}, "Age": {tc.age}, "Etag": {`"v1"`}}), nil
			})
			c := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
				if got := req.Header.Get("If-None-Match"); tc.wantCover || got != `"v1"` {
					t.Errorf("unexpected cover revalidation with validator %q", got)
				}
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}))
			if !tc.wantCover {
				sourceArtworkFrame(c, raw, 384, artPrimary)
				c.workers.Wait()
				if shown := sourceArtworkFrame(c, raw, 384, artPrimary); shown == nil {
					t.Error("stale-if-error fixture did not display the cached cover")
				}
			}
			app := &desktop{art: c, catalog: catalog.NewWithOptions(catalog.Options{
				HTTPClient: &http.Client{Transport: artworkTransport(artworkRegressionOffline)},
			})}
			_, cover := app.downloadExtras(t.Context(), catalog.Item{ID: "AAAAAAAAAAA", Artwork: raw})
			if tc.wantCover && !bytes.Equal(cover, body) || !tc.wantCover && len(cover) != 0 {
				t.Errorf("%s response produced %d offline cover bytes", tc.name, len(cover))
			}
		})
	}
}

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
