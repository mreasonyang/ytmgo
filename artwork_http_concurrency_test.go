package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

type artworkHTTPGate struct {
	started chan struct{}
	release chan struct{}
}

func newArtworkHTTPGate() artworkHTTPGate {
	return artworkHTTPGate{started: make(chan struct{}), release: make(chan struct{})}
}

// Hold the response after the request has completed its cache lookup.
func (gate artworkHTTPGate) hold(req *http.Request) error {
	close(gate.started)
	select {
	case <-gate.release:
		return nil
	case <-req.Context().Done():
		return req.Context().Err()
	}
}

func startArtworkHTTPRequest(t *testing.T, c *artworkCache, raw, language string, gate artworkHTTPGate) func() artworkHTTPResult {
	t.Helper()
	const timeout = 5 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	done := make(chan struct{})
	var result artworkHTTPResult
	go func() {
		defer close(done)
		result = fetchArtworkHTTPLanguage(ctx, c, raw, language)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(timeout):
			t.Error("slow request failed to exit after cancellation")
		}
	})
	select {
	case <-gate.started:
	case <-done:
		t.Fatalf("slow request finished without reaching the origin: %v", result.err)
	case <-ctx.Done():
		t.Fatal("slow request did not reach the origin")
	}
	return func() artworkHTTPResult {
		t.Helper()
		close(gate.release)
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatalf("overlapping requests did not finish: %v", ctx.Err())
		}
		if ctx.Err() != nil {
			t.Fatalf("overlapping requests exceeded the deadline: %v", ctx.Err())
		}
		return result
	}
}

func startColdArtworkHTTPRequest(t *testing.T, dir, raw, language string, response *http.Response) func() artworkHTTPResult {
	t.Helper()
	gate := newArtworkHTTPGate()
	var requested atomic.Bool
	c := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
		if !requested.CompareAndSwap(false, true) {
			return artworkRegressionOffline(req)
		}
		if got := req.Header.Get("If-None-Match"); got != "" {
			t.Errorf("slow cache miss sent validator %q", got)
		}
		if err := gate.hold(req); err != nil {
			return nil, err
		}
		return response, nil
	}))
	return startArtworkHTTPRequest(t, c, raw, language, gate)
}

type artworkHTTPResult struct {
	body   []byte
	status int
	err    error
}

func fetchArtworkHTTPLanguage(ctx context.Context, c *artworkCache, raw, language string) artworkHTTPResult {
	client := c.artworkHTTPClient(artDemand{artRequest: artRequest{url: raw}})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return artworkHTTPResult{err: err}
	}
	if language != "" {
		req.Header.Set("Accept-Language", language)
	}
	res, err := client.Do(req)
	if err != nil {
		return artworkHTTPResult{err: err}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return artworkHTTPResult{body: body, status: res.StatusCode, err: err}
}

func checkArtworkHTTPResult(t *testing.T, result artworkHTTPResult, status int, body []byte) {
	t.Helper()
	if result.err != nil || result.status != status || !bytes.Equal(result.body, body) {
		t.Errorf("HTTP result = (%d, %d bytes, %v), want (%d, %d bytes, nil)", result.status, len(result.body), result.err, status, len(body))
	}
}

func TestArtworkHTTPColdMissKeepsConcurrentReplacement(t *testing.T) {
	const raw = "https://i.ytimg.com/cold-concurrent"
	old, fresh := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 96, 72)
	for _, status := range []int{http.StatusNotFound, http.StatusOK} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			dir := t.TempDir()
			late := &http.Response{StatusCode: status, Body: http.NoBody}
			if status == http.StatusOK {
				late = artworkHTTPResponse(old, http.Header{"Cache-Control": {"public, max-age=3600"}, "Etag": {`"old"`}})
			}
			finish := startColdArtworkHTTPRequest(t, dir, raw, "", late)
			loadHTTPArtwork(t, dir, raw, func(req *http.Request) (*http.Response, error) {
				if got := req.Header.Get("If-None-Match"); got != "" {
					t.Errorf("competing cache miss sent validator %q", got)
				}
				return artworkHTTPResponse(fresh, http.Header{"Cache-Control": {"public, max-age=3600"}, "Etag": {`"new"`}}), nil
			})
			checkArtworkHTTPResult(t, finish(), http.StatusOK, fresh)
			checkArtworkHTTPVariant(t, dir, raw, "", fresh)
		})
	}
}

