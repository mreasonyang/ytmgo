package catalog

import (
	"context"
	"slices"
	"strings"
)

// IsCollectionID identifies playlist and album browse destinations.
func IsCollectionID(id string) bool {
	return strings.HasPrefix(id, "VL") || strings.HasPrefix(id, "MPRE")
}

// HasMoreTracks is conservative for pages without a known cursor origin.
func (p Page) HasMoreTracks() bool {
	return p.Continuation != "" && p.ContinuationSection != PlaylistSectionExtras
}

// CollectionTrackRows walks only playable collection members. Rendering a
// header can inspect them without copying an entire playlist on every frame.
func (p Page) CollectionTrackRows(yield func(Item) bool) {
	visit := func(items []Item) bool {
		for _, item := range items {
			if item.ID != "" && !yield(item) {
				return false
			}
		}
		return true
	}
	if len(p.Shelves) == 0 {
		visit(p.Items)
		return
	}
	marked := slices.ContainsFunc(p.Shelves, func(s Shelf) bool { return s.PlaylistSection != PlaylistSectionUnknown })
	for _, shelf := range p.Shelves {
		// On older pages a heading ends the run of untitled track shelves.
		if !marked && shelf.Title != "" {
			break
		}
		if (!marked || shelf.PlaylistSection == PlaylistSectionTracks) && !visit(shelf.Items) {
			return
		}
	}
}

// CollectionTracks returns an independent queue in track-list order.
func (p Page) CollectionTracks() []Item {
	tracks := make([]Item, 0, len(p.Items))
	for item := range p.CollectionTrackRows {
		tracks = append(tracks, item)
	}
	return tracks
}

// CollectionTracks uses fresh cursors, stopping before the outer recommendations.
func (c *Client) CollectionTracks(ctx context.Context, id, params string) ([]Item, error) {
	payload, err := browsePayload(id, params)
	if err != nil {
		return nil, err
	}
	var album *albumMetadata
	if strings.HasPrefix(id, "MPRE") {
		album = &albumMetadata{}
	}
	page, err := c.loadPage(ctx, "browse", payload, "", pageCursor{}, "", album, nil, true)
	if err != nil {
		return nil, err
	}
	tracks := page.CollectionTracks()
	for page.HasMoreTracks() {
		page, err = c.Continue(ctx, page.Continuation)
		if err != nil {
			return nil, err
		}
		tracks = append(tracks, page.CollectionTracks()...)
	}
	return tracks, nil
}
