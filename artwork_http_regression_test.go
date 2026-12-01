package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bartventer/httpcache"
	"github.com/bartventer/httpcache/store"
	"github.com/bartventer/httpcache/store/driver"
	"github.com/egoist/mygo/ui"
)

var registerLegacyArtworkTestStore = sync.OnceFunc(func() {
	store.Register("ytmgo-artwork-legacy-test", driver.DriverFunc(func(u *url.URL) (driver.Conn, error) {
		return &artworkDisk{dir: u.Query().Get("directory")}, nil
	}))
})

// Use the original httpcache wire format directly, so the read path gets an
// on-disk fixture produced without the current artwork HTTP admission policy.
func seedLegacyArtworkHTTP(t *testing.T, dir, raw, language string, body []byte, headers http.Header) {
	t.Helper()
	registerLegacyArtworkTestStore()
	dsn := (&url.URL{Scheme: "ytmgo-artwork-legacy-test", Host: "cache", RawQuery: url.Values{"directory": {dir}}.Encode()}).String()
	client := &http.Client{Transport: httpcache.NewTransport(dsn, httpcache.WithUpstream(artworkTransport(func(*http.Request) (*http.Response, error) {
		return artworkHTTPResponse(body, headers.Clone()), nil
	})))}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cache-Control", "no-cache")
	if language != "" {
		req.Header.Set("Accept-Language", language)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&artworkDisk{dir: dir}).Get(raw); err != nil {
		t.Fatalf("legacy response was not written: %v", err)
	}
}

func artworkRegressionCache(t *testing.T, dir string, upstream http.RoundTripper) *artworkCache {
	t.Helper()
	c := artworkTestCache(t, nil)
	c.disk = &artworkDisk{dir: dir}
	c.client.Transport = upstream
	return c
}

func artworkRegressionOffline(r *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected origin request: %s", r.URL)
}

func artworkStoredHeaders(t *testing.T, disk *artworkDisk, raw string) http.Header {
	t.Helper()
	index, err := disk.Get(raw)
	if errors.Is(err, driver.ErrNotExist) {
		return nil
	}
	var refs []artworkRef
	if err != nil || json.Unmarshal(index, &refs) != nil || len(refs) != 1 {
		t.Fatalf("missing single stored response for %s: %v", raw, err)
	}
	data, err := disk.Get(refs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	_, wire, ok := bytes.Cut(data, []byte{'\n'})
	if !ok {
		return nil
	}
	res, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(wire)), nil)
	if err != nil {
		return nil
	}
	res.Body.Close()
	return res.Header
}

func TestArtworkHTTPCorruptRedirectRecoversAfterReopen(t *testing.T) {
	const raw, target = "https://i.ytimg.com/corrupt-redirect", "https://i.ytimg.com/corrupt-target"
	dir := t.TempDir()
	full := artworkTestPNG(t, 64, 48)
	bad := full[:len(full)/2]
	if _, _, err := image.DecodeConfig(bytes.NewReader(bad)); err != nil {
		t.Fatalf("damaged PNG must pass header validation: %v", err)
	}
	if _, _, err := image.Decode(bytes.NewReader(bad)); err == nil {
		t.Fatal("damaged PNG must fail pixel decoding")
	}

	var healthy atomic.Bool
	var hits atomic.Int32
	first := artworkRegressionCache(t, dir, nil)
	artworkLoopback(t, first, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/corrupt-redirect":
			http.Redirect(w, r, target, http.StatusFound)
		case "/corrupt-target":
			hits.Add(1)
			w.Header().Set("Cache-Control", "public, max-age=3600")
			w.Header().Set("Content-Type", "image/png")
			body, etag := bad, `"bad"`
			if healthy.Load() {
				body, etag = full, `"good"`
			}
			w.Header().Set("Etag", etag)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	})
	loopback := first.client.Transport
	upstream := artworkTransport(func(req *http.Request) (*http.Response, error) {
		res, err := loopback.RoundTrip(req)
		if res != nil {
			// The loopback connection serves the logical CDN request.
			res.Request = req
		}
		return res, err
	})
	first.client.Transport = upstream
	sourceArtworkFrame(first, raw, 384, artPrimary)
	first.workers.Wait()
	if e := first.entry(artRequest{url: raw, edge: 384}); e != nil && e.bitmap != nil {
		t.Fatal("displayed a response with damaged pixels")
	}
	if hits.Load() == 0 {
		t.Fatal("redirect target did not receive the fixture request")
	}

	healthy.Store(true)
	before := hits.Load()
	second := loadHTTPArtwork(t, dir, raw, upstream)
	requireArtworkSourceWidth(t, sourceArtworkFrame(second, raw, 384, artPrimary), 64)
	if hits.Load() <= before {
		t.Error("reopened cache did not refetch the damaged target")
	}
	third := loadHTTPArtwork(t, dir, target, artworkRegressionOffline)
	requireArtworkSourceWidth(t, sourceArtworkFrame(third, target, 384, artPrimary), 64)
}

