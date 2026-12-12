package main

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"ytmgo/internal/audioquality"
	"ytmgo/internal/catalog"
)

func (a *desktop) navigate(route string) {
	if a.model.glideToTop(route) {
		a.invalidate()
		return
	}
	a.openRoute(route)
}

// Account changes open the destination even when the previous account was
// looking at the same route and its old scroll position is still on screen.
func (a *desktop) openRoute(route string) {
	a.model.Immersive = false
	a.browseParams = ""
	if route == "search" {
		a.model.FocusSearch = true
		a.invalidate()
		return
	}
	a.loadPage(route, "", true)
}

// glideToTop glides the page back to its top when route is the page shown
// and it is scrolled down, as choosing a tab already shown does, and reports
// whether it did; at the top, choosing it loads the page again.
func (m *UIModel) glideToTop(route string) bool {
	if route != m.Route || route == "search" || m.Immersive || m.Loading || m.pageScroll == nil || m.pageScroll.Y <= 0.5 {
		return false
	}
	m.pageScroll.ScrollTo(0, 0, ui.Animation{Duration: tokenMotionSlow, Ease: tokenMotionEase})
	return true
}

func (a *desktop) search(q string) {
	q = strings.TrimSpace(q)
	if q != "" {
		a.model.Immersive = false
		a.loadPage("search", q, true)
	}
}
func (a *desktop) openItem(it catalog.Item) {
	if it.BrowseID != "" && it.Kind != "song" && it.Kind != "video" {
		a.browseParams = it.BrowseParams
		a.loadPage("browse:"+it.BrowseID, "", true)
		// The header shows at once from what the item already says, so its
		// cover can travel there from the item's; the rest comes as it loads.
		a.model.Page = catalog.Page{Title: it.Title, Creator: it.Artist, Artwork: it.Artwork}
	} else if it.ID != "" {
		a.playItem(it)
	}
}
func (a *desktop) reload() {
	location := a.currentPageLocation()
	a.browseParams = location.params
	a.loadPage(location.route, location.query, false)
}

// signedOutLibraryPage leaves the explanation and its action to the library
// card instead of repeating them under the heading.
func signedOutLibraryPage(tr func(string) string) catalog.Page {
	return catalog.Page{Title: tr("shellLibraryTitle")}
}

