package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bartventer/httpcache"
	"github.com/bartventer/httpcache/store"
	"github.com/bartventer/httpcache/store/driver"
)

// NewTransport opens its driver by DSN. Hand it the same per-request store
// seen by the upstream adapter so Vary selection and age calculation remain
// entirely with httpcache. The handle exists only during construction.
var openingArtworkStores sync.Map
var artworkStoreID atomic.Uint64

func init() {
	store.Register("ytmgo-artwork", driver.DriverFunc(func(u *url.URL) (driver.Conn, error) {
		conn, ok := openingArtworkStores.LoadAndDelete(u.Host)
		if !ok {
			return nil, errArtworkStorage
		}
		return conn.(*artworkHTTPStore), nil
	}))
}

type artworkHTTPTransport struct{ connections sync.Pool }

func newArtworkHTTPTransport(c *artworkCache) *artworkHTTPTransport {
	t := &artworkHTTPTransport{}
	disk := c.disk
	t.connections.New = func() any {
		s := &artworkHTTPStore{artworkDisk: disk}
		id := strconv.FormatUint(artworkStoreID.Add(1), 10)
		openingArtworkStores.Store(id, s)
		s.transport = httpcache.NewTransport("ytmgo-artwork://"+id, httpcache.WithUpstream(artworkHTTPUpstream{c, s}))
		return s
	}
	return t
}

type artworkRecordKey struct{}
type artworkRecordVersion struct {
	id     string
	digest [sha256.Size]byte // Includes validators, storage timestamps and body.
}

var errArtworkRecordChanged = errors.New("artwork representation changed during validation")

type artworkHTTPStore struct {
	*artworkDisk
	transport    http.RoundTripper
	staging      artworkDiskPending
	selection    artworkDiskSelection
	record       artworkRecordVersion
	validating   artworkRecordVersion
	conflict     bool
	unverified   bool
	withdrew     bool
	staleIfError string
	errorBody    io.ReadCloser
}

func (t *artworkHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s := t.connections.Get().(*artworkHTTPStore)
	defer t.connections.Put(s)
	for range 2 {
		generation := s.withdrawals.generation.Load()
		s.record, s.validating = artworkRecordVersion{}, artworkRecordVersion{}
		s.conflict, s.unverified, s.withdrew = false, false, false
		s.staleIfError, s.errorBody = "", nil
		resp, err := s.transport.RoundTrip(req)
		// Both driver Set calls belong to this exchange. Drop an abandoned
		// body if the component failed before it could publish its reference.
		clear(s.staging.pending)
		s.staging.pendingBytes = 0
		s.selection = artworkDiskSelection{}
		var status string
		if resp != nil {
			status = resp.Header.Get(httpcache.CacheStatusHeader)
		}
		if s.unverified && status == "REVALIDATED" {
			// A 304 has no independent body. An unreadable predecessor cannot
			// establish which bytes just received a new freshness lifetime.
			s.conflict = true
		}
		stale := s.errorBody != nil && status == "STALE"
		if stale {
			s.errorBody.Close() // The caller gets the stored 200 body instead.
		}
		if !s.conflict && (stale || status == "HIT" && generation != s.withdrawals.generation.Load()) {
			lock, lockErr := s.lock(false)
			if lockErr == nil {
				s.conflict = s.checkRecord(s.record) != nil
				lock.Close()
			} else {
				s.conflict = true
			}
		}
		s.errorBody = nil
		if !s.conflict {
			if record, ok := req.Context().Value(artworkRecordKey{}).(*artworkRecordVersion); ok {
				*record = s.record // Each redirect hop replaces the previous selection.
			}
			return resp, err
		}
		if resp != nil {
			resp.Body.Close()
		}
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
	}
	return nil, errArtworkRecordChanged
}

