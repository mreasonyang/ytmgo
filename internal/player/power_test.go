package player

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ytmgo/internal/accountsession"
	"ytmgo/internal/audioquality"
	"ytmgo/internal/catalog"
	"ytmgo/internal/downloads"
)

func TestSuspendRetiresMediaAndResolvesFreshAtBookmark(t *testing.T) {
	p := testPlayer()
	defer p.Close()
	var resolves, releases atomic.Int32
	var streams []*zeroStream
	var opened []time.Duration
	p.resolve = func(context.Context, audioTrack) (media, error) {
		resolves.Add(1)
		return media{Duration: 60 * time.Second, release: func() { releases.Add(1) }}, nil
	}
	p.open = func(_ context.Context, _ media, at time.Duration) (*pcmDecoder, error) {
		opened = append(opened, at)
		d, s := zeroDecoder(60)
		streams = append(streams, s)
		return d, nil
	}
	if err := p.Load(context.Background(), "aaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	if err := p.Seek(23 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := p.Prepare(context.Background(), "bbbbbbbbbbb"); err != nil {
		t.Fatal(err)
	}
	if err := p.Suspend(); err != nil {
		t.Fatal(err)
	}
	before := p.Snapshot()
	if before.Position < 23*time.Second || before.Playing || before.Loading || before.Ended || before.Error != "" {
		t.Fatal("suspend lost the bookmark or left output active")
	}
	if err := p.Prepare(context.Background(), "ccccccccccc"); err != nil {
		t.Fatal(err)
	}
	if resolves.Load() != 2 {
		t.Fatal("sleep started another prefetch")
	}
	if err := p.Suspend(); err != nil {
		t.Fatal(err)
	}
	if err := p.ResumeFromSuspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitPlayerCondition(t, func() bool { return releases.Load() == 2 })
	if resolves.Load() != 3 || len(opened) != 4 || opened[3] != before.Position {
		t.Fatal("resume reused stale media or restarted at the wrong position")
	}
	for _, s := range streams[:3] {
		if !s.closed.Load() {
			t.Fatal("suspend retained an old decoder")
		}
	}
	if after := p.Snapshot(); !after.Playing || after.Position < before.Position || after.Error != "" {
		t.Fatal("fresh decoder did not restore playback")
	}
	if err := p.ResumeFromSuspend(context.Background()); err != nil || resolves.Load() != 3 {
		t.Fatal("duplicate wake opened another decoder")
	}
}

