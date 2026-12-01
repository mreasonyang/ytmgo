package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"io"
	"iter"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bartventer/httpcache/pkg/urlkey"
	"ytmgo/internal/httpfreshness"
)

func (c *artworkCache) artworkHTTPClient(d artDemand) *http.Client {
	if c.disk == nil || d.avatar || artworkDiskKey(d.url) == "" {
		return c.client
	}
	c.httpOnce.Do(func() {
		client := *c.client
		client.Transport = newArtworkHTTPTransport(c)
		c.httpClient = &client
	})
	return c.httpClient
}

// Keep the artwork-specific admission/size boundary outside the HTTP cache.
// The component handles freshness, Vary, validators and 304 merging itself.
type artworkHTTPUpstream struct {
	cache *artworkCache
	store *artworkHTTPStore
}
type artworkSourceKey struct{}

func (u artworkHTTPUpstream) eligible(req *http.Request) bool {
	source, tracked := req.Context().Value(artworkSourceKey{}).(artRequest)
	return req.Context().Err() == nil && (!tracked || source.matches(u.cache.currentCovers()))
}

var errArtworkResponse = errors.New("artwork_response_rejected")

func (u artworkHTTPUpstream) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
		return nil, errArtworkResponse
	}
	u.store.snapshotHiddenVariants()
	res, err := u.cache.client.Transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	res.Header = res.Header.Clone()
	if res.Header == nil {
		res.Header = make(http.Header)
	}
	if res.Body == nil {
		res.Body = http.NoBody
	}
	res.Header.Del("X-From-Cache")
	res.Header.Del("X-Httpcache-Status")
	artworkStalePolicy(res.Header)
	if !u.eligible(req) {
		res.Body.Close()
		return nil, context.Canceled
	}
	u.store.validating = u.store.record
	u.cache.observeArtworkResponse(req.Context(), res)
	if res.StatusCode == http.StatusNotModified {
		// Age now describes this validation, rather than the last stored 200.
		if res.Header.Get("Age") == "" {
			res.Header.Set("Age", "0")
		}
		if artworkProhibitedResponse(res.Header) || (len(res.Header.Values("Cache-Control")) > 0 && !artworkPublicResponse(res.Header)) {
			res.Header.Set("Cache-Control", "no-store")
		}
		res.Body.Close()
		res.Body = http.NoBody
		return res, nil
	}
	if res.StatusCode != http.StatusOK {
		res.Header.Set("Cache-Control", "no-store")
		switch res.StatusCode {
		case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			// v0.14 reads the allowance from the 5xx. Supply only the grant
			// from the selected public record, then let it calculate actual age.
			if u.store.staleIfError != "" && req.Header.Get("Cache-Control") == "" {
				res.Header.Set("Cache-Control", "no-store, stale-if-error="+u.store.staleIfError)
				u.store.errorBody = res.Body
			}
		}
		if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone {
			u.store.withdraw(urlkey.Normalize(req.URL))
		}
		return res, nil
	}
	// A current response withdraws its public predecessor as soon as the
	// headers arrive, even when the replacement body is unreadable.
	public := artworkDiskKey(req.URL.String()) != "" && artworkPublicResponse(res.Header)
	if !public {
		res.Header.Set("Cache-Control", "no-store")
		u.store.withdraw(urlkey.Normalize(req.URL))
	}
	data, err := readArtworkHTTPBody(res)
	if err != nil {
		// Receiving a new 200 supersedes the selected representation even if
		// its bytes cannot be admitted. An abandoned source has no authority.
		if public && u.eligible(req) {
			u.store.withdraw(urlkey.Normalize(req.URL))
		}
		return nil, err
	}
	// A response from a superseded or canceled worker must not refill the
	// public cache that a later HTTP fallback will consult.
	if !u.eligible(req) {
		return nil, context.Canceled
	}
	res.Body = io.NopCloser(bytes.NewReader(data))
	res.ContentLength = int64(len(data))
	return res, nil
}

func readArtworkHTTPBody(res *http.Response) ([]byte, error) {
	defer res.Body.Close()
	if res.ContentLength > artworkDownloadLimit {
		return nil, errArtworkResponse
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, artworkDownloadLimit+1))
	if err != nil || len(data) > artworkDownloadLimit {
		return nil, errArtworkResponse
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 4096 || cfg.Height > 4096 || cfg.Width*cfg.Height > artworkSourcePixels {
		return nil, errArtworkResponse
	}
	return data, nil
}

func artworkPublicResponse(headers http.Header) bool {
	if artworkProhibitedResponse(headers) {
		return false
	}
	public := false
	for directive := range artworkControlDirectives(headers) {
		name, _, _ := strings.Cut(strings.TrimSpace(directive), "=")
		if strings.EqualFold(strings.TrimSpace(name), "public") {
			public = true
		}
	}
	return public
}

