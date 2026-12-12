package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ytmgo/internal/catalog"
	"ytmgo/internal/downloads"
)

func (a *desktop) initDownloads(dataDir string) {
	if a.player == nil {
		return
	}
	m, err := downloads.New(a.ctx, filepath.Join(dataDir, "downloads-v1"), nativeAccountSecrets{}, a.player.DownloadSource, a.downloadExtras)
	if err != nil {
		a.model.DownloadNotice = "nativeDownloadStorageError"
		return
	}
	a.downloads = m
	a.player.AttachDownloads(m)
	a.art.downloadCovers = m
	a.refreshDownloads()
}

func (a *desktop) selectDownloads(scope string, forget bool) {
	if a.downloads == nil || scope == "" {
		return
	}
	previous := a.downloads.Scope()
	err := a.downloads.Switch(scope, forget)
	if previous != a.downloads.Scope() {
		a.resetCollectionDownloads()
		a.model.DownloadNotice = ""
	}
	if err != nil {
		a.model.DownloadNotice = "nativeDownloadStorageError"
	}
	a.refreshDownloads()
}

func (a *desktop) resetCollectionDownloads() {
	a.pendingCollections = 0
	a.collectionDownloads = nil
}

func (a *desktop) downloadsOnline(loggedIn bool, scope string) {
	if a.downloads == nil {
		return
	}
	mine := a.downloads.Scope()
	a.downloads.Online((loggedIn && scope == mine) || (!loggedIn && mine == downloads.Guest))
}

// Updates can arrive for every downloaded chunk. Refresh immediately, then
// let a burst coalesce. Source changes invalidate the window immediately.
func (a *desktop) watchDownloads() {
	changes := a.downloads.Changes()
	covers := a.downloads.CoverChanges()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-covers:
			a.invalidate()
			continue
		case <-changes:
			a.post(a.refreshDownloads)
		}
		select {
		case <-a.ctx.Done():
			return
		case <-covers:
			a.invalidate()
		case <-time.After(350 * time.Millisecond):
		}
	}
}

// Derive the library summary and collection progress once per snapshot.
// Painting a frame should only visit the collection or visible download rows.
func (m *UIModel) setDownloads(entries []downloads.Entry, canTransfer bool) {
	m.Downloads = entries
	m.downloadBytes, m.downloadsActive, m.DownloadWaiting = 0, false, false
	m.downloadStates = make(map[string]downloads.State, len(entries))
	m.downloadProgress = nil
	for i := range entries {
		j := &entries[i]
		m.downloadStates[j.Item.ID] = j.State
		m.downloadBytes += j.StoredBytes()
		if j.State == downloads.Queued || j.State == downloads.Downloading {
			m.downloadsActive = true
			if j.State == downloads.Queued && !canTransfer {
				m.DownloadWaiting = true
			}
			if j.Bytes > 0 && j.Total > 0 {
				if m.downloadProgress == nil {
					m.downloadProgress = make(map[string]float32)
				}
				m.downloadProgress[j.Item.ID] = float32(j.Bytes) / float32(j.Total)
			}
		}
	}
}

func (a *desktop) refreshDownloads() {
	if a.downloads != nil {
		entries, revision := a.downloads.SnapshotWithRevision()
		if q := a.model.confirm; q != nil && q.forDownloads && revision != a.downloadRevision {
			a.model.confirm = nil
		}
		a.downloadRevision = revision
		a.model.setDownloads(entries, a.downloads.CanTransfer())
	}
	if a.model.Route != "downloads" {
		return
	}
	page := catalog.Page{Title: a.tr("nativeDownloads")}
	for _, entry := range a.model.Downloads {
		if entry.State == downloads.Complete {
			it := entry.Item
			page.Items = append(page.Items, it)
		}
	}
	a.model.Page = page
}

// Downloading stays where it was asked for: the control that asked shows
// the progress, and the library gains its Downloads entry.
func (a *desktop) enqueueDownloads(items []catalog.Item) {
	list := make([]catalog.Item, 0, len(items))
	for _, it := range items {
		it.Artwork = artworkRequest(it.Artwork)
		list = append(list, it)
	}
	a.model.DownloadNotice = ""
	if err := a.downloads.Enqueue(a.downloads.Scope(), list, a.model.AudioQuality); err != nil {
		a.model.DownloadNotice = "nativeDownloadStorageError"
	}
	a.refreshDownloads()
}

func (a *desktop) downloadItem(it catalog.Item) { a.enqueueDownloads([]catalog.Item{it}) }

