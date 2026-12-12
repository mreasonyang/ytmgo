package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"ytmgo/internal/catalog"
	"ytmgo/internal/player"
)

// Exercise the real playback actions without starting media or catalog I/O.
// The cancelled application context also keeps workers out of the UI loop.
func queueTestDesktop(t *testing.T, model UIModel) *desktop {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p := &player.Player{}
	p.Close()
	return &desktop{model: model, ctx: ctx, player: p, catalog: catalog.New()}
}

func TestQueueMenuPlayUsesClickedOccurrence(t *testing.T) {
	fixture, actions := nativeViewFixture()
	app := queueTestDesktop(t, *fixture)
	m := &app.model
	m.Panel, m.PanelTab = true, "queue"
	m.Page = catalog.Page{Title: "Unrelated page"}
	m.Queue[5].ID = m.Queue[1].ID
	want := slices.Clone(m.Queue)
	actions.Play, actions.PlayQueue = app.playItem, app.playQueue
	tt := ui.NewTester(func(c *ui.Context) { nativeView(c, m, actions) }, 1440, 1400)
	tt.Frame()
	if err := tt.RightClick(nativeItemLabel(want[5])); err != nil {
		t.Fatal(err)
	}
	if err := chooseAppMenuItem(tt, actions.Tr("shellPlay")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Queue, want) || app.queueIndex != 5 || m.Current != want[5] {
		t.Fatalf("queue menu played row %d of %d, want row 5 of the original %d", app.queueIndex, len(m.Queue), len(want))
	}
	app.next()
	if app.queueIndex != 6 || m.Current != want[6] {
		t.Fatal("next did not follow the selected occurrence")
	}
}

func TestPageMenuPlayStillBuildsPageQueue(t *testing.T) {
	fixture, actions := nativeViewFixture()
	app := queueTestDesktop(t, *fixture)
	m := &app.model
	m.Route = "browse:VLmenu"
	tracks := slices.Clone(m.Queue[2:5])
	m.Page = catalog.Page{Title: "Short playlist", Items: tracks}
	actions.Play, actions.PlayQueue = app.playItem, app.playQueue
	tt := ui.NewTester(func(c *ui.Context) { nativeView(c, m, actions) }, 1440, 1400)
	tt.Frame()
	if err := tt.RightClick(nativeItemLabel(tracks[1])); err != nil {
		t.Fatal(err)
	}
	if err := chooseAppMenuItem(tt, actions.Tr("shellPlay")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Queue, tracks) || app.queueIndex != 1 || m.Current != tracks[1] {
		t.Fatal("a page menu played a row of the previous queue")
	}
}

func TestQueueShuffleFollowsNewListAndRestoresOrder(t *testing.T) {
	fixture, _ := nativeViewFixture()
	app := queueTestDesktop(t, *fixture)
	app.shuffle()
	items := []catalog.Item{{ID: "before"}, {ID: "chosen"}, {ID: "next"}, {ID: "last"}}
	app.model.Page = catalog.Page{Items: items}
	app.playItem(items[1])
	if !app.model.Shuffle || app.queueIndex != 1 || app.model.Current != items[1] ||
		!slices.Equal(app.model.Queue, []catalog.Item{items[0], items[1], items[3], items[2]}) {
		t.Fatalf("new list ignored shuffle or moved the selected song: %+v", app.model.Queue)
	}
	app.shuffle()
	if app.model.Shuffle || app.queueIndex != 1 || !slices.Equal(app.model.Queue, items) {
		t.Fatal("shuffle off did not restore the new list")
	}
}