func (a *desktop) loadPage(route, q string, record bool) {
	if record {
		a.protectReturnPage()
		a.beginPagePresentation()
	} else {
		// Reload replaces the artwork capture within the same scroll visit.
		a.resetPageArtworkView()
	}
	if a.pageCancel != nil {
		a.pageCancel()
	}
	a.pageGeneration++
	generation := a.pageGeneration
	a.pageCancel = nil
	a.likedChanges = nil
	a.model.Route = route
	a.model.Query = q
	a.model.Loading = true
	a.model.Error = ""
	a.model.ErrorScope = ""
	a.model.AccountNotice = ""
	a.model.Page = catalog.Page{}
	if route == "downloads" {
		a.model.Loading = false
		a.refreshDownloads()
		a.pushHistory(record)
		a.invalidate()
		return
	}
	if route == "library" {
		if a.model.LibraryLoaded && a.libraryPage != nil {
			a.model.LibraryCached = true
			a.model.Page = a.libraryDisplayPage()
			a.model.Loading = false
		}
		if a.model.SignedIn {
			a.pushHistory(record)
			request := a.loadLibrary(!record)
			request.pageGeneration = generation
		} else if !a.model.LibraryCached {
			a.model.Loading = false
			a.model.Page = signedOutLibraryPage(a.tr)
			a.pushHistory(record)
		} else {
			a.pushHistory(record)
		}
		a.invalidate()
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	if !record {
		ctx = catalog.Refresh(ctx)
	}
	params := a.browseParams
	a.pageCancel = cancel
	// Reserve the destination before it finishes: Retry updates this entry,
	// and Back can still reach the origin after a failed or pending load.
	a.pushHistory(record)
	a.invalidate()
	go func() {
		defer cancel()
		started := time.Now()
		var page catalog.Page
		var err error
		switch {
		case route == "home":
			page, err = a.catalog.Home(ctx)
		case route == "explore":
			page, err = a.catalog.Explore(ctx)
		case route == "search":
			page, err = a.catalog.Search(ctx, q)
		case strings.HasPrefix(route, "browse:"):
			page, err = a.catalog.BrowseWithParams(ctx, strings.TrimPrefix(route, "browse:"), params)
		}
		if ctx.Err() != nil && err == nil {
			return
		}
		a.post(func() {
			if generation != a.pageGeneration {
				return
			}
			recordCatalogDiagnostic(a.diagnosticPath, err, time.Since(started))
			a.model.Loading = false
			if err != nil {
				a.catalogFailure(err)
				return
			}
			a.resetPageArtworkView()
			a.model.Page = page
			a.reconcileLikedMusic()
			switch route {
			case "home":
				a.model.Page.Title = a.greeting()
			case "explore":
				a.model.Page.Title = a.tr("shellNavExplore")
			case "search":
				a.model.Page.Title = q
			}
			a.pushHistory(false)
		})
	}()
}

// The sidebar keeps loading across navigation. Opening Library during that
// request attaches the current page, so both views receive the same result.
type libraryRequest struct {
	cancel         context.CancelFunc
	pageGeneration uint64
	scope          string
}

func (a *desktop) loadLibrary(force ...bool) *libraryRequest {
	if a.libraryRequest != nil {
		return a.libraryRequest
	}
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	if len(force) > 0 && force[0] {
		ctx = catalog.Refresh(ctx)
	}
	request := &libraryRequest{cancel: cancel, scope: a.libraryScope}
	a.libraryRequest = request
	a.model.LibraryRefreshing = true
	a.model.LibraryErrorKey = ""
	extent := 0
	if a.libraryPage != nil {
		extent = len(a.libraryPage.Items)
	}
	go func() {
		defer cancel()
		page, err := loadLibraryExtent(ctx, a.catalog, extent)
		a.post(func() { a.finishLibrary(request, page, err) })
	}()
	return request
}

func (a *desktop) finishLibrary(request *libraryRequest, page catalog.Page, err error) {
	if a.libraryRequest != request {
		return
	}
	a.libraryRequest = nil
	a.model.LibraryRefreshing = false
	if err == nil {
		a.libraryPage = &page
		a.model.LibraryItems = page.Items
		a.model.LibraryLoaded = true
		a.model.LibraryCached = false
		if request.scope == a.libraryScope {
			a.saveLibrarySnapshot(page)
		}
	} else {
		a.model.LibraryErrorKey = catalogErrorKey(err)
		if a.model.LibraryLoaded {
			a.model.LibraryCached = true
		}
	}
	if a.model.Route != "library" || request.pageGeneration != a.pageGeneration {
		return
	}
	a.model.Loading = false
	if err != nil {
		if a.model.LibraryLoaded {
			a.resetPageArtworkView()
			a.model.Page = a.libraryDisplayPage()
			return
		}
		a.catalogFailure(err)
		return
	}
	a.resetPageArtworkView()
	a.model.Page = a.libraryDisplayPage()
	a.pushHistory(false)
}

func (a *desktop) resetLibrary() {
	if a.libraryRequest != nil {
		a.libraryRequest.cancel()
		a.libraryRequest = nil
	}
	a.model.LibraryItems = nil
	a.model.LibraryLoaded = false
	a.model.LibraryErrorKey = ""
	a.model.LibraryCached, a.model.LibraryRefreshing = false, false
}

func (a *desktop) retryLibrary() {
	if !a.model.SignedIn {
		return
	}
	if a.model.Route == "library" {
		a.reload()
		return
	}
	a.loadLibrary(true)
	a.invalidate()
}

func (a *desktop) greeting() string {
	h := time.Now().Hour()
	key := "shellGreetingEvening"
	switch {
	case h < 5:
		key = "shellGreetingNight"
	case h < 12:
		key = "shellGreetingMorning"
	case h < 18:
		key = "shellGreetingAfternoon"
	}
	return a.tr(key)
}

func (a *desktop) pushHistory(record bool) {
	location := pageLocation{a.model.Route, a.model.Query, a.browseParams}
	if !record {
		location = a.currentPageLocation()
	}
	entry := historyEntry{route: location.route, query: location.query, page: a.model.Page, params: location.params,
		openedCover: a.model.openedCover, needsReload: a.model.Loading && a.model.Page.Continuation == "", likedChanges: a.likedChanges}
	if record || a.historyIndex < 0 || a.historyIndex >= len(a.history) {
		end := min(max(a.historyIndex+1, 0), len(a.history))
		a.history = append(a.history[:end], entry)
		if len(a.history) > 24 {
			a.history = a.history[1:]
			if a.returnPage != nil {
				a.returnPage.index--
			}
		}
		a.historyIndex = len(a.history) - 1
	} else if a.historyIndex >= 0 {
		a.history[a.historyIndex] = entry
	}
	a.model.CanBack = a.historyIndex > 0
	a.model.CanForward = a.historyIndex+1 < len(a.history)
}

func (a *desktop) invalidateHistory() {
	a.clearReturnPage()
	a.resetPageArtworkView()
	for i := range a.history {
		a.history[i].needsReload = true
	}
}

func (a *desktop) travel(delta int) {
	i := a.historyIndex + delta
	if delta == 0 || i < 0 || i >= len(a.history) {
		return
	}
	switch {
	case delta == 1:
		a.protectReturnPage()
	case delta == -1 && a.returnPage != nil && a.returnPage.index == i:
		// The returning viewport releases the previews after its first paint.
		a.model.restorePageViewport = &a.returnPage.viewport
		a.returnPage = nil
	default:
		a.clearReturnPage()
	}
	a.beginPagePresentation()
	if a.pageCancel != nil {
		a.pageCancel()
	}
	a.pageGeneration++
	a.historyIndex = i
	e := a.history[i]
	a.model.Route = e.route
	a.model.Query = e.query
	a.model.Page = e.page
	a.likedChanges = e.likedChanges
	a.model.openedCover = e.openedCover
	a.browseParams = e.params
	a.model.Loading = false
	a.model.Error = ""
	a.model.ErrorScope = ""
	a.model.Immersive = false
	a.model.CanBack = i > 0
	a.model.CanForward = i+1 < len(a.history)
	if e.route == "downloads" {
		a.refreshDownloads()
	}
	if e.needsReload {
		a.loadPage(e.route, e.query, false)
		return
	}
	// The sidebar keeps refreshing Library while another route is visible.
	// Returning joins that request or shows the result it already delivered.
	if e.route == "library" && a.model.LibraryLoaded && a.libraryPage != nil {
		if a.libraryRequest != nil {
			a.libraryRequest.pageGeneration = a.pageGeneration
		}
		a.model.Page = a.libraryDisplayPage()
	}
	a.invalidate()
}

// The saved viewport belongs to the one history entry immediately behind
// the current page. Updating the current entry during a load keeps it intact.
type pageReturn struct {
	index    int
	viewport nativePageViewport
}

func (a *desktop) protectReturnPage() {
	i := a.historyIndex
	if i < 0 || i >= len(a.history) || a.history[i].route != a.model.Route {
		a.clearReturnPage()
		return
	}
	a.model.restorePageViewport = nil
	a.returnPage = &pageReturn{index: i, viewport: a.model.pageViewport}
	if a.art != nil {
		a.art.setReturnPreviews(a.lastArtworkView.items())
	}
}

func (a *desktop) clearReturnPage() {
	a.returnPage = nil
	a.model.restorePageViewport = nil
	if a.art != nil {
		a.art.setReturnPreviews(nil)
	}
}

func (a *desktop) finishPageReturn(viewport *nativePageViewport) {
	if a.windowVisible && viewport != nil && a.model.restorePageViewport == viewport {
		a.clearReturnPage()
	}
}

func (a *desktop) beginPagePresentation() {
	a.model.pageScroll = nil
	a.model.pageScrollRevision++
	a.resetPageArtworkView()
}

func (a *desktop) resetPageArtworkView() {
	a.lastArtworkView.reset()
	a.model.pageArtworkRevision++
	a.model.pageViewport = nativePageViewport{}
}

func (a *desktop) playItem(it catalog.Item) {
	if it.ID == "" {
		a.openItem(it)
		return
	}
	items := pagePlaybackItems(&a.model, it)
	index := slices.Index(items, it)
	if index < 0 {
		index = slices.IndexFunc(items, func(v catalog.Item) bool { return v.ID == it.ID })
	}
	if index >= 0 {
		a.replaceQueue(items, index)
	} else {
		a.replaceQueue([]catalog.Item{it}, 0)
	}
	a.startTrack(it)
	if index < 0 {
		generation, queueGeneration := a.playGeneration, a.queueGeneration
		go func() {
			ctx, cancel := context.WithTimeout(a.ctx, 25*time.Second)
			defer cancel()
			queue, err := a.catalog.Queue(ctx, it.ID)
			if err != nil {
				return
			}
			a.post(func() { a.finishQueue(generation, queueGeneration, queue) })
		}()
	}
}

func (a *desktop) finishQueue(generation, queueGeneration uint64, items []catalog.Item) {
	if generation != a.playGeneration || queueGeneration != a.queueGeneration || len(a.model.Queue) != 1 {
		return
	}
	current := a.model.Queue[0]
	queue := make([]catalog.Item, 1, len(items)+1)
	queue[0] = current
	for _, it := range items {
		if it.ID != "" && it.ID != current.ID {
			queue = append(queue, it)
		}
	}
	a.replaceQueue(queue, 0)
	a.prepareNext()
}

func (a *desktop) replaceQueue(items []catalog.Item, index int) {
	a.queueGeneration++
	a.model.Queue, a.queueIndex, a.queueOriginalOrder = items, index, nil
	if a.model.Shuffle && len(items) > 0 {
		a.shuffleUpcoming()
	}
}

func (a *desktop) startTrack(it catalog.Item) {
	a.startTrackAt(it, 0)
}

func (a *desktop) startTrackAt(it catalog.Item, at time.Duration) {
	if a.player == nil {
		a.setError("nativeRuntimeMissing")
		a.model.ErrorScope = ""
		return
	}
	a.cancelResume()
	a.powerPlaybackSuspended = false
	if a.playCancel != nil {
		a.playCancel()
	}
	a.cancelSeek()
	a.playGeneration++
	// A pending preparation may not have reached Player.Prepare yet. Only a
	// load from the start of that same song can claim it.
	if a.prepareCancel != nil && (a.preparedID != it.ID || at != 0) {
		a.cancelPreparation()
	}
	a.preparedID = ""
	generation := a.playGeneration
	// A deliberate retry of the same track also restarts its requested video.
	if a.videoID == it.ID {
		a.videoID = ""
	}
	ctx, cancel := context.WithCancel(a.ctx)
	a.playCancel = cancel
	a.restoredTrack = false
	a.model.Current = it
	if a.model.AudioQualityNotice == "nativeAudioQualitySaved" {
		a.model.AudioQualityNotice = ""
	}
	a.model.Position = at.Seconds()
	a.model.Duration = it.Duration.Seconds()
	a.model.Playing = false
	a.model.PlaybackLoading = true
	a.loadPending = true
	a.setLyricsNotice("shellLoading")
	a.model.Liked = it.Liked
	a.model.PlaybackError = ""
	a.endedHandled = true
	a.publishPausedTrack()
	a.invalidate()
	if a.model.SignedIn && !it.LikeKnown {
		accountGeneration, likeGeneration := a.accountGeneration, a.likeGeneration
		go func() {
			track, err := a.catalog.Track(ctx, it.ID)
			if err != nil || !track.LikeKnown {
				return
			}
			a.post(func() {
				if generation == a.playGeneration && accountGeneration == a.accountGeneration && likeGeneration == a.likeGeneration {
					a.setLiked(it.ID, track.Liked)
				}
			})
		}()
	}
	go func() {
		err := a.player.LoadAt(ctx, it.ID, at)
		a.post(func() {
			if generation != a.playGeneration {
				return
			}
			// The foreground load has finished claiming its decoder. Retire
			// any late preparation even when this was the final queue row.
			if a.prepareCancel != nil {
				a.cancelPreparation()
			}
			a.loadPending = false
			a.model.PlaybackLoading = false
			if errors.Is(err, context.Canceled) {
				// A seek may replace an in-flight load of this same track.
				// Its newer player generation owns the bookmark and loading UI.
				state := a.player.Snapshot()
				a.model.PlaybackLoading = state.Loading
				a.applyPlaybackState(state)
				return
			}
			if err != nil && ctx.Err() == nil {
				// Resolution may fail before the decoder has a position (for
				// example, during account setup). Keep the bookmark for Retry.
				a.restoredTrack = at > 0
				state := a.player.Snapshot()
				recordPlaybackDiagnostic(a.diagnosticPath, "audio", state.Error, state.ErrorDetails)
				a.playbackFailure(state)
			} else if err == nil {
				a.endedHandled = false
				state := a.player.Snapshot()
				recordPlaybackDiagnostic(a.diagnosticPath, "audio", "ready")
				mygo.NowPlaying.Set(mygo.NowPlayingInfo{Title: it.Title, Artist: it.Artist, Album: it.Album, Duration: state.Duration, Position: state.Position, State: mygo.PlaybackPlaying, Commands: mygo.MediaPlay | mygo.MediaPause | mygo.MediaNext | mygo.MediaPrevious | mygo.MediaSeek})
				a.prepareNext()
				a.applyPlaybackState(state)
			}
		})
	}()
	go func() {
		lyrics, err := a.trackLyrics(ctx, it.ID)
		a.post(func() {
			if generation != a.playGeneration || ctx.Err() != nil {
				return
			}
			if err != nil && !errors.Is(err, catalog.ErrNoLyrics) {
				a.setLyricsNotice("nativeLyricsError")
			} else if err != nil || lyrics.Text == "" {
				a.setLyricsNotice("nativeNoLyrics")
			} else {
				a.model.clearLyrics(lyrics.Text)
				a.model.LyricLines = lyrics.Lines
				a.model.LyricsSource = lyrics.Source
				a.model.LyricsAvailable = true
			}
		})
	}()
}
func (a *desktop) playQueue(i int) {
	if i < 0 || i >= len(a.model.Queue) {
		return
	}
	a.queueIndex = i
	a.startTrack(a.model.Queue[i])
}
func (a *desktop) next() {
	if len(a.model.Queue) == 0 {
		return
	}
	i := a.queueIndex + 1
	if i >= len(a.model.Queue) {
		if a.model.Repeat == 1 {
			i = 0
		} else {
			return
		}
	}
	a.playQueue(i)
}

func playableItems(items []catalog.Item) []catalog.Item {
	out := make([]catalog.Item, 0, len(items))
	for _, it := range items {
		if it.ID != "" {
			out = append(out, it)
		}
	}
	return out
}
func (a *desktop) appendQueue(it catalog.Item) {
	if it.ID == "" {
		return
	}
	if a.model.Shuffle {
		a.queueOriginalOrder = append(a.queueOriginalOrder, len(a.model.Queue))
	}
	a.model.Queue = append(a.model.Queue, it)
	a.queueGeneration++
	a.prepareNext()
	a.invalidate()
}

// removeFromQueue takes the songs with ids out of the queue, every time they
// appear, but the playing one stays where it plays.
func (a *desktop) removeFromQueue(ids []string) {
	gone := make(map[string]bool, len(ids))
	for _, id := range ids {
		gone[id] = true
	}
	kept := make([]catalog.Item, 0, len(a.model.Queue))
	rows := make([]int, len(a.queueOriginalOrder))
	index := -1
	for i, it := range a.model.Queue {
		if i == a.queueIndex {
			index = len(kept)
		} else if gone[it.ID] {
			continue
		}
		if len(rows) > 0 {
			rows[i] = len(kept) + 1 // zero marks a removed row
		}
		kept = append(kept, it)
	}
	if len(kept) == len(a.model.Queue) {
		return
	}
	order := a.queueOriginalOrder[:0]
	for _, row := range a.queueOriginalOrder {
		if rows[row] != 0 {
			order = append(order, rows[row]-1)
		}
	}
	a.model.Queue, a.queueIndex, a.queueOriginalOrder = kept, index, order
	a.queueGeneration++
	a.prepareNext()
	a.invalidate()
}

// The queue is already in its current shuffle order. Repeat-one reuses the
// current track via Seek, so it does not reserve a second media stream.
func nextPreparedTrack(queue []catalog.Item, index, repeat int) catalog.Item {
	if repeat == 2 || index < 0 || index >= len(queue) || len(queue) == 0 {
		return catalog.Item{}
	}
	next := index + 1
	if next == len(queue) {
		if repeat != 1 {
			return catalog.Item{}
		}
		next = 0
	}
	return queue[next]
}

func (a *desktop) setAudioQuality(quality audioquality.Quality) {
	if !quality.Valid() || quality == a.model.AudioQuality.Normalize() {
		return
	}
	if err := audioquality.Save(a.audioQualityPath, quality); err != nil {
		a.model.AudioQualityNotice = "nativeAudioQualitySaveError"
	} else {
		a.model.AudioQuality = quality
		a.model.AudioQualityNotice = "nativeAudioQualitySaved"
		if a.player != nil {
			a.player.SetAudioQuality(quality)
			a.prepareNext()
		}
	}
	a.invalidate()
}

func (a *desktop) cancelPreparation() {
	if a.prepareCancel != nil {
		a.prepareCancel()
		a.prepareCancel = nil
	}
	a.preparedID = ""
	a.player.ClearPrepared()
}

func (a *desktop) prepareNext() {
	if a.player == nil {
		return
	}
	id := ""
	if !a.restoredTrack && !a.powerPlaybackSuspended && !a.loadPending && a.model.Current.ID != "" && a.model.PlaybackError == "" {
		id = nextPreparedTrack(a.model.Queue, a.queueIndex, a.model.Repeat).ID
	}
	quality := a.model.AudioQuality.Normalize()
	if id == a.preparedID && (id == "" || quality == a.preparedQuality.Normalize()) {
		return
	}
	a.cancelPreparation()
	a.preparedID, a.preparedQuality = id, quality
	if id == "" {
		return
	}
	ctx, cancel := context.WithCancel(a.ctx)
	a.prepareCancel = cancel
	go func() { _ = a.player.Prepare(ctx, id) }()
}

func (a *desktop) repeat() {
	a.model.Repeat = (a.model.Repeat + 1) % 3
	a.prepareNext()
	a.invalidate()
}
func (a *desktop) previous() {
	position := a.model.Position
	if a.player != nil && !a.restoredTrack && !a.loadPending {
		position = a.player.Snapshot().Position.Seconds()
	}
	if position > 3 {
		a.seek(0)
		return
	}
	if a.queueIndex > 0 {
		a.playQueue(a.queueIndex - 1)
	} else {
		a.seek(0)
	}
}
func (a *desktop) toggle() {
	if a.player == nil {
		return
	}
	if a.model.Current.ID == "" {
		if len(a.model.Queue) > 0 {
			a.playQueue(0)
		}
		return
	}
	if a.restoredTrack || a.player.Snapshot().Error != "" {
		a.retryPlayback()
		return
	}
	if a.player.Snapshot().Playing {
		a.pause()
	} else {
		a.resume()
	}
	a.invalidate()
}

func (a *desktop) retryPlayback() {
	a.startTrackAt(a.model.Current, time.Duration(a.model.Position*float64(time.Second)))
}

func (a *desktop) cancelSeek() {
	if a.seekCancel != nil {
		a.seekCancel()
		a.seekCancel = nil
	}
}

func (a *desktop) cancelResume() {
	if a.resumeCancel != nil {
		a.resumeCancel()
		a.resumeCancel = nil
	}
}

func (a *desktop) pause() {
	a.cancelResume()
	if a.player != nil {
		a.player.Pause()
	}
}

func (a *desktop) resume() {
	if a.player == nil {
		return
	}
	if a.model.Current.ID == "" {
		if len(a.model.Queue) > 0 {
			a.playQueue(0)
		}
		return
	}
	if a.restoredTrack || a.player.Snapshot().Error != "" {
		a.retryPlayback()
		return
	}
	a.cancelResume()
	ctx, cancel := context.WithCancel(a.ctx)
	a.resumeCancel = cancel
	generation := a.playGeneration
	go func() {
		err := a.player.PlayContext(ctx)
		a.post(func() {
			defer cancel()
			if ctx.Err() != nil || generation != a.playGeneration {
				return
			}
			a.resumeCancel = nil
			if errors.Is(err, context.Canceled) {
				return
			} else if err != nil {
				a.playbackFailure(a.player.Snapshot())
			} else {
				a.model.PlaybackError = ""
				recordPlaybackDiagnostic(a.diagnosticPath, "audio", "ready")
				a.endedHandled = false
				a.applyPlaybackState(a.player.Snapshot())
			}
		})
	}()
}

func (a *desktop) loadMore() {
	if a.model.Loading || a.model.Page.Continuation == "" || nativeContinuationExpired(&a.model) {
		return
	}
	previous := a.model.Page
	location := a.currentPageLocation()
	generation := a.pageGeneration
	a.model.Loading = true
	a.model.Error = ""
	a.model.ErrorScope = ""
	ctx, cancel := context.WithTimeout(a.ctx, 45*time.Second)
	a.pageCancel = cancel
	go func() {
		defer cancel()
		started := time.Now()
		page, replace, err := continuePage(ctx, a.catalog, location, previous)
		a.post(func() {
			if generation != a.pageGeneration {
				return
			}
			recordContinuationDiagnostic(a.diagnosticPath, err, time.Since(started))
			a.finishPageContinuation(generation, page, replace, err)
		})
	}()
}

func (a *desktop) finishContinuation(generation uint64, page catalog.Page, err error) {
	a.finishPageContinuation(generation, page, false, err)
}

func (a *desktop) finishPageContinuation(generation uint64, page catalog.Page, replace bool, err error) {
	if generation != a.pageGeneration {
		return
	}
	a.model.Loading = false
	if err != nil {
		a.model.setContinuationFailure(err, a.trArgs)
		return
	}
	if replace {
		a.resetPageArtworkView()
		a.model.Page = page
	} else {
		a.model.Page.Items = append(a.model.Page.Items, page.Items...)
		a.model.Page.Shelves = append(a.model.Page.Shelves, page.Shelves...)
		a.model.Page.Continuation = page.Continuation
	}
	a.reconcileLikedMusic()
	if a.model.Route == "library" && a.model.SignedIn {
		saved := a.model.Page
		a.libraryPage = &saved
		a.model.LibraryItems = append([]catalog.Item(nil), saved.Items...)
		a.saveLibrarySnapshot(saved)
	}
	a.pushHistory(false)
}
func (a *desktop) seek(seconds float64) {
	if a.player == nil || a.model.Current.ID == "" || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return
	}
	a.cancelResume()
	seconds = math.Max(0, math.Min(a.model.Duration, seconds))
	if a.restoredTrack {
		a.model.Position = seconds
		a.publishPausedTrack()
		a.invalidate()
		return
	}
	a.model.PlaybackError = ""
	generation := a.playGeneration
	a.seekGeneration++
	a.cancelSeek()
	ctx, cancel := context.WithCancel(a.ctx)
	a.seekCancel = cancel
	if a.prepareCancel != nil {
		a.prepareCancel()
	}
	a.preparedID = ""
	seekGeneration := a.seekGeneration
	go func() {
		defer cancel()
		err := a.player.SeekContext(ctx, time.Duration(seconds*float64(time.Second)))
		a.post(func() {
			if generation == a.playGeneration && seekGeneration == a.seekGeneration {
				a.seekCancel = nil
				if err != nil && !errors.Is(err, context.Canceled) {
					a.playbackFailure(a.player.Snapshot())
				} else if err == nil {
					a.endedHandled = false
					recordPlaybackDiagnostic(a.diagnosticPath, "audio", "ready")
					a.prepareNext()
					a.applyPlaybackState(a.player.Snapshot())
				}
			}
		})
	}()
}
func (a *desktop) volume(value float64) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return
	}
	value = math.Max(0, math.Min(1, value))
	a.model.Volume = value
	a.model.Muted = value == 0
	if value > 0 {
		a.unmutedVolume = value
	}
	if a.player != nil {
		a.player.SetVolume(value)
	}
	a.invalidate()
}
func (a *desktop) mute() {
	if a.model.Muted || a.model.Volume == 0 {
		a.volume(a.unmutedVolume)
	} else {
		a.volume(0)
	}
}
func (a *desktop) shuffle() {
	// A pending catalog queue still belongs to this track. Apply whichever
	// mode is active when it arrives, unless the queue itself was edited.
	a.model.Shuffle = !a.model.Shuffle
	if a.model.Shuffle {
		a.shuffleUpcoming()
	} else if len(a.queueOriginalOrder) > 0 {
		queue := make([]catalog.Item, len(a.model.Queue))
		index := -1
		for original, row := range a.queueOriginalOrder {
			queue[original] = a.model.Queue[row]
			if row == a.queueIndex {
				index = original
			}
		}
		a.model.Queue, a.queueIndex = queue, index
		a.queueOriginalOrder = nil
	}
	a.prepareNext()
	a.invalidate()
}