func (s *artworkHTTPStore) Get(key string) ([]byte, error) {
	if !strings.Contains(key, "#") {
		s.selection = artworkDiskSelection{key: key}
		return s.artworkDisk.get(key, &s.selection.refs, nil)
	}
	data, err := s.artworkDisk.get(key, nil, &s.record)
	if err != nil {
		return data, err
	}
	if s.record.id == "" {
		s.record = artworkRecordVersion{key, sha256.Sum256(data)}
	}
	meta, wire, ok := bytes.Cut(data, []byte{'\n'})
	if !ok {
		return nil, errArtworkStorage
	}
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(wire)), nil)
	if err != nil {
		return nil, err
	}
	s.selection.vary = strings.Join(resp.Header.Values("Vary"), ",")
	// The body reads from memory. Leave it untouched on the unchanged path.
	if !artworkPublicResponse(resp.Header) {
		return nil, errArtworkStorage
	}
	grant, changed := artworkStalePolicy(resp.Header)
	if resp.StatusCode == http.StatusOK {
		s.staleIfError = grant
	}
	if !changed {
		return data, nil
	}
	// A record from an earlier release can still contain SWR. Present its
	// original body and validators to the synchronous revalidation path.
	var out bytes.Buffer
	out.Grow(len(data))
	out.Write(meta)
	out.WriteByte('\n')
	if err := resp.Write(&out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// The single-file no-Vary lookup is sufficient to serve a hit. Only when
// contacting the origin, also snapshot older schemes hidden behind that file
// so a successful revalidation can safely retire them.
func (s *artworkHTTPStore) snapshotHiddenVariants() {
	key := s.selection.key
	original, ok := s.selection.refs["0"]
	if !ok || original.vary != "" || s.record.id != key+"#0" {
		return
	}
	lock, err := s.lock(false)
	if err != nil {
		return
	}
	defer lock.Close()
	var all map[string]artworkIndexVersion
	group, _ := artworkRecord(key)
	if _, err := s.readRefs(key, group, &all, true); err == nil && original.matches(all["0"]) {
		s.selection.refs = all
	}
}

// v0.14 unconditionally stores a merged 304. Check public admission at this
// final boundary and remember the exact representation the worker received.
func (s *artworkHTTPStore) Set(key string, data []byte) error {
	if base, _, body := strings.Cut(key, "#"); body {
		_, wire, ok := bytes.Cut(data, []byte{'\n'})
		if !ok {
			return errArtworkStorage
		}
		res, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(wire)), nil)
		if err != nil {
			return errArtworkStorage
		}
		res.Body.Close()
		if !artworkPublicResponse(res.Header) {
			s.withdraw(base)
			return errArtworkStorage
		}
		s.record = artworkRecordVersion{key, sha256.Sum256(data)}
	}
	s.selection.matched = s.validating
	err := s.artworkDisk.setIfCurrent(key, data, &s.staging, &s.selection)
	if errors.Is(err, errArtworkRecordChanged) {
		s.conflict = true
	} else if errors.Is(err, errArtworkRecordUnreadable) {
		s.unverified = true
	}
	return err
}

func (s *artworkHTTPStore) withdraw(key string) {
	if s.withdrew {
		return
	}
	s.withdrew = true
	s.selection.matched = s.validating
	if err := s.artworkDisk.withdraw(key, s.selection); errors.Is(err, errArtworkRecordChanged) {
		s.conflict = true
	} else if errors.Is(err, errArtworkRecordUnreadable) {
		s.unverified = true
	}
}

// A failure can arrive after a redirect, a concurrent replacement, or a
// download-library change. Unlink only the precise representation decoded.
func (c *artworkCache) discardInvalidArtwork(ctx context.Context, d artDemand, record artworkRecordVersion) {
	group, variant := artworkRecord(record.id)
	if group == "" || variant == "" || ctx.Err() != nil {
		return
	}
	lock, err := c.disk.lock(false)
	if err != nil {
		return
	}
	defer lock.Close()
	checkErr := c.disk.checkRecord(record)
	if errors.Is(checkErr, errArtworkRecordChanged) {
		return
	}
	covers, unlock := c.downloadCovers.LockCovers()
	defer unlock()
	if ctx.Err() != nil || !d.matches(covers) {
		return
	}
	if checkErr == nil {
		_ = c.disk.removeRecord(record)
	} else if errors.Is(checkErr, errArtworkRecordUnreadable) {
		c.disk.withdrawals.remember(record)
	}
}