func TestArtworkHTTPConcurrentColdLanguageVariants(t *testing.T) {
	const raw = "https://i.ytimg.com/cold-language-variants"
	dir := t.TempDir()
	en, ja := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 96, 72)
	headers := http.Header{"Cache-Control": {"public, max-age=3600"}, "Vary": {"Accept-Language"}}
	finish := startColdArtworkHTTPRequest(t, dir, raw, "en", artworkHTTPResponse(en, headers.Clone()))
	writer := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
		if got := req.Header.Get("Accept-Language"); got != "ja" {
			t.Errorf("competing request sent language %q, want ja", got)
		}
		return artworkHTTPResponse(ja, headers.Clone()), nil
	}))
	checkArtworkHTTPResult(t, fetchArtworkHTTPLanguage(t.Context(), writer, raw, "ja"), http.StatusOK, ja)
	checkArtworkHTTPResult(t, finish(), http.StatusOK, en)
	checkArtworkHTTPVariant(t, dir, raw, "en", en)
	checkArtworkHTTPVariant(t, dir, raw, "ja", ja)
}

func TestArtworkHTTPLateVariantKeepsConcurrentVaryScheme(t *testing.T) {
	const raw = "https://i.ytimg.com/concurrent-vary-scheme"
	dir := t.TempDir()
	old, late, fresh := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 64, 48), artworkTestPNG(t, 96, 72)
	seedLegacyArtworkHTTP(t, dir, raw, "en", old, http.Header{
		"Cache-Control": {"public, max-age=0"}, "Vary": {"Accept-Language"}, "Etag": {`"old"`},
		"Date": {time.Now().Add(-2 * time.Second).UTC().Format(http.TimeFormat)},
	})
	finish := startColdArtworkHTTPRequest(t, dir, raw, "ja", artworkHTTPResponse(late, http.Header{
		"Cache-Control": {"public, max-age=3600"}, "Vary": {"Accept-Language"},
	}))
	writer := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
		if got := req.Header.Get("If-None-Match"); got != `"old"` {
			t.Errorf("scheme-changing request sent validator %q, want old", got)
		}
		return artworkHTTPResponse(fresh, http.Header{
			"Cache-Control": {"public, max-age=3600"}, "Vary": {"Accept-Encoding"}, "Etag": {`"new"`},
		}), nil
	}))
	checkArtworkHTTPResult(t, fetchArtworkHTTPLanguage(t.Context(), writer, raw, "en"), http.StatusOK, fresh)
	finish()
	checkArtworkHTTPVariant(t, dir, raw, "en", fresh)
	checkArtworkHTTPVariant(t, dir, raw, "ja", fresh)
}

func checkNoArtworkOnHTTPError(t *testing.T, dir, raw, wantValidator string) {
	t.Helper()
	var calls atomic.Int32
	c := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if got := req.Header.Get("If-None-Match"); wantValidator != "" && got != wantValidator {
			t.Errorf("503 request sent validator %q, want %q", got, wantValidator)
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	}))
	sourceArtworkFrame(c, raw, 384, artPrimary)
	c.workers.Wait()
	if got := calls.Load(); got != 1 {
		t.Errorf("origin calls = %d, want one 503", got)
	}
	if shown := sourceArtworkFrame(c, raw, 384, artPrimary); shown != nil {
		t.Error("503 displayed a cover whose stale grant should be unavailable")
	}
}