func checkArtworkHTTPVariant(t *testing.T, dir, raw, language string, want []byte) {
	t.Helper()
	c := artworkRegressionCache(t, dir, artworkTransport(artworkRegressionOffline))
	client := c.artworkHTTPClient(artDemand{artRequest: artRequest{url: raw}})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	if language != "" {
		req.Header.Set("Accept-Language", language)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Errorf("cached %q representation unavailable: %v", language, err)
		return
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("invalid %q representation: got %d bytes, want %d, read error %v", language, len(got), len(want), err)
	}
}

var artworkBlockingFormatID atomic.Uint64

func TestArtworkHTTPCorruptVariantPreservesOtherRepresentations(t *testing.T) {
	const raw = "https://i.ytimg.com/corrupt-variant"
	good, sibling := artworkTestPNG(t, 64, 48), artworkTestPNG(t, 48, 32)
	for _, mode := range []string{"ordinary-refetch", "concurrent-replacement"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			headers := http.Header{"Cache-Control": {"public, max-age=3600"}, "Vary": {"Accept-Language"}, "Etag": {`"bad"`}}
			seedLegacyArtworkHTTP(t, dir, raw, "ja", sibling, headers)
			bad := good[:len(good)/2]
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			if mode == "concurrent-replacement" {
				// Pause full decoding after reading the old stored representation,
				// so an independent writer can replace that exact variant first.
				signal := sync.OnceFunc(func() { close(started) })
				magic := fmt.Sprintf("ytmgo-test-blocked-image-%d;", artworkBlockingFormatID.Add(1))
				image.RegisterFormat("ytmgo-test-blocked-image", magic, func(io.Reader) (image.Image, error) {
					signal()
					<-release
					return nil, errors.New("damaged test pixels")
				}, func(io.Reader) (image.Config, error) {
					return image.Config{Width: 64, Height: 48}, nil
				})
				bad = []byte(magic)
			}
			seedLegacyArtworkHTTP(t, dir, raw, "", bad, headers)
			checkArtworkHTTPVariant(t, dir, raw, "ja", sibling)
			headers.Set("Etag", `"good"`)
			upstream := artworkTransport(artworkRegressionOffline)
			if mode == "ordinary-refetch" {
				upstream = func(*http.Request) (*http.Response, error) {
					return artworkHTTPResponse(good, headers.Clone()), nil
				}
			}
			c := artworkRegressionCache(t, dir, upstream)
			sourceArtworkFrame(c, raw, 384, artPrimary)
			if mode == "concurrent-replacement" {
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("did not begin decoding the old variant")
				}
				seedLegacyArtworkHTTP(t, dir, raw, "", good, headers)
				unblock()
			}
			c.workers.Wait()
			if mode == "ordinary-refetch" {
				requireArtworkSourceWidth(t, sourceArtworkFrame(c, raw, 384, artPrimary), 64)
			}
			checkArtworkHTTPVariant(t, dir, raw, "ja", sibling)
			reopened := loadHTTPArtwork(t, dir, raw, artworkRegressionOffline)
			requireArtworkSourceWidth(t, sourceArtworkFrame(reopened, raw, 384, artPrimary), 64)
		})
	}
}

