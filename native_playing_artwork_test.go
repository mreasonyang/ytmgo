package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"ytmgo/internal/catalog"
)

// Drive the actual desktop view and cache. Hold downloads across renders so a
// transient note or a late cover cannot pass just because the final frame is right.
func TestNowPlayingCoverAcrossSkips(t *testing.T) {
	const cdn = "https://lh3.googleusercontent.com/"
	track := func(id string) catalog.Item {
		return catalog.Item{ID: id, Title: id, Artwork: cdn + id + "=s80"}
	}
	queue := []catalog.Item{track("first"), track("prepared"), track("skipped"), track("latest"), track("failed")}
	colors := map[string]color.RGBA{
		"first": {220, 50, 30, 255}, "prepared": {50, 180, 30, 255},
		"skipped": {50, 30, 180, 255}, "latest": {175, 35, 150, 255}, "preview": {120, 45, 110, 255},
	}
	bodies := map[string][]byte{}
	for id, col := range colors {
		img := image.NewRGBA(image.Rect(0, 0, 1, 1))
		img.SetRGBA(0, 0, col)
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			t.Fatal(err)
		}
		bodies[id] = b.Bytes()
	}

	cache := artworkTestCache(t, nil)
	skippedStarted := make(chan struct{}, 2)
	releaseSkipped, releaseLarge := make(chan struct{}), make(chan struct{})
	cache.client.Transport = artworkTransport(func(req *http.Request) (*http.Response, error) {
		id, size, _ := strings.Cut(req.URL.Path[1:], "=")
		switch id {
		case "skipped":
			skippedStarted <- struct{}{}
			// Simulate a response arriving even after cancellation.
			select {
			case <-releaseSkipped:
			case <-cache.ctx.Done():
			}
		case "latest":
			if size == "w128-h128" {
				id = "preview"
			} else {
				select {
				case <-releaseLarge:
				case <-cache.ctx.Done():
				}
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Cache-Control": {"public, max-age=3600"}}, Body: io.NopCloser(bytes.NewReader(bodies[id]))}, nil
	})
	// A list has already shown a thumbnail of the last playable track.
	requestTestArtwork(cache, queue[3].Artwork, 128)
	cache.workers.Wait()

	m, actions := nativeViewFixture()
	m.Current, m.Queue, m.Page = queue[0], queue, catalog.Page{}
	m.Panel, m.PanelTab = true, "lyrics"
	app := &desktop{art: cache, model: *m, preparedID: queue[1].ID}
	playerEdge := 0
	tt := ui.NewTester(func(c *ui.Context) {
		frame := artworkFrame{cache: cache}
		actions.Artwork = frame.get
		nativeView(c, &app.model, actions)
		playerEdge = frame.playerEdge
		app.prefetchNextCover(&frame)
		frame.submit()
	}, 1440, 940)
	cache.workers.Wait()
	tt.Frame()
	// Sample the cover just above its Cover/Video switch.
	pixel := func() color.RGBA {
		t.Helper()
		switchButton, ok := tt.Find(actions.Tr("nativeArtwork"))
		if !ok {
			t.Fatal("cover switch missing from Now Playing")
		}
		return tt.Image().RGBAAt(int(switchButton.X+switchButton.W/2), int(switchButton.Y)-32)
	}
	assertCover := func(id string) {
		t.Helper()
		if got := pixel(); got != colors[id] {
			t.Fatalf("expected %s on the Now Playing cover; got %v", id, got)
		}
	}
	skip := func(i int) {
		app.queueIndex, app.model.Current, app.preparedID = i, queue[i], ""
		tt.Frame()
	}

	assertCover("first")
	app.art.mu.Lock()
	warmed := app.art.entry(artRequest{url: artworkRequestAt(queue[1].Artwork, playerEdge), edge: playerEdge})
	ready := warmed != nil && warmed.bitmap != nil
	app.art.mu.Unlock()
	if !ready {
		t.Fatal("next album cover wasn't ready before the track changed")
	}
	skip(1)
	assertCover("prepared")
	skip(2)
	select {
	case <-skippedStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("cold cover request didn't start")
	}
	assertCover("prepared")
	skip(3)
	assertCover("preview")
	close(releaseLarge)
	close(releaseSkipped)
	cache.workers.Wait()
	tt.Frame()
	assertCover("latest")

	skip(4)
	cache.workers.Wait()
	tt.Frame()
	missing := pixel()
	for _, col := range colors {
		if missing == col {
			t.Fatal("failed cover left another track's artwork on screen")
		}
	}
	skip(0)
	assertCover("first")
	app.model.Current.Artwork = ""
	tt.Frame()
	if pixel() != missing {
		t.Fatal("track without artwork did not return to the placeholder")
	}
}

func TestNativeArtworkRevocationDropsCurrentAndExitingSurfaces(t *testing.T) {
	const raw = "https://lh3.googleusercontent.com/same-url=s128"
	red := color.RGBA{247, 17, 54, 255}
	local := ui.NewBitmap(tintFill(64, 64, func(int, int) color.RGBA { return red }))
	p := palette(true)
	type surface func(*ui.Context, *UIModel, ViewActions)
	for _, test := range []struct {
		name string
		draw surface
	}{
		{"crossfade", func(c *ui.Context, m *UIModel, a ViewActions) {
			nativePlayerArtwork(c, m.Current.Artwork, 128, 8, a, p)
		}},
		{"immersive blur", func(c *ui.Context, m *UIModel, a ViewActions) {
			m.Immersive = true
			nativeBackdrop(c, m, a, p)
		}},
		{"page wash", func(c *ui.Context, m *UIModel, a ViewActions) {
			var scroll *ui.ScrollState
			nativePageWash(c, m, a, p, &scroll)
		}},
		{"player wash", func(c *ui.Context, m *UIModel, a ViewActions) { nativePlayerWash(c, m, a, p) }},
		{"now playing wash", func(c *ui.Context, m *UIModel, a ViewActions) {
			// Isolate the panel wash from the independently tested cover.
			a.Artwork = nil
			nativeNowPlaying(c, m, a, p, 370, false, false).Fill()
		}},
		{"mini player wash", func(c *ui.Context, m *UIModel, a ViewActions) {
			a.Artwork = nil
			nativeMiniPlayer(c, m, a, p)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			m, a := nativeViewFixture()
			m.instantMotion, m.Playing, m.VideoAvailable = false, false, false
			m.Route = "browse:local-artwork"
			m.Page = catalog.Page{Artwork: raw}
			m.Current.Artwork = raw
			m.Queue = nil
			available, exiting := true, false
			playing := local
			a.Artwork = func(src string, _ int, _ artworkPriority) ui.ImageSource {
				if available && src == raw {
					return playing
				}
				return nil
			}
			a.ArtworkTint = func(src string) (ui.Color, bool) { return ui.RGB(red.R, red.G, red.B), available && src == raw }
			var tt *ui.Tester
			redPixels := func() int {
				frame := tt.Image()
				width := frame.Bounds().Dx()
				count := 0
				for y := 0; y < frame.Bounds().Dy(); y++ {
					for x := 0; x < width; x++ {
						switch test.name {
						case "now playing wash", "mini player wash":
							// Sample the wash at the edges, outside text and controls.
							// Windows subpixel glyphs can contain red on a neutral wash.
							if x >= 12 && x < width-12 {
								continue
							}
						}
						c := frame.RGBAAt(x, y)
						if int(c.R) > int(c.G)+8 && int(c.R) > int(c.B)+6 {
							count++
						}
					}
				}
				return count
			}
			paintedRevision := uint64(0)
			tt = ui.NewTester(func(c *ui.Context) {
				if paintedRevision != 0 && redPixels() != 0 {
					t.Fatal("revoked artwork remained in an intermediate presentation")
				}
				frame := a
				frame.artworkState = frame.artworkWindow(c)
				c.Root().DrawOver(func(*ui.Painter, ui.Rect) { paintedRevision = frame.artworkRevision })
				ui.Column(c).Fill().Background(p.surface).Children(func() {
					// Keep one live surface and leave another as a parent exit
					// copy, whose callbacks predate the source revocation.
					ui.Column(c.Key("live")).Height(260).Shrink(0).Clip().Children(func() { test.draw(c, m, frame) })
					if !exiting {
						ui.Column(c.Key("leaving")).Height(260).Shrink(0).Clip().Transition(nativeFadeLong).Children(func() { test.draw(c, m, frame) })
					}
				})
			}, 370, 520)
			full := redPixels()
			if full < 100 {
				t.Fatalf("fixture never showed local artwork: %d pixels", full)
			}
			exiting = true
			tt.Frame()
			if test.name == "crossfade" {
				// A higher rendition of the same local source arrives while
				// the old parent is still exiting. Both can still be drawn.
				playing = ui.NewBitmap(tintFill(128, 128, func(int, int) color.RGBA { return red }))
				tt.Frame()
			}
			tt.Advance(tokenMotionFast / 3)
			if got := redPixels(); got <= full/2 {
				t.Fatalf("exiting parent's old artwork was not visible before revocation: %d of %d pixels", got, full)
			}
			available = false
			a.artworkRevision++
			tt.Frame()
			if got := redPixels(); got != 0 || paintedRevision != a.artworkRevision {
				t.Fatalf("local artwork remained on the revocation frame: %d pixels", got)
			}
		})
	}
}

func TestNativeArtworkRevocationKeepsScrollAndFocus(t *testing.T) {
	m, a := nativeViewFixture()
	m.Playing = false
	shelf := m.Page.Items
	m.Route = "browse:art-test"
	m.Page = catalog.Page{Artwork: m.Current.Artwork}
	for range 12 {
		m.Page.Items = append(m.Page.Items, shelf...)
	}
	tt := ui.NewTester(func(c *ui.Context) { nativeView(c, m, a) }, 1440, 900)
	scroll := rect(t, tt, a.Tr("shellContent"))
	tt.Scroll(scroll.X+scroll.W/2, scroll.Y+scroll.H/2, 0, 320)
	if m.pageScroll == nil || m.pageScroll.Y <= 0 {
		t.Fatal("fixture did not scroll")
	}
	before := m.pageScroll.Y
	volume := a.Tr("shellVolume")
	if err := tt.Click(volume); err != nil || !tt.Focused(volume) {
		t.Fatalf("fixture did not focus the player's volume control: %v", err)
	}
	value := m.Volume
	a.artworkRevision++
	a.Artwork = nil
	a.ArtworkTint = nil
	tt.Frame()
	if m.pageScroll.Y != before || !tt.Focused(volume) || m.Volume != value {
		t.Fatalf("revocation disturbed scroll or volume: y=%g want %g focused=%v volume=%g want %g", m.pageScroll.Y, before, tt.Focused(volume), m.Volume, value)
	}
}

func TestNativeArtworkFirstFrameAfterDownloadRemoval(t *testing.T) {
	local, remote := color.RGBA{225, 33, 50, 255}, color.RGBA{50, 110, 235, 255}
	library, _ := artworkSourceLibrary(t, map[string][]byte{artworkSourceID: artworkSourcePNG(t, 32, local)})
	completeArtworkSource(t, library, artworkSourceID, artworkSourceURL)
	cache := artworkTestCache(t, nil)
	cache.downloadCovers = library
	body := artworkSourcePNG(t, 64, remote)
	allowRemote := make(chan struct{})
	cache.client.Transport = artworkTransport(func(r *http.Request) (*http.Response, error) {
		select {
		case <-allowRemote:
			return artworkHTTPResponse(body, http.Header{"Cache-Control": {"public, max-age=3600"}}), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	tt := ui.NewTester(func(c *ui.Context) {
		frame := cache.beginFrame()
		a := ViewActions{Artwork: frame.get, artworkRevision: frame.covers.Revocation()}
		nativePlayerArtwork(c, artworkSourceURL, 120, 12, a, palette(true))
		if frame.submit() {
			c.Invalidate()
		}
	}, 120, 120)
	cache.workers.Wait()
	tt.Advance(tokenMotionBase + time.Second)
	tt.Frame()
	tt.Advance(tokenMotionBase)
	pixel := func() color.RGBA { return tt.Image().RGBAAt(60, 60) }
	if got := pixel(); got != local {
		t.Fatalf("fixture did not draw the downloaded cover: %v", got)
	}
	if err := library.Remove(artworkSourceID); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if got := pixel(); got == local || got == remote || tt.FramePending() {
		t.Fatalf("removed source survived or started a player transition before an HTTP response: %v", got)
	}
	close(allowRemote)
	cache.workers.Wait()
	tt.Frame()
	tt.Advance(tokenMotionBase + time.Second)
	if got := pixel(); got != remote {
		t.Fatalf("same URL did not draw its HTTP cover after removal: %v", got)
	}
}

func TestNativePlayerArtworkStillCrossfadesWhenTrackChanges(t *testing.T) {
	from, to := color.RGBA{215, 33, 60, 255}, color.RGBA{35, 73, 205, 255}
	images := map[string]ui.ImageSource{
		"first": ui.NewBitmap(tintFill(64, 64, func(int, int) color.RGBA { return from })),
		"next":  ui.NewBitmap(tintFill(64, 64, func(int, int) color.RGBA { return to })),
	}
	a := ViewActions{Artwork: func(src string, _ int, _ artworkPriority) ui.ImageSource { return images[src] }}
	src := "first"
	tt := ui.NewTester(func(c *ui.Context) {
		nativePlayerArtwork(c, src, 100, 8, a, palette(true))
	}, 100, 100)
	pixel := func() color.RGBA { return tt.Image().RGBAAt(50, 50) }
	if got := pixel(); got != from {
		t.Fatalf("first cover = %v, want %v", got, from)
	}
	src = "next"
	tt.Frame()
	if got := pixel(); got != from {
		t.Fatalf("first transition frame discarded the outgoing cover: %v", got)
	}
	tt.Advance(tokenMotionBase / 2)
	if got := pixel(); got.R <= to.R || got.R >= from.R || got.B <= from.B || got.B >= to.B {
		t.Fatalf("halfway through the crossfade, got %v", got)
	}
	tt.Advance(tokenMotionBase)
	if got := pixel(); got != to {
		t.Fatalf("finished cover = %v, want %v", got, to)
	}
}

func artworkPlayerDesktop(c *artworkCache, item catalog.Item, panel bool) *desktop {
	m, _ := nativeViewFixture()
	m.Route, m.Query, m.Page = "search", "fixture", catalog.Page{Title: "Offline"}
	m.Current, m.Queue, m.LibraryItems, m.Playing = item, nil, nil, false
	m.Panel, m.PanelTab, m.instantMotion = panel, "lyrics", true
	return &desktop{ctx: c.ctx, art: c, model: *m, artworkScale: 2, windowVisible: true}
}

func artworkPlayerPixels(t *testing.T, tt *ui.Tester, app *desktop) (bar, panel color.RGBA) {
	t.Helper()
	control := "shellOpenNowPlaying"
	if app.model.Panel {
		control = "shellCloseNowPlaying"
	}
	r, ok := tt.Find(app.tr(control))
	if !ok {
		t.Fatal("playing track button missing")
	}
	bar = tt.Image().RGBAAt(int(r.X+32), int(r.Y+r.H/2))
	if app.model.Panel {
		r, ok := tt.Find(app.tr("nativeArtwork"))
		if !ok {
			t.Fatal("cover/video switch missing")
		}
		panel = tt.Image().RGBAAt(int(r.X+r.W/2), int(r.Y)-32)
	}
	return
}

func TestArtworkPausedPrefetchWaitsForPoolCapacity(t *testing.T) {
	for _, promote := range []bool{false, true} {
		t.Run(map[bool]string{false: "space-released", true: "becomes-visible"}[promote], func(t *testing.T) {
			ink := color.RGBA{220, 50, 30, 255}
			currentBody := artworkPreviewFixture(t, 768, 128<<10, ink)
			nextBody := artworkPreviewFixture(t, 768, 0, ink)
			c := artworkTestCache(t, nil)
			const origin = "https://lh3.googleusercontent.com/"
			current := catalog.Item{ID: "current", Title: "Current", Artwork: origin + "current=s80"}
			next := catalog.Item{ID: "next", Title: "Next", Artwork: origin + "next=s80"}
			spare := catalog.Item{ID: current.ID, Title: current.Title, Artwork: origin + "spare=s80"}
			key := artRequest{url: artworkRequestAt(next.Artwork, 768), edge: 768}
			wake := make(chan struct{}, 1)
			c.redraw = func() {
				select {
				case wake <- struct{}{}:
				default:
				}
			}
			var attempts atomic.Int32
			c.client.Transport = artworkTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == key.url {
					attempts.Add(1)
				}
				body := nextBody
				if strings.HasPrefix(req.URL.Path, "/current=") {
					body = currentBody
				}
				return artworkHTTPResponse(body, http.Header{"Cache-Control": {"public, max-age=3600"}}), nil
			})
			// The alternate current cover is already in the browse pool.
			sourceArtworkFrame(c, spare.Artwork, 768, artPrimary)
			c.workers.Wait()
			app := artworkPlayerDesktop(c, current, true)
			app.model.Queue = []catalog.Item{current, next}
			tt := ui.NewTester(app.view, 1440, 940)
			for range 3 {
				c.workers.Wait()
				tt.Frame()
			}
			c.workers.Wait()
			pinned := artRequest{url: artworkRequestAt(current.Artwork, 768), edge: 768}
			cost := artworkPixelCost(768, 768)
			c.player.budget = cost + (32 << 10)
			entry := c.player.entries[pinned]
			if entry == nil || entry.bitmap == nil || !c.visible[pinned] ||
				entry.bytes <= 32<<10 || c.player.bytes >= c.player.budget {
				t.Fatal("fixture did not pin just enough bytes to block the next 768px cover")
			}
			// Supply the prepared audio ID offline. The desktop view selects and
			// schedules the next cover using its ordinary prepared-track path.
			app.preparedID = next.ID
			select {
			case <-wake:
			default:
			}
			tt.Frame()
			var wakes int
			for range 6 {
				c.workers.Wait()
				select {
				case <-wake:
					wakes++
					tt.Frame()
				default:
				}
			}
			c.workers.Wait()
			if wakes > 1 || attempts.Load() > 1 || !c.retryAt.IsZero() {
				t.Errorf("paused prefetch kept waking the desktop: %d wakes, %d attempts, retry timer armed: %t", wakes, attempts.Load(), !c.retryAt.IsZero())
			}
			if e := c.entry(key); e != nil && e.bitmap != nil {
				t.Fatal("target was admitted under pressure")
			}
			if promote {
				// Retire the pinned display before promoting the same request.
				app.model.Current.Artwork = ""
				tt.Frame()
				app.queueIndex = 1
				app.model.Current = next
			} else {
				app.model.Current = spare
			}
			for range 3 {
				tt.Frame()
				c.workers.Wait()
			}
			if e := c.entry(key); e == nil || e.bitmap == nil {
				t.Fatal("the next cover did not recover when it could fit")
			}
			assertArtworkAccounting(t, c)
		})
	}
}

func TestArtworkPlayerUpdatesVisibleBucketsOnNewHTTPBody(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		sameURL   bool
	}{
		{"same-url", "https://i.ytimg.com/vi/updated/hqdefault.jpg", true},
		{"separate-size-urls", "https://lh3.googleusercontent.com/updated=s80", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const small, large = 128, 768
			red, blue := color.RGBA{222, 30, 20, 255}, color.RGBA{24, 56, 223, 255}
			oldBody, newBody := artworkPreviewFixture(t, small, 0, red), artworkPreviewFixture(t, large, 0, blue)
			c := artworkTestCache(t, nil)
			c.disk = &artworkDisk{dir: t.TempDir()}
			var gets atomic.Int32
			c.client.Transport = artworkTransport(func(r *http.Request) (*http.Response, error) {
				n := gets.Add(1)
				if n == 1 {
					control := "public, max-age=3600"
					if tc.sameURL {
						control = "public, max-age=1"
					}
					return artworkHTTPResponse(oldBody, http.Header{"Cache-Control": {control}, "Etag": {`"red"`}}), nil
				}
				if got := r.Header.Get("If-None-Match"); (got == `"red"`) != tc.sameURL {
					t.Errorf("request %s sent validator %q", r.URL, got)
				}
				return artworkHTTPResponse(newBody, http.Header{"Cache-Control": {"public, max-age=3600"}, "Etag": {`"blue"`}}), nil
			})
			app := artworkPlayerDesktop(c, catalog.Item{ID: "updated", Title: "Updated", Artwork: tc.raw}, false)
			tt := ui.NewTester(app.view, 1440, 940)
			c.workers.Wait()
			tt.Frame()
			oldTint, ok := c.tint(tc.raw)
			if before, _ := artworkPlayerPixels(t, tt, app); before != red || gets.Load() != 1 || !ok {
				t.Fatalf("continuously displayed cover before revalidation = %v, requests = %d, tint present = %t", before, gets.Load(), ok)
			}
			if tc.sameURL {
				old := c.entry(artRequest{url: tc.raw, edge: small})
				if old == nil || old.freshUntil.IsZero() {
					t.Fatal("initial 200 did not set a freshness deadline")
				}
				time.Sleep(time.Until(old.freshUntil.Add(10 * time.Millisecond)))
				tt.Frame()
				c.workers.Wait()
				if bar, _ := artworkPlayerPixels(t, tt, app); bar != red || gets.Load() != 1 {
					t.Fatalf("expiry alone changed the displayed cover: bar %v, requests %d", bar, gets.Load())
				}
			}

			app.model.Panel = true
			for range 3 {
				tt.Frame()
				c.workers.Wait()
			}
			gotBar, gotPanel := artworkPlayerPixels(t, tt, app)
			wantBar, wantTint := red, oldTint
			if tc.sameURL {
				newest := c.entry(artRequest{url: tc.raw, edge: large})
				if newest == nil || newest.bitmap == nil || newest.tint == oldTint {
					t.Fatal("updated 200 did not publish the new formal cover and tint")
				}
				wantBar, wantTint = blue, newest.tint
			}
			if !artworkTestColorNear(gotBar, wantBar) || !artworkTestColorNear(gotPanel, blue) || gets.Load() != 2 {
				t.Errorf("display after new 200: bar %v (want %v), panel %v (want %v), requests %d", gotBar, wantBar, gotPanel, blue, gets.Load())
			}
			peek := c.peek(tc.raw, small)
			if peek == nil {
				t.Error("peek lost the formal cover")
			} else if got := artworkTestRaster(peek, 16, 16).RGBAAt(8, 8); !artworkTestColorNear(got, wantBar) {
				t.Errorf("peek selected %v, want %v", got, wantBar)
			}
			if tint, ok := c.tint(tc.raw); !ok || tint != wantTint {
				t.Errorf("tint after new 200 = %v (present %t), want %v", tint, ok, wantTint)
			}
		})
	}
}

