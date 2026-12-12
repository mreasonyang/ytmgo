package main

import (
	"slices"
	"strings"

	"ytmgo/internal/catalog"
	"ytmgo/internal/downloads"
)

func isCollectionRoute(route string) bool {
	id, browse := strings.CutPrefix(route, "browse:")
	return browse && catalog.IsCollectionID(id)
}

// A playlist and its recommendations can contain identical Item values.
// Use the clicked coordinates when available, including across track pages.
func (a *desktop) playCollectionRow(item catalog.Item, shelf, row int) {
	shelves := a.model.Page.Shelves
	if !isCollectionRoute(a.model.Route) || shelf < 0 || shelf >= len(shelves) {
		return
	}
	origin := shelves[shelf]
	if item.ID == "" || row < 0 || row >= len(origin.Items) || origin.Items[row].ID != item.ID {
		return // the menu outlived the row
	}
	tracks := origin.PlaylistSection == catalog.PlaylistSectionTracks
	size := len(origin.Items)
	if tracks {
		size = len(a.model.Page.Items)
	}
	queue := make([]catalog.Item, 0, size)
	index := 0
	for i, part := range shelves {
		if i != shelf && !(tracks && part.PlaylistSection == catalog.PlaylistSectionTracks) {
			continue
		}
		for j, it := range part.Items {
			if i == shelf && j == row {
				index = len(queue)
			}
			if it.ID != "" {
				queue = append(queue, it)
			}
		}
	}
	a.replaceQueue(queue, index)
	a.startTrack(queue[index])
}

// A recommendation clicked directly plays within its own shelf.
func pagePlaybackItems(m *UIModel, chosen catalog.Item) []catalog.Item {
	if !isCollectionRoute(m.Route) {
		return playableItems(m.Page.Items)
	}
	tracks := m.Page.CollectionTracks()
	if chosen.ID == "" || slices.Contains(tracks, chosen) {
		return tracks
	}
	// The same recording can also have a distinct recommendation row.
	matches := func(it catalog.Item) bool { return it.ID == chosen.ID }
	var byID []catalog.Item
	if slices.ContainsFunc(tracks, matches) {
		byID = tracks
	}
	for _, shelf := range m.Page.Shelves {
		if slices.Contains(shelf.Items, chosen) {
			return playableItems(shelf.Items)
		}
		if byID == nil && slices.ContainsFunc(shelf.Items, matches) {
			byID = playableItems(shelf.Items)
		}
	}
	return byID
}

type collectionLocation struct{ route, params string }

// Different sort orders can share a route. The search draft does not
// affect a collection, and its displayed params can outlive the draft.
func (a *desktop) currentCollectionLocation() collectionLocation {
	location := a.currentPageLocation()
	return collectionLocation{location.route, location.params}
}

// The full download read can finish after navigation. Keep its immutable
// list with matching pages so a new browse or another sort starts fresh.
func (a *desktop) rememberCollectionTracks(location collectionLocation, items []catalog.Item) {
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	if a.currentCollectionLocation() == location && a.model.Page.HasMoreTracks() {
		a.model.Page.CompleteTrackIDs = ids
	}
	for i := range a.history {
		entry := &a.history[i]
		if entry.route == location.route && entry.params == location.params && !entry.needsReload && entry.page.HasMoreTracks() {
			entry.page.CompleteTrackIDs = ids
		}
	}
}

type collectionControls struct {
	first           catalog.Item
	inPage          bool
	total           int
	done            float32
	active, missing bool
}

func (s *collectionControls) include(m *UIModel, id string) {
	s.inPage = s.inPage || id == m.Current.ID
	s.total++
	switch m.downloadStates[id] {
	case downloads.Complete:
		s.done++
	case downloads.Queued, downloads.Downloading:
		s.active = true
		s.done += m.downloadProgress[id]
	default:
		s.missing = true
	}
}

// Use the same membership for Play, Pause and Download. A separate full
// read may supply the unseen tail while its visible prefix still matches.
func collectionHeaderState(m *UIModel) (s collectionControls) {
	if !isCollectionRoute(m.Route) {
		for _, item := range m.Page.Items {
			if item.ID != "" {
				if s.first.ID == "" {
					s.first = item
				}
				s.inPage = s.inPage || item.ID == m.Current.ID
			}
		}
		return s
	}
	ids := m.Page.CompleteTrackIDs
	for item := range m.Page.CollectionTrackRows {
		if s.first.ID == "" {
			s.first = item
		}
		if len(ids) > 0 && (s.total >= len(ids) || item.ID != ids[s.total]) {
			ids = nil
		}
		s.include(m, item.ID)
	}
	if m.Page.HasMoreTracks() {
		if len(ids) == 0 {
			s.missing = true
		} else {
			for _, id := range ids[s.total:] {
				s.include(m, id)
			}
		}
	}
	return s
}