func TestArtworkHTTPRejectsStaleFallbackWithInvalidAge(t *testing.T) {
	const raw = "https://i.ytimg.com/invalid-stale-age"
	body := artworkTestPNG(t, 48, 36)
	for _, tc := range []struct{ name, age string }{
		{"duration-overflow", "18446744074"},
		{"integer-overflow", "18446744073709551616"},
		{"malformed", "invalid"},
		{"negative", "-1"},
	} {
		for _, legacy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/legacy=%t", tc.name, legacy), func(t *testing.T) {
				dir := t.TempDir()
				h := http.Header{
					"Cache-Control": {"public, max-age=0, stale-if-error=120"},
					"Date":          {time.Now().Add(-2 * time.Second).UTC().Format(http.TimeFormat)},
					"Age":           {tc.age},
					"Etag":          {`"old"`},
				}
				if legacy {
					seedLegacyArtworkHTTP(t, dir, raw, "", body, h)
				} else {
					loadHTTPArtwork(t, dir, raw, func(*http.Request) (*http.Response, error) {
						return artworkHTTPResponse(body, h.Clone()), nil
					})
				}
				checkNoArtworkOnHTTPError(t, dir, raw, `"old"`)
			})
		}
	}
}

func TestArtworkHTTPRejectedReplacementWithdrawsStaleGrant(t *testing.T) {
	const raw = "https://i.ytimg.com/rejected-stale-replacement"
	old, replacement := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 96, 72)
	for _, kind := range []string{"oversized", "invalid-image-header"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			loadHTTPArtwork(t, dir, raw, func(*http.Request) (*http.Response, error) {
				return artworkHTTPResponse(old, http.Header{
					"Cache-Control": {"public, max-age=0, stale-if-error=120"}, "Etag": {`"old"`},
				}), nil
			})
			c := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
				if got := req.Header.Get("If-None-Match"); got != `"old"` {
					t.Errorf("replacement sent validator %q, want old", got)
				}
				h := http.Header{"Cache-Control": {"public, max-age=3600"}, "Etag": {`"replacement"`}}
				if kind == "oversized" {
					res := artworkHTTPResponse(replacement, h)
					res.ContentLength = artworkDownloadLimit + 1
					return res, nil
				}
				return artworkHTTPResponse([]byte("invalid replacement image"), h), nil
			}))
			sourceArtworkFrame(c, raw, 384, artPrimary)
			c.workers.Wait()
			if shown := sourceArtworkFrame(c, raw, 384, artPrimary); shown != nil {
				t.Error("rejected 200 displayed a cover")
			}
			checkNoArtworkOnHTTPError(t, dir, raw, "")
		})
	}
}

func TestArtworkHTTPReadOnlyReplacementRetiresOldGrantAndRecovers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory chmod cannot protect against deletion on Windows")
	}
	const raw = "https://i.ytimg.com/read-only-replacement"
	dir := t.TempDir()
	probe := filepath.Join(dir, "unlink-probe")
	if err := os.WriteFile(probe, nil, 0600); err != nil {
		t.Fatal(err)
	}
	old, fresh := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 96, 72)
	loadHTTPArtwork(t, dir, raw, func(*http.Request) (*http.Response, error) {
		return artworkHTTPResponse(old, http.Header{
			"Cache-Control": {"public, max-age=0, stale-if-error=120"}, "Etag": {`"old"`},
		}), nil
	})
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	restore := func() {
		t.Helper()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(restore)
	if err := os.Remove(probe); err == nil {
		t.Skip("directory chmod did not prevent deletion for this account")
	} else if !os.IsPermission(err) {
		t.Fatal(err)
	}
	gate := newArtworkHTTPGate()
	var calls atomic.Int32
	current := loadHTTPArtwork(t, dir, raw, func(req *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1, 4:
			return artworkHTTPResponse(fresh, http.Header{"Cache-Control": {"public, max-age=3600"}, "Etag": {`"new"`}}), nil
		case 2:
			if err := gate.hold(req); err != nil {
				return nil, err
			}
		case 3:
		default:
			return artworkRegressionOffline(req)
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	})
	requireArtworkSourceWidth(t, sourceArtworkFrame(current, raw, 384, artPrimary), 96)
	// Go through the same HTTP client so the display pool cannot mask the old
	// disk body. The blocked request keeps one transport store checked out.
	finish := startArtworkHTTPRequest(t, current, raw, "", gate)
	checkArtworkHTTPResult(t, fetchArtworkHTTPLanguage(t.Context(), current, raw, ""), http.StatusServiceUnavailable, nil)
	checkArtworkHTTPResult(t, finish(), http.StatusServiceUnavailable, nil)
	restore()
	checkArtworkHTTPResult(t, fetchArtworkHTTPLanguage(t.Context(), current, raw, ""), http.StatusOK, fresh)
	checkArtworkHTTPVariant(t, dir, raw, "", fresh)
}

