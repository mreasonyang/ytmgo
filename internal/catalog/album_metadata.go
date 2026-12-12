package catalog

// Album rows omit metadata shared with their header. Keep that context local
// to the canonical album browse and its own track-list continuation.
type albumMetadata struct {
	title, artist, artwork string
}

func completeAlbumTracks(page *Page, context albumMetadata) albumMetadata {
	if page.Title != "" {
		context.title = page.Title
	}
	if page.Creator != "" {
		context.artist = page.Creator
	}
	if page.Artwork != "" {
		context.artwork = page.Artwork
	}
	// Only the album's own shelves inherit the header. A recommendation
	// can share a video ID with an album track.
	complete := func(item *Item) {
		if item.ID == "" {
			return
		}
		if item.Artwork == "" {
			item.Artwork = context.artwork
		}
		if item.Artist == "" {
			item.Artist = context.artist
		}
		if item.Album == "" {
			item.Album = context.title
		}
	}
	// The flat page keeps the first occurrence of a video ID. Record the
	// section of that exact row, including a recommendation before the album.
	firstIsTrack := make(map[string]bool, len(page.Items))
	for _, shelf := range page.Shelves {
		isTrack := shelf.PlaylistSection == PlaylistSectionTracks
		for i := range shelf.Items {
			item := &shelf.Items[i]
			if _, seen := firstIsTrack[item.ID]; !seen {
				firstIsTrack[item.ID] = isTrack
			}
			if isTrack {
				complete(item)
			}
		}
	}
	for i := range page.Items {
		if firstIsTrack[page.Items[i].ID] {
			complete(&page.Items[i])
		}
	}
	return context
}