func TestArtworkHTTPSWRRefreshesCoverAndPersistsFreshness(t *testing.T) {
	const raw = "https://i.ytimg.com/swr-refresh"
	old, replacement := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 96, 72)
	for _, legacy := range []bool{false, true} {
		for _, status := range []int{http.StatusOK, http.StatusNotModified} {
			t.Run(fmt.Sprintf("legacy=%t/status=%d", legacy, status), func(t *testing.T) {
				dir := t.TempDir()
				h := http.Header{
					"Cache-Control": {"public, max-age=10, stale-while-revalidate=120"},
					"Date":          {time.Now().Add(-20 * time.Second).UTC().Format(http.TimeFormat)},
					"Age":           {"20"},
					"Etag":          {`"v1"`},
				}
				if legacy {
					seedLegacyArtworkHTTP(t, dir, raw, "", old, h)
				} else {
					loadHTTPArtwork(t, dir, raw, func(*http.Request) (*http.Response, error) {
						return artworkHTTPResponse(old, h.Clone()), nil
					})
				}

				fresh := http.Header{"Cache-Control": {"public, max-age=15"}, "Etag": {`"v1"`}}
				if status == http.StatusOK {
					fresh.Set("Etag", `"v2"`)
				}
				started, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				var requests atomic.Int32
				c := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
					if requests.Add(1) == 1 {
						close(started)
					}
					if got := req.Header.Get("If-None-Match"); got != `"v1"` {
						t.Errorf("SWR validation sent If-None-Match %q", got)
					}
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case <-release:
					}
					h := fresh.Clone()
					h.Set("Date", time.Now().UTC().Format(http.TimeFormat))
					if status == http.StatusNotModified {
						return &http.Response{StatusCode: status, Header: h, Body: http.NoBody}, nil
					}
					return artworkHTTPResponse(replacement, h), nil
				}))
				sourceArtworkFrame(c, raw, 384, artPrimary)
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("cached stale response was not conditionally revalidated")
				}
				// Keep the origin pending across a further UI frame.
				sourceArtworkFrame(c, raw, 384, artPrimary)
				time.Sleep(25 * time.Millisecond)
				unblock()
				c.workers.Wait()

				deadline := time.Now().Add(time.Second)
				for !strings.Contains(artworkStoredHeaders(t, c.disk, raw).Get("Cache-Control"), "max-age=15") {
					if time.Now().After(deadline) {
						t.Fatalf("slow %d did not persist a new freshness lifetime", status)
					}
					time.Sleep(5 * time.Millisecond)
				}
				width := 48
				if status == http.StatusOK {
					width = 96
				}
				for {
					shown := sourceArtworkFrame(c, raw, 384, artPrimary)
					if bitmap, ok := shown.(*ui.Bitmap); ok {
						if w, _ := bitmap.Size(); w == width {
							break
						}
					}
					if time.Now().After(deadline) {
						requireArtworkSourceWidth(t, shown, width)
					}
					c.workers.Wait()
					time.Sleep(5 * time.Millisecond)
				}
				reopened := loadHTTPArtwork(t, dir, raw, artworkRegressionOffline)
				requireArtworkSourceWidth(t, reopened.peek(raw, 384), width)
				if got := requests.Load(); got != 1 {
					t.Errorf("SWR made %d conditional requests, want 1", got)
				}
			})
		}
	}
}