func artworkProhibitedResponse(headers http.Header) bool {
	for field := range strings.SplitSeq(strings.Join(headers.Values("Vary"), ","), ",") {
		if strings.TrimSpace(field) == "*" {
			return true
		}
	}
	if _, ok := headers["Set-Cookie"]; ok {
		return true
	}
	for directive, valid := range artworkControlDirectives(headers) {
		if !valid {
			return true
		}
		name, _, _ := strings.Cut(strings.TrimSpace(directive), "=")
		name = strings.TrimSpace(name)
		if strings.EqualFold(name, "private") || strings.EqualFold(name, "no-store") {
			return true
		}
	}
	return false
}

// Commas inside quoted values do not introduce a directive. An ambiguous
// field cannot establish public storage or a stale reuse grant.
func artworkControlDirectives(headers http.Header) iter.Seq2[string, bool] {
	return func(yield func(string, bool) bool) {
		for _, line := range headers.Values("Cache-Control") {
			start, quoted := 0, false
			for i := 0; i < len(line); i++ {
				switch line[i] {
				case '\\':
					if !quoted || i+1 >= len(line) {
						yield("", false)
						return
					}
					i++
				case '"':
					quoted = !quoted
				case ',':
					if !quoted {
						if !yield(strings.TrimSpace(line[start:i]), true) {
							return
						}
						start = i + 1
					}
				}
			}
			if quoted {
				yield("", false)
				return
			}
			if !yield(strings.TrimSpace(line[start:]), true) {
				return
			}
		}
	}
}

// Image loads already run on workers. Revalidate there so a 304 exclusively
// owns the old body until it has finished merging and saving the response.
func artworkStalePolicy(headers http.Header) (grant string, changed bool) {
	if ages := headers.Values("Age"); len(ages) > 0 {
		_, err := strconv.ParseUint(strings.TrimSpace(ages[0]), 10, 32)
		if len(ages) != 1 || err != nil {
			// v0.14 converts Age to a time.Duration without checking for
			// overflow. Keep validators, but require a fresh origin response
			// when the age is ambiguous or exceeds our supported range.
			headers.Set("Age", "2147483648")
			headers.Add("Cache-Control", "no-cache")
			changed = true
		}
	}
	allowed := artworkPublicResponse(headers)
	changed = changed || len(headers.Values("Cache-Control")) > 1 // v0.14 evaluates the first field line only.
	var retained []string
	for directive, valid := range artworkControlDirectives(headers) {
		if !valid {
			headers.Set("Cache-Control", "no-store")
			return "", true
		}
		name, value, hasValue := strings.Cut(directive, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		value = strings.TrimSpace(value)
		switch name {
		case "stale-while-revalidate":
			changed = true
			continue
		case "no-cache", "must-revalidate", "proxy-revalidate", "must-understand":
			allowed = false
		case "max-age":
			// v0.14 falls back to Expires or Last-Modified when max-age is
			// zero. A 304 can introduce a future Expires without changing
			// max-age, so apply precedence on both origin and stored headers.
			const expired = "Thu, 01 Jan 1970 00:00:00 GMT"
			seconds, err := strconv.ParseUint(strings.Trim(value, "\""), 10, 32)
			if err == nil && seconds == 0 && headers.Get("Expires") != expired {
				headers.Set("Expires", expired)
				changed = true
			}
		case "stale-if-error":
			seconds, err := strconv.ParseUint(value, 10, 32)
			if err != nil || seconds == 0 || grant != "" {
				allowed = false
			}
			grant = strconv.FormatUint(seconds, 10)
		}
		// Its directive lookup is case-sensitive. Preserve the value, including
		// quoted strings, while presenting a canonical directive name.
		part := name
		if hasValue {
			part += "=" + value
		}
		if part != "" {
			retained = append(retained, part)
		}
		changed = changed || part != directive
	}
	if changed {
		headers.Set("Cache-Control", strings.Join(retained, ", "))
	}
	if !allowed {
		grant = ""
	}
	return grant, changed
}

// This is a conservative lifetime for decoded pixels, not a network-cache TTL.
// A miss/expired image goes through httpcache, which owns HTTP reuse decisions.
func artworkFreshUntil(headers http.Header, requested time.Time) time.Time {
	// Convert an explicit Expires deadline to the origin's lifetime so
	// the existing public-admission, Date and Age checks still apply.
	if expires, err := http.ParseTime(headers.Get("Expires")); err == nil {
		for directive := range strings.SplitSeq(strings.Join(headers.Values("Cache-Control"), ","), ",") {
			name, _, _ := strings.Cut(directive, "=")
			if strings.EqualFold(strings.TrimSpace(name), "max-age") {
				return httpfreshness.FreshUntil(headers, requested, time.Duration(1<<63-1))
			}
		}
		date, err := http.ParseTime(headers.Get("Date"))
		if err != nil {
			date = requested
		}
		seconds := int64(expires.Sub(date) / time.Second)
		if seconds <= 0 {
			return time.Time{}
		}
		headers = headers.Clone()
		headers.Add("Cache-Control", "max-age="+strconv.FormatInt(seconds, 10))
	}
	return httpfreshness.FreshUntil(headers, requested, time.Duration(1<<63-1))
}