func TestArtworkHTTPReadFailureDuringRevalidation(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix file read permissions for an unprivileged user")
	}
	const raw = "https://i.ytimg.com/unreadable-during-validation"
	old, fresh := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 96, 72)
	for _, status := range []int{http.StatusOK, http.StatusNotModified} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			dir := t.TempDir()
			seedLegacyArtworkHTTP(t, dir, raw, "", old, http.Header{
				"Cache-Control": {"public, max-age=0, stale-if-error=120"}, "Etag": {`"old"`},
			})
			path := filepath.Join(dir, artworkDiskKey(raw)+".0")
			t.Cleanup(func() { _ = os.Chmod(path, 0600) })
			calls := 0
			c := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 {
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				}
				if tag := req.Header.Get("If-None-Match"); tag != `"old"` {
					t.Errorf("validation sent ETag %q", tag)
				}
				if err := os.Chmod(path, 0); err != nil {
					return nil, err
				}
				h := http.Header{"Cache-Control": {"public, max-age=3600"}}
				if status == http.StatusNotModified {
					return &http.Response{StatusCode: status, Body: http.NoBody, Header: h}, nil
				}
				return artworkHTTPResponse(fresh, h), nil
			}))
			result := fetchArtworkHTTPLanguage(t.Context(), c, raw, "")
			if status == http.StatusOK {
				checkArtworkHTTPResult(t, result, http.StatusOK, fresh)
				if calls != 1 {
					t.Fatalf("valid origin 200 required %d requests", calls)
				}
			} else {
				checkArtworkHTTPResult(t, result, http.StatusServiceUnavailable, nil)
			}
			if err := os.Chmod(path, 0600); err != nil {
				t.Fatal(err)
			}
			checkArtworkHTTPResult(t, fetchArtworkHTTPLanguage(t.Context(), c, raw, ""), http.StatusServiceUnavailable, nil)
		})
	}
}

func TestArtworkHTTPUnstoredVaryChangeRetiresOldSiblings(t *testing.T) {
	const raw = "https://i.ytimg.com/unstored-vary-change"
	old, fresh := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 96, 72)
	for _, mode := range []string{"space-exhausted", "read-only"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			for _, lang := range []string{"en", "ja"} {
				seedLegacyArtworkHTTP(t, dir, raw, lang, old, http.Header{
					"Cache-Control": {"public, max-age=0, stale-if-error=120"}, "Vary": {"Accept-Language"}, "Etag": {`"old"`},
				})
			}
			c := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("Accept-Language") == "en" {
					return artworkHTTPResponse(fresh, http.Header{
						"Cache-Control": {"public, max-age=3600"}, "Vary": {"Accept-Encoding"}, "Etag": {`"new"`},
					}), nil
				}
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}))
			if mode == "read-only" {
				if runtime.GOOS == "windows" || os.Geteuid() == 0 {
					t.Skip("requires Unix directory write permissions for an unprivileged user")
				}
				if err := os.Chmod(dir, 0500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
			} else {
				c.disk.freeSpace = func(string) (uint64, error) { return 0, nil }
			}
			checkArtworkHTTPResult(t, fetchArtworkHTTPLanguage(t.Context(), c, raw, "en"), http.StatusOK, fresh)
			checkArtworkHTTPResult(t, fetchArtworkHTTPLanguage(t.Context(), c, raw, "ja"), http.StatusServiceUnavailable, nil)
		})
	}
}