func TestSuspendPreservesPausedIntentAndSeek(t *testing.T) {
	p := testPlayer()
	defer p.Close()
	if err := p.Load(context.Background(), "aaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	p.Pause()
	if err := p.Seek(18 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := p.Suspend(); err != nil {
		t.Fatal(err)
	}
	if err := p.ResumeFromSuspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := p.Snapshot(); s.Playing || s.Position != 18*time.Second {
		t.Fatal("wake started a paused track or moved its bookmark")
	}
	p.Suspend()
	if err := p.Seek(37 * time.Second); err != nil {
		t.Fatal(err)
	}
	if s := p.Snapshot(); s.Playing || s.Position != 37*time.Second {
		t.Fatal("suspended seek lost paused intent")
	}
	if err := p.Play(); err != nil || !p.Snapshot().Playing {
		t.Fatal("paused wake could not subsequently play")
	}
}

func TestCanceledWakeRetainsBookmarkForExplicitPlay(t *testing.T) {
	p := testPlayer()
	defer p.Close()
	if err := p.Load(context.Background(), "aaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	p.Pause()
	p.Seek(29 * time.Second)
	p.Suspend()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.ResumeFromSuspend(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled wake was accepted")
	}
	if err := p.Play(); err != nil {
		t.Fatal(err)
	}
	if s := p.Snapshot(); !s.Playing || s.Position < 29*time.Second {
		t.Fatal("explicit play lost the suspended bookmark")
	}
}

func TestLateWakeLosesToUserActions(t *testing.T) {
	for _, action := range []string{"pause", "load", "stop", "close", "suspend"} {
		t.Run(action, func(t *testing.T) {
			p := testPlayer()
			defer p.Close()
			if err := p.Load(context.Background(), "aaaaaaaaaaa"); err != nil {
				t.Fatal(err)
			}
			p.Suspend()
			entered, finish := make(chan struct{}), make(chan struct{})
			var released atomic.Int32
			var late *zeroStream
			p.open = func(_ context.Context, _ media, _ time.Duration) (*pcmDecoder, error) {
				close(entered)
				<-finish
				d, s := zeroDecoder(60)
				late = s
				return d, nil
			}
			p.resolve = func(context.Context, audioTrack) (media, error) {
				return media{Duration: 60 * time.Second, release: func() { released.Add(1) }}, nil
			}
			done := make(chan error, 1)
			go func() { done <- p.ResumeFromSuspend(context.Background()) }()
			<-entered
			closed := make(chan struct{})
			switch action {
			case "pause":
				p.Pause()
			case "load":
				p.open = func(context.Context, media, time.Duration) (*pcmDecoder, error) {
					d, _ := zeroDecoder(60)
					return d, nil
				}
				if err := p.Load(context.Background(), "bbbbbbbbbbb"); err != nil {
					t.Fatal(err)
				}
			case "stop":
				p.Stop()
			case "close":
				go func() { p.Close(); close(closed) }()
				waitPlayerCondition(t, func() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.closed })
			case "suspend":
				p.Suspend()
			}
			close(finish)
			err := <-done
			if action == "pause" {
				if err != nil || p.Snapshot().Playing {
					t.Fatal("late wake ignored pause")
				}
			} else {
				if !errors.Is(err, context.Canceled) || !late.closed.Load() || released.Load() != 1 {
					t.Fatal("superseded wake published or retained stale media")
				}
			}
			if action == "load" && (p.currentTrack.id != "bbbbbbbbbbb" || !p.Snapshot().Playing) {
				t.Fatal("late wake replaced the newer track")
			}
			if action == "close" {
				<-closed
			}
		})
	}
}

func TestWakeRetriesOnlyTransientTransportFailure(t *testing.T) {
	for _, category := range []string{"audio_connection_failed", "login_required", "rate_limited"} {
		t.Run(category, func(t *testing.T) {
			p := testPlayer()
			defer p.Close()
			p.Load(context.Background(), "aaaaaaaaaaa")
			p.Suspend()
			calls := 0
			p.resolve = func(context.Context, audioTrack) (media, error) {
				calls++
				if calls == 1 {
					return media{}, errors.New(category)
				}
				return media{Duration: time.Minute}, nil
			}
			err := p.ResumeFromSuspend(context.Background())
			if category == "audio_connection_failed" {
				if err != nil || calls != 2 || !p.Snapshot().Playing {
					t.Fatal("wake did not recover a transient transport failure")
				}
			} else if err == nil || calls != 1 || p.Snapshot().Playing {
				t.Fatal("wake retried a permanent failure")
			}
		})
	}
}

func TestWakeBookmarkCannotCrossAccountIdentity(t *testing.T) {
	p := testPlayer()
	defer p.Close()
	p.Load(context.Background(), "aaaaaaaaaaa")
	p.Suspend()
	p.configure = func(context.Context, AccountSession) error { return nil }
	if err := p.SetAccount(context.Background(), AccountSession{Revision: 1}); err != nil {
		t.Fatal(err)
	}
	if err := p.ResumeFromSuspend(context.Background()); err != nil || p.Snapshot().Playing || p.suspended != nil {
		t.Fatal("wake revived an account's revoked track")
	}
}

func TestSuspendAfterPlaybackRevokedDoesNotReopenTrack(t *testing.T) {
	for _, action := range []string{"stop", "sign out"} {
		t.Run(action, func(t *testing.T) {
			p := testPlayer()
			defer p.Close()
			p.configure = func(context.Context, AccountSession) error { return nil }
			if err := p.SetAccount(t.Context(), accountFixture(false, 1)); err != nil {
				t.Fatal(err)
			}
			var resolves, opens int
			p.resolve = func(context.Context, audioTrack) (media, error) {
				resolves++
				return media{Duration: time.Minute, Video: true}, nil
			}
			p.open = func(context.Context, media, time.Duration) (*pcmDecoder, error) {
				opens++
				d, _ := zeroDecoder(60)
				return d, nil
			}
			if err := p.LoadAt(t.Context(), "aaaaaaaaaaa", 10*time.Second); err != nil {
				t.Fatal(err)
			}
			if err := p.Pause(); err != nil {
				t.Fatal(err)
			}
			p.SetVolume(.32)
			if action == "stop" {
				if err := p.Stop(); err != nil {
					t.Fatal(err)
				}
			} else if err := p.SetAccount(t.Context(), AccountSession{Revision: 2}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := p.Suspend(); err != nil {
					t.Fatal(err)
				}
				if err := p.ResumeFromSuspend(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if resolves != 1 || opens != 1 {
				t.Fatalf("revoked track resolved %d times and opened %d times, want initial load only", resolves, opens)
			}
			if got := p.Snapshot(); got != (State{Volume: .32}) {
				t.Fatalf("revocation left track state behind: %+v", got)
			}
			if err := p.Play(); !errors.Is(err, ErrNoTrack) {
				t.Fatalf("play after revocation: %v", err)
			}
		})
	}
}

func TestWakeResolutionReturningAfterStopDoesNotOpenDecoder(t *testing.T) {
	p := testPlayer()
	defer p.Close()
	if err := p.Load(t.Context(), "aaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	if err := p.Suspend(); err != nil {
		t.Fatal(err)
	}
	var opens, releases int
	p.resolve = func(context.Context, audioTrack) (media, error) {
		// Deliver a successful result just after the user stopped the track.
		if err := p.Stop(); err != nil {
			t.Error(err)
		}
		return media{Duration: time.Minute, release: func() { releases++ }}, nil
	}
	p.open = func(context.Context, media, time.Duration) (*pcmDecoder, error) {
		opens++
		d, _ := zeroDecoder(60)
		return d, nil
	}
	if err := p.ResumeFromSuspend(t.Context()); !errors.Is(err, context.Canceled) || opens != 0 || releases != 1 {
		t.Fatalf("late wake returned %v with %d opens, %d releases", err, opens, releases)
	}
}

type wakeTestKeys struct{}

func (wakeTestKeys) Get(string, accountsession.Interaction) ([]byte, error) {
	return make([]byte, 32), nil
}
func (wakeTestKeys) Set(string, []byte) error { return accountsession.ErrStorage }
func (wakeTestKeys) Delete(string, accountsession.Interaction) error {
	return accountsession.ErrStorage
}

func TestSuspendAfterAccountRestoreKeepsPausedLocalTrack(t *testing.T) {
	const id = "aaaaaaaaaaa"
	library, err := downloads.New(t.Context(), t.TempDir(), wakeTestKeys{}, func(context.Context, string, audioquality.Quality) (downloads.Remote, error) {
		const data = "fixture"
		return downloads.Remote{
			Format: downloads.Format{Type: "audio/mp4", Duration: time.Minute, Length: int64(len(data))},
			Open: func(_ context.Context, start int64) (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader(data[start:])), nil
			},
			Close: func() {},
		}, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Close()
	if err := library.Enqueue(library.Scope(), []catalog.Item{{ID: id}}, audioquality.Best); err != nil {
		t.Fatal(err)
	}
	library.Online(true)
	waitPlayerCondition(t, func() bool { return library.Has(id) })
	library.Online(false)
	p := testPlayer()
	defer p.Close()
	p.AttachDownloads(library)
	p.configure = func(context.Context, AccountSession) error { return nil }
	if err := p.Load(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	if err := p.Seek(17 * time.Second); err != nil {
		t.Fatal(err)
	}
	// The selected library is unchanged when its online identity is restored.
	if err := p.SetAccount(t.Context(), accountFixture(false, 1)); err != nil {
		t.Fatal(err)
	}
	if err := p.Suspend(); err != nil {
		t.Fatal(err)
	}
	if err := p.ResumeFromSuspend(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := p.Snapshot(); s.Playing || s.Position != 17*time.Second || p.media == nil || !p.media.local {
		t.Fatal("restoring the account revoked an available local bookmark")
	}
}

func TestWakeDoesNotHideAPreexistingFailure(t *testing.T) {
	p := testPlayer()
	defer p.Close()
	p.Load(context.Background(), "aaaaaaaaaaa")
	p.mu.Lock()
	p.state.Error = "audio_stream_failed"
	p.mu.Unlock()
	p.Suspend()
	if err := p.ResumeFromSuspend(context.Background()); err == nil || p.Snapshot().Playing || p.Snapshot().Error != "audio_stream_failed" {
		t.Fatal("wake hid a failure that preceded sleep")
	}
}