func TestQueueShuffleOnCatalogCompletion(t *testing.T) {
	seed, next, last := catalog.Item{ID: "seed"}, catalog.Item{ID: "next"}, catalog.Item{ID: "last"}
	response := []catalog.Item{seed, {}, next, last}
	for _, mode := range []string{"already on", "enable while pending", "disable while pending", "edited", "cleared"} {
		t.Run(mode, func(t *testing.T) {
			app := queueTestDesktop(t, UIModel{})
			if mode != "enable while pending" {
				app.shuffle()
			}
			app.playItem(seed)
			generation, queueGeneration := app.playGeneration, app.queueGeneration
			app.loadPending = false
			want := []catalog.Item{seed, last, next}
			switch mode {
			case "enable while pending":
				app.shuffle()
			case "disable while pending":
				app.shuffle()
				want = []catalog.Item{seed, next, last}
			case "edited":
				added := catalog.Item{ID: "manually queued"}
				app.appendQueue(added)
				want = []catalog.Item{seed, added}
			case "cleared":
				app.clearAccountPlayback()
				want = nil
			}
			app.finishQueue(generation, queueGeneration, response)
			if !slices.Equal(app.model.Queue, want) {
				t.Fatalf("catalog completion yielded %+v, want %+v", app.model.Queue, want)
			}
			if mode == "cleared" {
				if app.queueIndex != -1 || app.preparedID != "" {
					t.Fatal("catalog completion revived a cleared queue")
				}
				return
			}
			if app.preparedID != want[1].ID || app.queueIndex != 0 || app.model.Current != seed {
				t.Fatal("catalog completion disturbed playback or prepared the wrong track")
			}
			if app.model.Shuffle && mode != "edited" {
				app.shuffle()
				if !slices.Equal(app.model.Queue, []catalog.Item{seed, next, last}) || app.preparedID != next.ID {
					t.Fatal("shuffle off did not restore the server queue and prefetch")
				}
			}
		})
	}
}

func TestQueueShuffleKeepsExactDuplicateThroughEdits(t *testing.T) {
	duplicate := catalog.Item{ID: "duplicate"}
	items := []catalog.Item{{ID: "remove"}, {ID: "first"}, duplicate, duplicate}
	app := queueTestDesktop(t, UIModel{Page: catalog.Page{Items: items}})
	app.playItem(items[1])
	app.shuffle()
	// With two upcoming rows, shuffling exchanged identical occurrences.
	app.playQueue(2)
	app.setLiked(duplicate.ID, true)
	app.loadPending = false
	added := catalog.Item{ID: "added"}
	app.appendQueue(added)
	app.removeFromQueue([]string{"remove"})
	if app.queueIndex != 1 || app.preparedID != duplicate.ID {
		t.Fatal("removing an earlier row lost the playing duplicate or prefetch")
	}
	old, cancel := context.WithCancel(t.Context())
	defer cancel()
	app.prepareCancel = cancel
	app.shuffle()
	duplicate.Liked, duplicate.LikeKnown = true, true
	want := []catalog.Item{items[1], duplicate, duplicate, added}
	if app.queueIndex != 2 || app.model.Current != duplicate || !slices.Equal(app.model.Queue, want) {
		t.Fatalf("restored index %d in %+v, want the second rated duplicate", app.queueIndex, app.model.Queue)
	}
	if old.Err() == nil || app.preparedID != added.ID {
		t.Fatal("restoring the original order left the shuffled prefetch active")
	}
	app.shuffle()
	app.removeFromQueue([]string{duplicate.ID})
	app.shuffle()
	if app.queueIndex != 1 || !slices.Equal(app.model.Queue, []catalog.Item{items[1], duplicate, added}) {
		t.Fatal("removing duplicates failed to retain the playing one")
	}
}

func TestQueueJumpCancelsOnlyObsoletePreparation(t *testing.T) {
	for _, target := range []int{1, 2} {
		queue := []catalog.Item{{ID: "current"}, {ID: "prepared"}, {ID: "other"}}
		app := queueTestDesktop(t, UIModel{Queue: queue, Current: queue[0]})
		pending, cancel := context.WithCancel(t.Context())
		app.prepareCancel, app.preparedID = cancel, queue[1].ID
		app.playQueue(target)
		app.shuffle()
		if target == 1 && pending.Err() != nil {
			t.Fatal("shuffling during a matching load cancelled the decoder it was claiming")
		}
		if target == 1 {
			app.playQueue(2)
		}
		if pending.Err() == nil || app.preparedID != "" {
			t.Fatal("skipping to a different song left a stale preparation scheduled")
		}
		cancel()
	}
}

