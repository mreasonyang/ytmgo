package main

import (
	"slices"
	"strings"

	"ytmgo/internal/catalog"
)

func isCollectionRoute(route string) bool {
	id, browse := strings.CutPrefix(route, "browse:")
	return browse && catalog.IsCollectionID(id)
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