func TestArtworkHTTPValidationKeepsConcurrentReplacement(t *testing.T) {
	const raw = "https://i.ytimg.com/concurrent-validation"
	old, replacement := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 96, 72)
	for _, status := range []int{http.StatusNotModified, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			dir := t.TempDir()
			h := http.Header{
				"Cache-Control": {"public, max-age=10, stale-if-error=120"},
				"Date":          {time.Now().Add(-20 * time.Second).UTC().Format(http.TimeFormat)},
				"Age":           {"20"},
				"Etag":          {`"old"`},
				"Vary":          {"Accept-Encoding"},
			}
			seedLegacyArtworkHTTP(t, dir, raw, "", old, h)
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var requests atomic.Int32
			slow := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
				if requests.Add(1) != 1 {
					return artworkRegressionOffline(req)
				}
				if got := req.Header.Get("If-None-Match"); got != `"old"` {
					t.Errorf("slow request sent validator %q", got)
				}
				close(started)
				select {
				case <-req.Context().Done():
					return nil, req.Context().Err()
				case <-release:
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Cache-Control": {"public, max-age=1800"}}, Body: http.NoBody}, nil
			}))
			sourceArtworkFrame(slow, raw, 384, artPrimary)
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("old representation was not selected for validation")
			}

			loadHTTPArtwork(t, dir, raw, func(req *http.Request) (*http.Response, error) {
				if got := req.Header.Get("If-None-Match"); got != `"old"` {
					t.Errorf("replacement request sent validator %q", got)
				}
				return artworkHTTPResponse(replacement, http.Header{
					"Cache-Control": {"public, max-age=3600"},
					"Etag":          {`"replacement"`},
					"Vary":          {"Accept-Encoding"},
				}), nil
			})
			unblock()
			slow.workers.Wait()
			if got := artworkStoredHeaders(t, slow.disk, raw); got.Get("Etag") != `"replacement"` || got.Get("Cache-Control") != "public, max-age=3600" {
				t.Errorf("late %d changed the replacement record: %v", status, got)
			}
			requireArtworkSourceWidth(t, sourceArtworkFrame(slow, raw, 384, artPrimary), 96)
		})
	}
}

func TestArtworkHTTPStaleIfErrorOnlyDisplaysEligibleOldCover(t *testing.T) {
	const raw = "https://i.ytimg.com/stale-on-error"
	body := artworkTestPNG(t, 48, 36)
	for _, tc := range []struct {
		name, extra string
		age, status int
		useStale    bool
	}{
		{"within-window", "", 20, http.StatusServiceUnavailable, true},
		{"outside-window", "", 300, http.StatusServiceUnavailable, false},
		{"must-revalidate", ", must-revalidate", 20, http.StatusServiceUnavailable, false},
		{"no-cache", ", no-cache", 20, http.StatusServiceUnavailable, false},
		{"private", ", private", 20, http.StatusServiceUnavailable, false},
		{"no-store", ", no-store", 20, http.StatusServiceUnavailable, false},
		{"withdrawn", "", 20, http.StatusGone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			h := http.Header{
				"Cache-Control": {"public, max-age=10, stale-if-error=120" + tc.extra},
				"Date":          {time.Now().Add(-time.Duration(tc.age) * time.Second).UTC().Format(http.TimeFormat)},
				"Age":           {strconv.Itoa(tc.age)},
				"Etag":          {`"old"`},
			}
			loadHTTPArtwork(t, dir, raw, func(*http.Request) (*http.Response, error) {
				return artworkHTTPResponse(body, h.Clone()), nil
			})
			var requests atomic.Int32
			c := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
				n := requests.Add(1)
				if tc.useStale && req.Header.Get("If-None-Match") != `"old"` {
					t.Error("missing validator for the old public response")
				}
				if tc.useStale && n > 1 {
					return &http.Response{StatusCode: http.StatusNotModified, Header: http.Header{"Cache-Control": {"public, max-age=3600"}}, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Cache-Control": {"no-store"}}, Body: http.NoBody}, nil
			}))
			sourceArtworkFrame(c, raw, 384, artPrimary)
			c.workers.Wait()
			shown := sourceArtworkFrame(c, raw, 384, artPrimary)
			if tc.useStale {
				if shown == nil {
					t.Error("503 inside stale-if-error window did not display the old public cover")
				} else {
					requireArtworkSourceWidth(t, shown, 48)
				}
				if c.peek(raw, 384) != nil {
					t.Error("stale-if-error refreshed reusable pixels or created a preview")
				}
				if h := artworkStoredHeaders(t, c.disk, raw); !strings.Contains(h.Get("Cache-Control"), "stale-if-error=120") {
					t.Error("transient 503 withdrew the public response")
				}
				empty := c.beginFrame()
				empty.submit()
				if sourceArtworkFrame(c, raw, 384, artPrimary) != nil {
					t.Error("stale-if-error retained pixels on a later visit")
				}
				c.workers.Wait()
				if got := requests.Load(); got != 2 {
					t.Errorf("revisit made %d total origin requests, want 2", got)
				}
			} else if shown != nil {
				t.Error("displayed a stale cover disallowed by the HTTP policy or status")
			}
			if tc.status == http.StatusGone {
				if h := artworkStoredHeaders(t, c.disk, raw); h != nil {
					t.Error("authoritative withdrawal left a reusable stale response")
				}
			}
		})
	}
}

