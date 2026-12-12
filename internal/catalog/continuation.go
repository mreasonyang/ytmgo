package catalog

import "crypto/sha256"

// Unavailable rows sometimes leave a useful cursor on an empty page.
// Stop automatically following a stream that keeps returning only cursors.
const maxEmptyContinuations = 8

// Each handle owns an immutable branch. Following or retrying one handle
// cannot consume a sibling's cursor. Retain only fingerprints of earlier
// upstream tokens, which can be much larger than our random local handles.
type cursorHistory struct {
	previous *cursorHistory
	digest   [sha256.Size]byte
	empty    int
}

func (next *pageCursor) follow(from pageCursor, page Page) error {
	history := from.history
	if from.section != next.section {
		// The outer recommendations start an independent stream.
		history = nil
	}
	step := &cursorHistory{previous: history, digest: sha256.Sum256([]byte(next.token))}
	for seen := history; seen != nil; seen = seen.previous {
		if seen.digest == step.digest {
			return ErrStalledContinuation
		}
	}
	if history != nil && len(page.Items) == 0 && len(page.Shelves) == 0 {
		step.empty = history.empty + 1
		if step.empty >= maxEmptyContinuations {
			return ErrStalledContinuation
		}
	}
	next.history = step
	return nil
}
