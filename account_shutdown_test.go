package main

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"ytmgo/internal/accountsession"
	"ytmgo/internal/catalog"
	"ytmgo/internal/librarysnapshot"
)

// The first desktop context check on this path is the gate in post. Observe
// it without replacing the real synchronous MyGo dispatcher.
type accountPostContext struct {
	context.Context
	once    sync.Once
	posting chan struct{}
}

func (c *accountPostContext) Err() error {
	err := c.Context.Err()
	c.once.Do(func() { close(c.posting) })
	return err
}

func TestAccountRefreshAllowsSnapshotDuringQuit(t *testing.T) {
	withDesktopDispatcher(t, 20*time.Second, func(t *testing.T, dir string) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		parent := &accountPostContext{Context: ctx, posting: make(chan struct{})}
		store := &accountsession.Store{Secrets: &snapshotSecrets{}, Path: filepath.Join(dir, "account", "session.enc")}
		if store.PrepareLogin(ctx) != nil || store.Save(ctx, syntheticAccountSession()) != nil {
			t.Fatal("could not prepare isolated selection")
		}
		app := &desktop{
			ctx: parent, cancel: cancel, catalog: catalog.New(),
			libraryScope: store.CacheScope(), librarySnapshotPath: filepath.Join(dir, "account", "library.json"),
		}
		app.accountState.store = store
		mygo.RunOnMain(func() {
			// Keep the UI busy until the refresh needs it, then exercise the
			// same cancellation and snapshot join as BeforeQuit/WillQuit.
			app.updateAccount(nil, false)
			select {
			case <-parent.posting:
			case <-time.After(3 * time.Second):
				t.Error("account refresh did not reach its UI callback")
				return
			}
			app.saveLibrarySnapshot(catalog.Page{Items: []catalog.Item{{Kind: "playlist", BrowseID: "VLsaved", Title: "Saved"}}})
			app.quitting = true
			app.closeAccount()
			app.cancel()
			done := make(chan struct{})
			go func() {
				app.libraryWrites.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("quit needs the UI to run a queued account callback before a snapshot can finish")
			}
		})
		app.libraryWrites.Wait()
		page, ok := librarysnapshot.Load(app.librarySnapshotPath, app.libraryScope)
		if !ok || len(page.Items) != 1 || page.Items[0].Title != "Saved" {
			t.Fatal("quit lost the pending library snapshot")
		}
	})
}