func TestArtworkHTTPStalePolicyAcrossHeaderLines(t *testing.T) {
	const raw = "https://i.ytimg.com/multiline-stale-policy"
	body := artworkTestPNG(t, 48, 36)
	for _, tc := range []struct {
		name, extra string
		age         int
		wantOld     bool
	}{
		{"five-seconds-stale", "", 105, true},
		{"validation-required", ", No-Cache", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			h := http.Header{
				"Cache-Control": {`public, extension="keep,this"`, "Max-Age=100, Stale-If-Error=10" + tc.extra},
				"Age":           {strconv.Itoa(tc.age)},
				"Etag":          {`"old"`},
			}
			seedLegacyArtworkHTTP(t, dir, raw, "", body, h)
			var calls atomic.Int32
			c := artworkRegressionCache(t, dir, artworkTransport(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}))
			sourceArtworkFrame(c, raw, 128, artPrimary)
			c.workers.Wait()
			shown := sourceArtworkFrame(c, raw, 128, artPrimary)
			if calls.Load() != 1 || (shown != nil) != tc.wantOld {
				t.Fatalf("origin calls=%d, displayed old cover=%t, want 1/%t", calls.Load(), shown != nil, tc.wantOld)
			}
		})
	}
}

func TestArtworkHTTP304ExpiresHonorsStoredZeroMaxAge(t *testing.T) {
	const raw = "https://i.ytimg.com/zero-max-age-after-validation"
	old, fresh := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 96, 72)
	calls := 0
	c := artworkRegressionCache(t, t.TempDir(), artworkTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return artworkHTTPResponse(old, http.Header{"Cache-Control": {"public, max-age=0"}, "Etag": {`"old"`}}), nil
		}
		if tag := req.Header.Get("If-None-Match"); tag != `"old"` {
			t.Errorf("conditional request %d sent ETag %q", calls, tag)
		}
		if calls == 2 {
			return &http.Response{StatusCode: http.StatusNotModified, Body: http.NoBody, Header: http.Header{
				"Expires": {time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)},
			}}, nil
		}
		return artworkHTTPResponse(fresh, http.Header{"Cache-Control": {"public, max-age=3600"}}), nil
	}))
	d := artDemand{artRequest: artRequest{url: raw, edge: 384}}
	for i, want := range [][]byte{old, old, fresh} {
		got, h := c.download(t.Context(), d)
		if !bytes.Equal(got, want) || calls != i+1 {
			t.Fatalf("request %d returned %s and %d bytes after %d origin calls", i+1, h.Get("X-Httpcache-Status"), len(got), calls)
		}
	}
}