// Keep played rows and the current song in place. Record positions instead
// of IDs or item copies so duplicates and later rating edits survive undo.
func (a *desktop) shuffleUpcoming() {
	order := make([]int, len(a.model.Queue))
	for i := range order {
		order[i] = i
	}
	tail := order[min(len(order), a.queueIndex+1):]
	a.queueOriginalOrder = order
	if len(tail) < 2 {
		return
	}
	// Draw again if a shuffle happened to leave every row in place.
	for slices.IsSorted(tail) {
		rand.Shuffle(len(tail), func(i, j int) { tail[i], tail[j] = tail[j], tail[i] })
	}
	queue := make([]catalog.Item, len(order))
	for original, row := range order {
		queue[row] = a.model.Queue[original]
	}
	a.model.Queue = queue
}

func (a *desktop) like() {
	if a.model.Current.ID == "" {
		return
	}
	if !a.model.SignedIn {
		a.signIn()
		return
	}
	track := a.model.Current
	if a.likeCancel != nil {
		a.likeCancel()
	}
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	a.likeCancel = cancel
	accountGeneration := a.accountGeneration
	a.likeGeneration++
	mutationGeneration := a.likeGeneration
	liked := !a.model.Liked
	go func() {
		defer cancel()
		err := a.catalog.Like(ctx, track.ID, liked)
		a.post(func() {
			if accountGeneration != a.accountGeneration || mutationGeneration != a.likeGeneration {
				return
			}
			if err != nil {
				a.setError("nativeAccountError")
				a.model.ErrorScope = ""
			} else {
				a.confirmLike(track, liked)
			}
		})
	}()
}
