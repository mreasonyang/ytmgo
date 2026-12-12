package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo/ui"
	"ytmgo/internal/catalog"
)

// The first empty page advances. The second repeats the raw query cursor,
// then succeeds if the reader explicitly retries the last good handle.
func stalledPageClient(t *testing.T) (*catalog.Client, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	transport := artworkTransport(func(r *http.Request) (*http.Response, error) {
		var body, want string
		switch calls.Add(1) {
		case 1:
			body = `{"contents":{"musicShelfRenderer":{"contents":[{"playlistPanelVideoRenderer":{"videoId":"abc123DEF_-","title":{"simpleText":"First"}}}],"continuations":[{"nextContinuationData":{"continuation":"A"}}]}}}`
		case 2, 3:
			want = "A"
			if calls.Load() == 3 {
				want = "B"
			}
			body = `{"continuationContents":{"musicShelfContinuation":{"contents":[],"continuations":[{"nextContinuationData":{"continuation":"B"}}]}}}`
		case 4:
			want = "B"
			body = `{"continuationContents":{"musicShelfContinuation":{"contents":[{"playlistPanelVideoRenderer":{"videoId":"def456ABC_-","title":{"simpleText":"Last"}}}]}}}`
		default:
			t.Error("stalled stream was fetched again")
			return nil, catalog.ErrInvalidResponse
		}
		if r.URL.Query().Get("continuation") != want {
			t.Error("unexpected upstream cursor or replay")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return catalog.NewWithOptions(catalog.Options{HTTPClient: &http.Client{Transport: transport}}), &calls
}

func TestNativeContinuationRawLoopStopsUntilManualRetry(t *testing.T) {
	client, calls := stalledPageClient(t)
	fixture, actions := nativeViewFixture()
	app := &desktop{ctx: t.Context(), model: *fixture, historyIndex: -1}
	m := &app.model
	m.Route, m.Query = "search", "query"
	var err error
	m.Page, err = client.Search(t.Context(), m.Query)
	if err != nil || len(m.Page.Items) != 1 {
		t.Fatalf("missing initial page: %+v, %v", m.Page, err)
	}
	actions.LoadMore = func() {
		m.Loading, m.Error, m.ErrorScope = true, "", ""
		next, replace, err := continuePage(t.Context(), client, app.currentPageLocation(), m.Page)
		app.finishPageContinuation(app.pageGeneration, next, replace, err)
	}
	mount := func() *ui.Tester {
		tt := ui.NewTester(func(c *ui.Context) { nativeView(c, m, actions) }, 1280, 900)
		for range 12 {
			tt.Frame()
		}
		return tt
	}
	mount()
	if calls.Load() != 3 || !nativeContinuationFailed(m) || len(m.Page.Items) != 1 || m.Current != fixture.Current || !m.Playing {
		t.Fatalf("automatic paging did not stop in place after a loop: requests=%d, error=%q", calls.Load(), m.Error)
	}
	tt := mount()
	if calls.Load() != 3 {
		t.Fatal("remounting the scroll view automatically retried the stalled page")
	}
	if err := tt.Click(actions.Tr("buttonRetry")); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 4 || m.Error != "" || len(m.Page.Items) != 2 || m.Page.Items[1].Title != "Last" || m.Page.Continuation != "" {
		t.Fatalf("retry did not finish the visible list: %+v, requests=%d", m.Page, calls.Load())
	}
}

func TestContinuationReplayRejectsRawLoopWithoutPublishingPartialPage(t *testing.T) {
	client, calls := stalledPageClient(t)
	previous := catalog.Page{Items: recoveryItems(0, 3), Continuation: "expired"}
	next, replace, err := continuePage(t.Context(), client, pageLocation{route: "search", query: "query"}, previous)
	if !errors.Is(err, catalog.ErrStalledContinuation) || !replace || calls.Load() != 3 || len(next.Items) != 0 || next.Continuation != "" {
		t.Fatalf("failed recovery published a partial list or retried the loop: %+v, %v, requests=%d", next, err, calls.Load())
	}
}