func TestQueueShuffleRemapsRowsAfterSeveralRemovals(t *testing.T) {
	fixture, _ := nativeViewFixture()
	app := queueTestDesktop(t, *fixture)
	original := slices.Clone(app.model.Queue)
	app.shuffle()
	app.playQueue(4)
	current := app.model.Current
	remove := []string{app.model.Queue[0].ID, app.model.Queue[2].ID, app.model.Queue[6].ID}
	app.removeFromQueue(remove)
	app.shuffle()
	want := slices.DeleteFunc(original, func(it catalog.Item) bool { return slices.Contains(remove, it.ID) })
	if !slices.Equal(app.model.Queue, want) || app.queueIndex != slices.Index(want, current) || app.model.Current != current {
		t.Fatal("shuffle off did not preserve the chosen row among surviving tracks")
	}
}

func TestQueueShuffleBeforePlaybackAndAccountReset(t *testing.T) {
	app := queueTestDesktop(t, UIModel{})
	app.queueIndex = -1
	first, second := catalog.Item{ID: "first"}, catalog.Item{ID: "second"}
	app.appendQueue(first)
	app.appendQueue(second)
	app.shuffle()
	if !slices.Equal(app.model.Queue, []catalog.Item{second, first}) || app.queueIndex != -1 || app.model.Current.ID != "" {
		t.Fatal("an unplayed queue should shuffle all rows without starting playback")
	}
	app.powerPlaybackSuspended = true
	app.clearAccountPlayback()
	app.suspendForPower()
	if app.powerPlaybackSuspended || len(app.queueOriginalOrder) != 0 {
		t.Fatal("the previous account retained a wake or shuffle bookmark")
	}
	app.appendQueue(second)
	if app.model.Shuffle {
		app.shuffle()
	}
	if app.queueIndex != -1 || !slices.Equal(app.model.Queue, []catalog.Item{second}) {
		t.Fatal("shuffle off brought back tracks from the previous account")
	}
}

func TestQueueShuffleSurvivesPausedRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "playback")
	items := []catalog.Item{{ID: "aaaaaaaaaaa"}, {ID: "bbbbbbbbbbb"}, {ID: "aaaaaaaaaaa", Duration: time.Minute}}
	app := queueTestDesktop(t, UIModel{Page: catalog.Page{Items: items}})
	app.playbackPath, app.unmutedVolume = path, .7
	app.playItem(items[0])
	app.shuffle()
	app.playQueue(1)
	app.model.Position = 12.5
	app.savePlayback()
	reopened := &desktop{playbackPath: path, queueIndex: -1}
	reopened.restorePlayback()
	if !reopened.model.Shuffle || reopened.queueIndex != 1 || !reopened.restoredTrack || reopened.model.Playing ||
		!slices.Equal(reopened.model.Queue, app.model.Queue) || reopened.model.Position != 12.5 {
		t.Fatal("restart lost the shuffled queue or its paused bookmark")
	}
	reopened.shuffle()
	if !slices.Equal(reopened.model.Queue, items) || reopened.queueIndex != 2 || reopened.model.Current != items[2] {
		t.Fatal("shuffle off after restart did not restore the original occurrence")
	}
}

func TestQueueRejectsInvalidSavedOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "playback")
	for _, order := range [][]int{{0}, {0, 0}, {0, 2}, {-1, 1}} {
		s := playbackSession{Version: 1, Queue: []catalog.Item{{ID: "aaaaaaaaaaa"}, {ID: "bbbbbbbbbbb"}}, UnmutedVolume: .7, OriginalOrder: order}
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		app := &desktop{playbackPath: path, queueIndex: -1}
		app.restorePlayback()
		if app.queueIndex != -1 || len(app.model.Queue) != 0 || app.model.Shuffle {
			t.Fatalf("restored invalid row order %v", order)
		}
	}
}