func (a *desktop) downloadPage() {
	location := a.currentCollectionLocation()
	if a.downloads == nil || a.collectionDownloads[location] == "nativeDownloadPreparing" {
		return
	}
	ctx, scope := a.downloads.CollectionContext()
	if scope == "" || ctx.Err() != nil {
		a.model.DownloadNotice = "nativeDownloadStorageError"
		return
	}
	a.pendingCollections++
	q := a.model.AudioQuality
	a.model.DownloadNotice = "nativeDownloadPreparing"
	if a.collectionDownloads == nil {
		a.collectionDownloads = map[collectionLocation]string{}
	}
	a.collectionDownloads[location] = "nativeDownloadPreparing"
	go func() {
		items, err := a.catalog.CollectionTracks(ctx, strings.TrimPrefix(location.route, "browse:"), location.params)
		if ctx.Err() != nil {
			return
		}
		for i := range items {
			items[i].Artwork = artworkRequest(items[i].Artwork)
		}
		if err == nil {
			err = a.downloads.EnqueueContext(ctx, scope, items, q)
		}
		a.post(func() {
			if ctx.Err() != nil || a.downloads.Scope() != scope {
				return
			}
			a.pendingCollections--
			if a.pendingCollections == 0 && a.model.DownloadNotice == "nativeDownloadPreparing" {
				a.model.DownloadNotice = ""
			}
			delete(a.collectionDownloads, location)
			if err == nil {
				a.rememberCollectionTracks(location, items)
			} else if errors.Is(err, downloads.ErrStorage) {
				a.model.DownloadNotice = "nativeDownloadStorageError"
			} else {
				a.model.DownloadNotice = "nativeDownloadCollectionError"
				a.collectionDownloads[location] = "nativeDownloadCollectionError"
			}
			a.refreshDownloads()
		})
	}()
}

func (a *desktop) pauseDownload(id string, pause bool) {
	a.model.DownloadNotice = ""
	if err := a.downloads.SetPaused(id, pause); err != nil {
		a.model.DownloadNotice = "nativeDownloadStorageError"
	}
	a.refreshDownloads()
}

func (a *desktop) removeDownloads(revision downloads.Revision, ids []string) {
	playing := slices.Contains(ids, a.model.Current.ID) && a.downloads.Has(a.model.Current.ID)
	if err := a.downloads.RemoveSelected(revision, ids); err == nil {
		a.model.DownloadNotice = ""
		a.releaseRemovedDownloads(playing, slices.Contains(ids, a.preparedID))
	} else if !errors.Is(err, downloads.ErrLibraryChanged) {
		a.model.DownloadNotice = "nativeDownloadStorageError"
	}
	a.refreshDownloads()
}

func (a *desktop) releaseRemovedDownloads(playing, prepared bool) {
	if a.player == nil {
		return
	}
	// Stop drops the prepared decoder even when the next track is retained.
	if playing || prepared {
		a.cancelPreparation()
	}
	if playing {
		a.powerGeneration++
		a.powerPlaybackSuspended = false
		a.cancelResume()
		if a.playCancel != nil {
			a.playCancel()
			a.playCancel = nil
		}
		a.cancelSeek()
		a.playGeneration++
		a.loadPending, a.model.PlaybackLoading, a.model.Playing = false, false, false
		_ = a.player.Stop()
		a.restoredTrack = true
		a.publishPausedTrack()
	}
}

// confirmRemoveAllDownloads asks, naming what goes and the space it frees,
// then removes every download of this library.
func (a *desktop) confirmRemoveAllDownloads() {
	if a.downloads == nil || len(a.model.Downloads) == 0 || a.model.confirm != nil {
		return
	}
	revision := a.downloadRevision
	a.model.confirm = &nativeConfirmation{
		title:        a.tr("nativeDownloadRemoveAllTitle"),
		body:         a.trArgs("nativeDownloadRemoveAllConfirm", map[string]any{"size": downloadSize(a.model.downloadBytes)}),
		action:       a.tr("nativeDownloadRemoveAllButton"),
		forDownloads: true,
		run: func() {
			if a.downloadRevision == revision {
				a.removeAllDownloads()
			}
		},
	}
	a.invalidate()
}

// A stale confirmation must leave both the library and pending lookups alone.
func (a *desktop) removeAllDownloads() {
	if a.downloads == nil {
		return
	}
	playing := a.downloads.Has(a.model.Current.ID)
	_, prepared := a.model.downloadStates[a.preparedID]
	if err := a.downloads.RemoveAll(a.downloadRevision); err == nil {
		a.resetCollectionDownloads()
		a.model.DownloadNotice = ""
		a.releaseRemovedDownloads(playing, prepared)
	} else if !errors.Is(err, downloads.ErrLibraryChanged) {
		a.model.DownloadNotice = "nativeDownloadStorageError"
	}
	a.refreshDownloads()
}

func (a *desktop) trackLyrics(ctx context.Context, id string) (catalog.LyricsResult, error) {
	if a.downloads != nil {
		if lyrics, ok := a.downloads.Lyrics(id); ok && lyrics.Text != "" {
			return lyrics, nil
		}
	}
	return a.catalog.LyricsWithTiming(ctx, id)
}

func (a *desktop) downloadExtras(ctx context.Context, it catalog.Item) (catalog.LyricsResult, []byte) {
	lyricsDone := make(chan catalog.LyricsResult, 1)
	go func() { lyrics, _ := a.catalog.LyricsWithTiming(ctx, it.ID); lyricsDone <- lyrics }()
	var cover []byte
	if it.Artwork != "" && artworkDiskKey(it.Artwork) != "" {
		data, h := a.art.download(ctx, artDemand{artRequest: artRequest{url: it.Artwork, edge: artworkEdge}, priority: artSecondary})
		if artworkPublicResponse(h) {
			cover = data
		}
	}
	select {
	case lyrics := <-lyricsDone:
		return lyrics, cover
	case <-ctx.Done():
		return catalog.LyricsResult{}, cover
	}
}