func TestArtworkHTTPRevalidationDoesNotReadIndependentSibling(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix file read permissions for an unprivileged user")
	}
	const raw = "https://i.ytimg.com/unreadable-language-sibling"
	dir := t.TempDir()
	en, ja := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 64, 48)
	seedLegacyArtworkHTTP(t, dir, raw, "ja", ja, http.Header{
		"Cache-Control": {"public, max-age=3600"}, "Vary": {"Accept-Language"}, "Etag": {`"ja"`},
	})
	paths, err := filepath.Glob(filepath.Join(dir, artworkDiskKey(raw)+".*"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("expected one Japanese cache file, found %d: %v", len(paths), err)
	}
	sibling := paths[0]
	seedLegacyArtworkHTTP(t, dir, raw, "en", en, http.Header{
		"Cache-Control": {"public, max-age=0"}, "Vary": {"Accept-Language"}, "Etag": {`"en"`},
	})
	t.Cleanup(func() { _ = os.Chmod(sibling, 0600) })
	calls := 0
	c := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls != 1 || req.Header.Get("If-None-Match") != `"en"` {
			return artworkRegressionOffline(req)
		}
		if err := os.Chmod(sibling, 0); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusNotModified, Body: http.NoBody, Header: http.Header{
			"Cache-Control": {"public, max-age=3600"},
		}}, nil
	}))
	checkArtworkHTTPResult(t, fetchArtworkHTTPLanguage(t.Context(), c, raw, "en"), http.StatusOK, en)
	if err := os.Chmod(sibling, 0600); err != nil {
		t.Fatal(err)
	}
	checkArtworkHTTPVariant(t, dir, raw, "en", en)
	checkArtworkHTTPVariant(t, dir, raw, "ja", ja)
}

func TestArtworkHTTPRevalidationRetiresMixedLegacyVary(t *testing.T) {
	const raw = "https://i.ytimg.com/legacy-vary-schemes"
	old, fresh := artworkTestPNG(t, 48, 36), artworkTestPNG(t, 96, 72)
	for _, vary := range []string{"Accept-Encoding", ""} {
		t.Run("current-vary="+vary, func(t *testing.T) {
			// Older writers could leave an unreadable previous-scheme file in
			// place. Assemble that directory from two valid legacy records.
			oldDir, dir := t.TempDir(), t.TempDir()
			seedLegacyArtworkHTTP(t, oldDir, raw, "ja", old, http.Header{
				"Cache-Control": {"public, max-age=3600"}, "Vary": {"Accept-Language"}, "Etag": {`"old"`},
			})
			current := http.Header{"Cache-Control": {"public, max-age=0"}, "Etag": {`"new"`}}
			if vary != "" {
				current.Set("Vary", vary)
			}
			seedLegacyArtworkHTTP(t, dir, raw, "en", fresh, current)
			paths, err := filepath.Glob(filepath.Join(oldDir, artworkDiskKey(raw)+".*"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("expected one old representation, found %d: %v", len(paths), err)
			}
			wire, err := os.ReadFile(paths[0])
			if err != nil {
				t.Fatal(err)
			}
			obsolete := filepath.Join(dir, filepath.Base(paths[0]))
			if err := os.WriteFile(obsolete, wire, 0600); err != nil {
				t.Fatal(err)
			}
			calls := 0
			c := artworkRegressionCache(t, dir, artworkTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if tag := req.Header.Get("If-None-Match"); tag != `"new"` || calls != 1 {
					return artworkRegressionOffline(req)
				}
				return &http.Response{StatusCode: http.StatusNotModified, Body: http.NoBody, Header: http.Header{
					"Cache-Control": {"public, max-age=3600"},
				}}, nil
			}))
			checkArtworkHTTPResult(t, fetchArtworkHTTPLanguage(t.Context(), c, raw, "en"), http.StatusOK, fresh)
			if _, err := os.Stat(obsolete); !os.IsNotExist(err) {
				t.Fatalf("obsolete language representation survived revalidation: %v", err)
			}
			checkArtworkHTTPVariant(t, dir, raw, "en", fresh)
		})
	}
}