func TestArtworkPlayerUsesPaintedPreviewInSmallBar(t *testing.T) {
	for _, panel := range []bool{false, true} {
		t.Run(map[bool]string{false: "bar-only", true: "with-panel"}[panel], func(t *testing.T) {
			const cdn = "https://lh3.googleusercontent.com/"
			prior := catalog.Item{ID: "prior", Title: "Prior", Artwork: cdn + "prior=s80"}
			selected := catalog.Item{ID: "selected", Title: "Selected", Artwork: cdn + "selected=s80"}
			red, blue := color.RGBA{215, 46, 20, 255}, color.RGBA{30, 61, 219, 255}
			oldBody, newBody := artworkPreviewFixture(t, 384, 0, red), artworkPreviewFixture(t, 384, 0, blue)
			c := artworkTestCache(t, nil)
			started, release := make(chan string, 3), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var blocking atomic.Bool
			c.client.Transport = artworkTransport(func(r *http.Request) (*http.Response, error) {
				body := oldBody
				if strings.HasPrefix(r.URL.Path, "/selected=") {
					body = newBody
					if blocking.Load() {
						started <- r.URL.String()
						select {
						case <-r.Context().Done():
							return nil, r.Context().Err()
						case <-release:
						}
					}
				}
				return artworkHTTPResponse(body, http.Header{"Cache-Control": {"public, max-age=3600"}}), nil
			})
			sourceArtworkFrame(c, selected.Artwork, 384, artPrimary)
			c.workers.Wait()
			sourceArtworkFrame(c, selected.Artwork, 384, artPrimary)
			artworkPreviewEvict(t, c, artRequest{url: artworkRequestAt(selected.Artwork, 384), edge: 384})
			requireArtworkSourceWidth(t, c.peek(selected.Artwork, 128), 48)

			app := artworkPlayerDesktop(c, prior, panel)
			tt := ui.NewTester(app.view, 1440, 940)
			c.workers.Wait()
			tt.Frame()
			if bar, big := artworkPlayerPixels(t, tt, app); !artworkTestColorNear(bar, red) || panel && !artworkTestColorNear(big, red) {
				t.Fatalf("prior cover missing: bar %v, panel %v", bar, big)
			}
			blocking.Store(true)
			app.model.Current = selected
			tt.Frame()
			select {
			case got := <-started:
				if !panel && got != artworkRequestAt(selected.Artwork, 128) {
					t.Errorf("bar requested %s, want its formal cover", got)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("formal cover was not requested while the preview was available")
			}
			if bar, big := artworkPlayerPixels(t, tt, app); !artworkTestColorNear(bar, blue) || panel && !artworkTestColorNear(big, red) {
				t.Errorf("while formal cover is pending: bar %v (want %v), panel %v (want prior %v when open)", bar, blue, big, red)
			}
			unblock()
			c.workers.Wait()
			tt.Frame()
			if bar, big := artworkPlayerPixels(t, tt, app); !artworkTestColorNear(bar, blue) || panel && !artworkTestColorNear(big, blue) {
				t.Errorf("formal cover did not replace fallback: bar %v, panel %v", bar, big)
			}
		})
	}
}

func TestArtworkPlayerCrossfadeReleasesOutgoingSoftwarePixels(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(map[bool]string{false: "warm-skip", true: "outgoing-bitmap-from-another-url"}[fallback], func(t *testing.T) {
			const from, to = "https://i.ytimg.com/fade-from", "https://i.ytimg.com/fade-to"
			red, blue := color.RGBA{215, 33, 60, 255}, color.RGBA{35, 73, 205, 255}
			first, second := artworkPreviewFixture(t, 384, 0, red), artworkPreviewFixture(t, 384, 0, blue)
			c := artworkTestCache(t, nil)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			if !fallback {
				unblock()
			}
			c.client.Transport = artworkTransport(func(r *http.Request) (*http.Response, error) {
				body := first
				if r.URL.String() == to {
					select {
					case <-r.Context().Done():
						return nil, r.Context().Err()
					case <-release:
					}
					body = second
				}
				return artworkHTTPResponse(body, http.Header{"Cache-Control": {"public, max-age=3600"}}), nil
			})
			if !fallback {
				sourceArtworkFrame(c, to, 384, artPlayer)
				c.workers.Wait()
			}
			src := from
			app := &desktop{art: c}
			tt := ui.NewTester(func(ctx *ui.Context) {
				f := c.beginFrame()
				nativePlayerArtwork(ctx, src, 300, 0, app.actions(&f), palette(true))
				if f.submit() {
					ctx.Invalidate()
				}
			}, 300, 300)
			c.workers.Wait()
			tt.Frame()
			tt.Advance(time.Second)
			pixel := func() color.RGBA { return tt.Image().RGBAAt(150, 150) }
			key := artRequest{url: from, edge: 384}
			old := c.entry(key)
			if old == nil || old.bitmap == nil || pixel() != red {
				t.Fatal("outgoing software cover was not shown")
			}

			src = to
			tt.Frame()
			if fallback {
				if pixel() != red {
					t.Fatal("cold skip did not initially show the prior bitmap under the new URL")
				}
				unblock()
				c.workers.Wait()
				tt.Frame()
			}
			tt.Advance(tokenMotionBase / 2)
			if mid := pixel(); mid.R <= blue.R || mid.R >= red.R {
				t.Errorf("software crossfade midpoint = %v", mid)
			}
			tt.Advance(time.Second)
			tt.Frame()
			if got := pixel(); got != blue {
				t.Errorf("settled cover = %v, want %v", got, blue)
			}
			if got := artworkTestPixelBytes(old.bitmap); got != 0 || old.pixelBytes != 0 {
				t.Errorf("settled fade retained old CPU pixels: resident %d, charged %d", got, old.pixelBytes)
			}
			assertArtworkAccounting(t, c)
		})
	}
}
