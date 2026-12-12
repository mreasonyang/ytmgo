package main

import (
	"context"
	"errors"
	"github.com/egoist/mygo"
	"net/http"
	"sync"
	"time"
	"ytmgo/internal/accountlogin"
	"ytmgo/internal/accountsession"
	"ytmgo/internal/catalog"
	"ytmgo/internal/language"
	"ytmgo/internal/librarysnapshot"
	"ytmgo/internal/player"
	"ytmgo/locales"
)

type accountFlow struct {
	ctx        context.Context
	cancel     context.CancelFunc
	generation uint64
}

func (f *accountFlow) begin(parent context.Context, generation uint64) context.Context {
	f.cancelPending()
	f.ctx, f.cancel = context.WithTimeout(parent, 90*time.Second)
	f.generation = generation
	return f.ctx
}
func (f *accountFlow) cancelPending() {
	if f.cancel != nil {
		f.cancel()
	}
	f.ctx, f.cancel, f.generation = nil, nil, 0
}
func (f *accountFlow) finish(ctx context.Context, generation, current uint64, validationErr error, install func() error) (bool, error) {
	if f.ctx != ctx || f.generation != generation {
		return false, nil
	}
	if generation != current {
		f.cancelPending()
		return false, nil
	}
	defer f.cancelPending()
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if validationErr != nil {
		return true, validationErr
	}
	return true, install()
}

type accountState struct {
	work                     sync.Mutex
	loginWait                sync.WaitGroup
	flow                     accountFlow
	store                    *accountsession.Store
	session                  *accountsession.Session
	configured               player.AccountSession
	revision                 uint64
	restored, ready, started bool
	pollCancel               context.CancelFunc
	login                    *accountlogin.Login
	loginCancel              context.CancelFunc
	avatar                   *accountAvatarRequest
	checkedAt                time.Time
	refreshAttempt           time.Time
	avatarCheckedAt          time.Time
	// fallback marks revision as configured (or being configured) for
	// anonymous playback while a saved account is not active.
	fallback       bool
	restoreAttempt uint64
}
type nativeAccountSecrets struct{}

func (nativeAccountSecrets) Set(key string, value []byte) error {
	return setNativeAccountSecret(key, value)
}
func (nativeAccountSecrets) Get(key string, interaction accountsession.Interaction) ([]byte, error) {
	value, err := readNativeAccountSecret(key, interaction)
	if errors.Is(err, mygo.ErrSecretNotFound) {
		return nil, accountsession.ErrNotFound
	}
	return value, err
}
func (nativeAccountSecrets) Delete(key string, interaction accountsession.Interaction) error {
	err := deleteNativeAccountSecret(key, interaction)
	if errors.Is(err, mygo.ErrSecretNotFound) {
		return accountsession.ErrNotFound
	}
	return err
}

type accountSessionClient interface {
	SetSession([]*http.Cookie, int, string) error
	AccountStatus(context.Context) (catalog.AccountStatus, error)
	Credentials() (catalog.SessionCredentials, bool)
	ClearSession()
}

func accountErrorMessageKey(err error) string {
	// An HTTP rejection can reflect a service or network restriction. It does
	// not establish that the transferred account session needs replacing.
	var httpError *catalog.HTTPError
	if errors.As(err, &httpError) {
		if key := catalogServiceErrorKey(err); key != "" {
			return key
		}
		return "nativeAccountError"
	}
	if errors.Is(err, accountsession.ErrSession) || errors.Is(err, accountsession.ErrExpired) ||
		errors.Is(err, catalog.ErrInvalidSession) || errors.Is(err, catalog.ErrSessionExpired) ||
		errors.Is(err, catalog.ErrAuthenticationRequired) {
		return "nativeAccountSessionError"
	}
	return "nativeAccountError"
}

func verifyAccountSession(ctx context.Context, candidate accountSessionClient, session accountsession.Session) (catalog.AccountStatus, catalog.SessionCredentials, error) {
	defer candidate.ClearSession()
	if err := ctx.Err(); err != nil {
		return catalog.AccountStatus{}, catalog.SessionCredentials{}, err
	}
	cookies, err := session.HTTPCookies(time.Now())
	if errors.Is(err, accountsession.ErrExpired) {
		// A known local expiration is explicit loss of authentication. Network
		// errors below remain errors and cannot downgrade membership.
		return catalog.AccountStatus{}, catalog.SessionCredentials{}, nil
	}
	if err != nil {
		return catalog.AccountStatus{}, catalog.SessionCredentials{}, err
	}
	if err = candidate.SetSession(cookies, *session.AccountIndex, session.OnBehalfOfUser); err != nil {
		return catalog.AccountStatus{}, catalog.SessionCredentials{}, err
	}
	status, err := candidate.AccountStatus(ctx)
	if ctx.Err() != nil {
		return catalog.AccountStatus{}, catalog.SessionCredentials{}, ctx.Err()
	}
	if err != nil {
		return catalog.AccountStatus{}, catalog.SessionCredentials{}, err
	}
	credentials, ok := candidate.Credentials()
	if status.LoggedIn && !ok {
		return catalog.AccountStatus{}, catalog.SessionCredentials{}, accountsession.ErrSession
	}
	return status, credentials, nil
}

type accountSessionStore interface {
	Load(accountsession.Interaction) (accountsession.Session, error)
	Delete(accountsession.Interaction) error
}

func restoreAccountSession(store accountSessionStore, interaction accountsession.Interaction) (accountsession.Session, error) {
	session, err := store.Load(interaction)
	if !errors.Is(err, accountsession.ErrExpired) {
		return session, err
	}
	// Delete this app's encrypted session and its key. A failed deletion remains
	// a storage failure, never an apparently successful anonymous restore.
	if store.Delete(interaction) != nil {
		return accountsession.Session{}, accountsession.ErrStorage
	}
	return accountsession.Session{}, accountsession.ErrNotFound
}

// Saved membership is verified before configuring any playback engine.
func (a *desktop) startAccountPolling() {
	s := &a.accountState
	if s.started {
		return
	}
	s.started = true
	s.revision = 1
	ctx, cancel := context.WithCancel(a.ctx)
	s.pollCancel = cancel
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.post(func() { a.checkAccount(true) })
			}
		}
	}()
	a.refreshAccount()
}
func (a *desktop) refreshAccount() {
	a.checkAccount(false)
}

func (s *accountState) refreshDue(now time.Time, periodic bool) bool {
	return (periodic || !s.ready || now.Sub(s.checkedAt) >= 5*time.Minute) && now.Sub(s.refreshAttempt) >= 30*time.Second
}

func (a *desktop) checkAccount(periodic bool) {
	s := &a.accountState
	if !s.started || a.accountBusy || s.login != nil {
		return
	}
	if !s.restored {
		// A deferred store read waits for an explicit retry: rereading can
		// raise the same system authorization prompt on every poll.
		if a.model.AccountRestore != accountRestoreDeferred {
			a.restoreAccount(accountsession.NoPrompt)
		}
		return
	}
	if s.session == nil && s.ready {
		return
	}
	if !s.refreshDue(time.Now(), periodic) {
		return
	}
	s.refreshAttempt = time.Now()
	a.updateAccount(s.session, false)
}
func (a *desktop) restoreAccount(interaction accountsession.Interaction) {
	s := &a.accountState
	if a.accountBusy {
		return
	}
	a.accountBusy = true
	a.beginAccountRestore()
	generation := a.accountGeneration
	ctx := s.flow.begin(a.ctx, generation)
	go func() {
		s.work.Lock()
		session, err := restoreAccountSession(s.store, interaction)
		var saved *catalog.Page
		scope := s.store.CacheScope()
		if err == nil {
			if page, ok := librarysnapshot.Load(a.librarySnapshotPath, scope); ok {
				saved = &page
			}
		} else if errors.Is(err, accountsession.ErrNotFound) {
			librarysnapshot.Remove(a.librarySnapshotPath)
		}
		s.work.Unlock()
		a.post(func() {
			accepted, flowErr := s.flow.finish(ctx, generation, a.accountGeneration, nil, func() error { return nil })
			if !accepted {
				return
			}
			a.accountBusy = false
			if flowErr != nil || (err != nil && !errors.Is(err, accountsession.ErrNotFound)) {
				a.deferAccountRestore()
				a.accountMessage("nativeAccountRestoreFailed")
				return
			}
			s.restored = true
			if err == nil {
				s.session = &session
				a.selectDownloads(scope, false)
				a.libraryScope, a.libraryPage = scope, saved
				a.restoreCachedLibrary()
			} else {
				a.model.AccountRestore = ""
			}
			a.updateAccount(s.session, false)
		})
	}()
}

// Only the account store and its snapshot are serialized. Neither the network
// nor a synchronous call to the UI may hold work: quit waits for snapshot writes.
func (a *desktop) updateAccount(session *accountsession.Session, newIdentity bool) {
	s := &a.accountState
	if a.accountBusy {
		return
	}
	a.accountBusy = true
	failureCategory := "refresh_failed"
	if newIdentity {
		a.accountGeneration++
		failureCategory = "session_failed"
	}
	generation := a.accountGeneration
	revision := s.revision
	if newIdentity || (s.fallback && session != nil) {
		revision++
	}
	ctx := s.flow.begin(a.ctx, generation)
	locale := language.ServiceLanguage(mygo.App.Locale())
	previousCredentials, hadCredentials := a.catalog.Credentials()
	a.invalidate()
	go func() {
		status := catalog.AccountStatus{}
		credentials := catalog.SessionCredentials{}
		var err error
		if session != nil {
			checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			status, credentials, err = verifyAccountSession(checkCtx, catalog.NewWithOptions(catalog.Options{Language: locale}), *session)
			cancel()
		}
		if err == nil && newIdentity && !status.LoggedIn {
			err = accountsession.ErrSession
		}
		s.work.Lock()
		if err == nil {
			err = ctx.Err()
		}
		errorKey := accountErrorMessageKey(err)
		if err == nil && newIdentity {
			err = s.store.Save(ctx, *session)
			if err != nil {
				errorKey = "nativeAccountStorageError"
			} else {
				librarysnapshot.Remove(a.librarySnapshotPath)
			}
		}
		verified := err == nil
		var storageErr error
		if err == nil && session != nil && !status.LoggedIn {
			revision++
			session = nil
			credentials = catalog.SessionCredentials{}
			storageErr = s.store.Delete(accountsession.NoPrompt)
			librarysnapshot.Remove(a.librarySnapshotPath)
			if storageErr != nil {
				errorKey = "nativeAccountStorageError"
			}
		}
		libraryScope := s.store.CacheScope()
		s.work.Unlock()

		var replay accountReplay
		next := player.AccountSession{LoggedIn: status.LoggedIn, MusicPremium: status.MusicPremium, Cookie: credentials.Cookie, AccountIndex: credentials.AccountIndex, OnBehalfOfUser: credentials.OnBehalfOfUser, Revision: revision}
		if err == nil {
			replay, err = a.beforeAccountConfigure(ctx, generation, next, newIdentity, libraryScope)
			if err == nil {
				err = a.configurePlayer(ctx, next)
			}
		}
		configured := err == nil
		if err == nil && storageErr != nil {
			err = storageErr
		}
		a.post(func() {
			accepted, flowErr := s.flow.finish(ctx, generation, a.accountGeneration, nil, func() error { return nil })
			if !accepted {
				return
			}
			a.accountBusy = false
			restoring := a.model.AccountRestore == accountRestoring || a.model.AccountRestore == accountRestoreSlow
			if flowErr != nil {
				if restoring {
					a.deferAccountRestore()
				}
				a.accountFailure("nativeAccountError", failureCategory)
				return
			}
			identityChanged := false
			if verified {
				s.checkedAt = time.Now()
				s.session, s.revision, s.restored, s.ready = session, revision, true, configured
				if configured {
					if status.LoggedIn {
						a.selectDownloads(libraryScope, newIdentity)
					}
					// Expired credentials pause remote transfers. Explicit sign-out and
					// account replacement own removal of the selected offline library.
					a.downloadsOnline(status.LoggedIn, libraryScope)
					s.configured = next
					s.fallback = false
				}
				a.model.AccountRestore = ""
				if session != nil && status.LoggedIn && (newIdentity || !hadCredentials || credentials != previousCredentials) {
					cookies, cookieErr := session.HTTPCookies(time.Now())
					if cookieErr == nil {
						cookieErr = a.catalog.SetSession(cookies, *session.AccountIndex, session.OnBehalfOfUser)
					}
					if cookieErr != nil {
						a.accountMessage(accountErrorMessageKey(cookieErr))
						return
					}
				} else if !status.LoggedIn {
					a.catalog.ClearSession()
				}
				identityChanged = a.model.SignedIn != status.LoggedIn || newIdentity || (!status.LoggedIn && a.model.LibraryCached)
				a.model.SignedIn, a.model.MusicPremium = status.LoggedIn, status.MusicPremium
				mygo.App.SetMenu(a.menu())
				if identityChanged {
					if !newIdentity {
						a.accountGeneration++
					}
					a.clearAccountContent()
					if a.model.Route == "downloads" {
						a.refreshDownloads()
					}
					if newIdentity || !status.LoggedIn {
						a.forgetLibrarySnapshot()
						a.libraryScope = libraryScope
					}
					if status.LoggedIn {
						a.restoreCachedLibrary()
						a.loadLibrary()
					}
				}
				if status.LoggedIn {
					a.loadAccountAvatar()
				}
			}
			if err != nil {
				if errors.Is(err, accountsession.ErrStorage) && !a.model.SignedIn {
					// A failed first save can leave only the persistent key. Offer
					// restore/clear actions even when there is no saved session yet.
					s.restored = false
					a.deferAccountRestore()
				}
				if restoring && !verified {
					// The saved session stays for the next refresh or an explicit
					// retry; public tracks must not wait for it meanwhile.
					a.deferAccountRestore()
				}
				a.accountRequestFailure(errorKey, failureCategory, newIdentity)
				return
			}
			category := "signed_out"
			if status.LoggedIn {
				category = "standard"
			}
			if status.MusicPremium {
				category = "premium"
			}
			recordAccountDiagnostic(a.diagnosticPath, category)
			a.clearAccountRequestFailure(newIdentity)
			// prepareAccountPlayback already invalidated only changed configurations.
			a.finishAccountPlayback(replay)
			if newIdentity {
				a.openRoute("library")
				a.show()
			} else if identityChanged && a.model.Route != "downloads" {
				if a.model.Route == "library" {
					a.openRoute("library")
				} else {
					a.openRoute("home")
				}
			} else {
				a.invalidate()
			}
		})
	}()
}

func (a *desktop) finishAccountPlayback(replay accountReplay) {
	if replay.pending && replay.generation == a.playGeneration {
		a.startTrackAt(replay.item, replay.position)
	} else if a.model.Playing {
		a.prepareNext()
	}
}

// accountRestoreSlowAfter is how long restoration may run before the view
// explains the wait and offers anonymous playback.
var accountRestoreSlowAfter = 12 * time.Second

func (a *desktop) beginAccountRestore() {
	s := &a.accountState
	recordAccountDiagnostic(a.diagnosticPath, "restoring")
	a.model.AccountRestore = accountRestoring
	s.restoreAttempt++
	attempt := s.restoreAttempt
	// The secret store can wait on a system authorization prompt that never
	// reports progress, so the wait itself becomes visible state.
	time.AfterFunc(accountRestoreSlowAfter, func() {
		a.post(func() {
			if s.restoreAttempt == attempt && a.model.AccountRestore == accountRestoring {
				recordAccountDiagnostic(a.diagnosticPath, "restore_slow")
				a.model.AccountRestore = accountRestoreSlow
			}
		})
	})
}

// skipAccountRestore stops waiting for a slow restoration. A late store read
// or verification is ignored; the saved session stays for an explicit retry.
func (a *desktop) skipAccountRestore() {
	s := &a.accountState
	if a.model.AccountRestore != accountRestoreSlow {
		return
	}
	s.flow.cancelPending()
	a.accountBusy = false
	// Supersede any configuration the abandoned flow may still send.
	s.revision++
	recordAccountDiagnostic(a.diagnosticPath, "restore_deferred")
	a.deferAccountRestore()
}

// retryAccountRestore rereads or reverifies the saved session on request.
func (a *desktop) retryAccountRestore() {
	s := &a.accountState
	if a.accountBusy || s.login != nil || a.model.AccountRestore != accountRestoreDeferred {
		return
	}
	a.clearAccountRequestFailure(false)
	if !s.restored {
		a.restoreAccount(accountsession.AllowPrompt)
		return
	}
	a.beginAccountRestore()
	a.updateAccount(s.session, false)
}

func (a *desktop) deferAccountRestore() {
	a.model.AccountRestore = accountRestoreDeferred
	a.useAnonymousPlayback()
}

// useAnonymousPlayback lets public tracks play while a saved account is not
// active instead of waiting for it. It never replaces a configured account.
func (a *desktop) useAnonymousPlayback() {
	s := &a.accountState
	if s.ready || s.fallback || a.player == nil {
		return
	}
	s.fallback = true
	generation, next := a.accountGeneration, player.AccountSession{Revision: s.revision}
	ctx, cancel := context.WithTimeout(a.ctx, 90*time.Second)
	go func() {
		defer cancel()
		// Not under s.work: a stalled store read can hold it. The player orders
		// this against later account changes by revision.
		replay, err := a.beforeAccountConfigure(ctx, generation, next, false, "")
		if err == nil {
			err = a.configurePlayer(ctx, next)
		}
		a.post(func() {
			if err != nil || !s.fallback || s.ready || s.revision != next.Revision || generation != a.accountGeneration {
				return
			}
			s.ready, s.configured = true, next
			a.downloadsOnline(false, "")
			if replay.pending && replay.generation == a.playGeneration {
				a.startTrackAt(replay.item, replay.position)
			}
		})
	}()
}

// configurePlayer hands an account session to the player. Without a player,
// as when the playback runtime is missing (which the view reports), there is
// nothing to configure: the account still serves the catalogue.
func (a *desktop) configurePlayer(ctx context.Context, session player.AccountSession) error {
	if a.player == nil {
		return nil
	}
	return a.player.SetAccount(ctx, session)
}

type accountReplay struct {
	item       catalog.Item
	position   time.Duration
	generation uint64
	pending    bool
}

// Coordinate a resolver change with the UI before SetAccount cancels an
// in-progress Load. Already decoded audio survives membership-only changes.
func (a *desktop) beforeAccountConfigure(ctx context.Context, generation uint64, next player.AccountSession, newIdentity bool, savedScope string) (accountReplay, error) {
	result := make(chan accountReplay, 1)
	a.post(func() {
		if ctx.Err() != nil || generation != a.accountGeneration {
			return
		}
		if newIdentity {
			// Revoke the old local source before switching the online resolver.
			a.selectDownloads(savedScope, true)
		}
		result <- a.prepareAccountPlayback(next, newIdentity)
	})
	select {
	case replay := <-result:
		return replay, nil
	case <-ctx.Done():
		return accountReplay{}, ctx.Err()
	}
}

func (a *desktop) prepareAccountPlayback(next player.AccountSession, newIdentity bool) accountReplay {
	// Reconnecting the same saved account must retain its paused restart
	// bookmark. Explicit sign-in and sign-out still clear the old queue.
	localPlayback := a.downloads.Has(a.model.Current.ID)
	identityChanged := newIdentity || (!localPlayback && (a.model.SignedIn && !next.LoggedIn || a.accountState.fallback && next.LoggedIn && !a.restoredTrack))
	if (newIdentity || (a.model.SignedIn && !next.LoggedIn)) && a.downloads != nil {
		a.downloads.Online(false)
	}
	changed := accountConfigurationChanged(a.accountState.configured, next, a.accountState.ready)
	replay := accountReplay{}
	if changed {
		if a.prepareCancel != nil {
			a.prepareCancel()
		}
		a.preparedID = ""
		if (a.loadPending && !localPlayback) || identityChanged {
			if a.loadPending && !identityChanged {
				replay.item = a.model.Current
				replay.position = time.Duration(a.model.Position * float64(time.Second))
				replay.pending = replay.item.ID != ""
			}
			if a.playCancel != nil {
				a.playCancel()
			}
			a.cancelSeek()
			a.cancelResume()
			a.playGeneration++
			a.loadPending = false
			a.model.PlaybackLoading = false
			replay.generation = a.playGeneration
		}
		if identityChanged {
			a.clearAccountPlayback()
		}
	}
	return replay
}

func accountConfigurationChanged(previous, next player.AccountSession, ready bool) bool {
	return !ready || previous != next
}
func (a *desktop) signIn() {
	s := &a.accountState
	if s.login != nil {
		_ = s.login.Focus()
		return
	}
	if a.accountBusy {
		return
	}
	a.clearAccountRequestFailure(true)
	a.clearAccountRequestFailure(false)
	a.accountBusy = true
	generation := a.accountGeneration
	ctx := s.flow.begin(a.ctx, generation)
	a.invalidate()
	go func() {
		s.work.Lock()
		err := s.store.PrepareLogin(ctx)
		s.work.Unlock()
		a.post(func() {
			accepted, flowErr := s.flow.finish(ctx, generation, a.accountGeneration, err, func() error {
				a.startAccountLogin()
				return nil
			})
			if !accepted {
				return
			}
			a.accountBusy = false
			if flowErr != nil {
				a.accountRequestFailure("nativeAccountStorageError", "session_failed", true)
				return
			}
		})
	}()
}

// Called only after secure storage is ready. Completing the login and saving
// its verified session cannot trigger another native secret-store operation.
func (a *desktop) startAccountLogin() {
	s := &a.accountState
	a.model.AccountNotice = ""
	ctx, cancel := context.WithCancel(a.ctx)
	login, err := accountlogin.Start(ctx, accountlogin.Options{Title: locales.LoginWindowTitle()})
	if err != nil {
		cancel()
		a.accountRequestFailure(loginErrorMessageKey(err), "failed", true)
		return
	}
	s.login, s.loginCancel = login, cancel
	s.loginWait.Add(1)
	go func() {
		session, err := login.Wait()
		// Quit waits for the child, never for a callback on the stopped UI loop.
		s.loginWait.Done()
		a.post(func() {
			if s.login != login {
				return
			}
			s.login, s.loginCancel = nil, nil
			cancel()
			if errors.Is(err, accountlogin.ErrCancelled) {
				a.accountLoginCancelled()
				return
			}
			if err != nil {
				a.accountRequestFailure(loginErrorMessageKey(err), "failed", true)
				return
			}
			a.updateAccount(&session, true)
		})
	}()
}

func (a *desktop) accountLoginCancelled() {
	a.clearAccountRequestFailure(true)
	a.model.AccountNotice = "nativeAccountLoginCancelled"
	recordAccountDiagnostic(a.diagnosticPath, "cancelled")
}

func loginErrorMessageKey(err error) string {
	switch {
	case errors.Is(err, accountlogin.ErrRuntimeMissing):
		return "nativeAccountLoginMissing"
	case errors.Is(err, accountlogin.ErrRuntimeOutdated):
		return "nativeAccountLoginOutdated"
	case errors.Is(err, accountlogin.ErrTimeout):
		return "nativeAccountLoginTimeout"
	default:
		return "nativeAccountLoginFailed"
	}
}

func (a *desktop) stopAccountLogin() {
	s := &a.accountState
	login, cancel := s.login, s.loginCancel
	s.login, s.loginCancel = nil, nil
	if cancel != nil {
		cancel()
	}
	if login != nil {
		login.Cancel()
	}
}

func (a *desktop) closeAccount() {
	a.accountGeneration++
	a.clearAccountAvatar()
	s := &a.accountState
	s.flow.cancelPending()
	if s.pollCancel != nil {
		s.pollCancel()
	}
	a.stopAccountLogin()
	s.session = nil
	s.configured = player.AccountSession{}
}
func (a *desktop) accountMessage(key string) {
	a.accountFailure(key, "session_failed")
}
func (a *desktop) accountFailure(key, category string) {
	recordAccountDiagnostic(a.diagnosticPath, category)
	a.setError(key)
	a.model.ErrorScope = errorAccount
	a.invalidate()
}

func (a *desktop) accountRequestFailure(key, category string, newIdentity bool) {
	a.accountFailure(key, category)
	a.model.ErrorScope = accountErrorScope(newIdentity)
}
func (a *desktop) clearAccountContent() {
	a.clearAccountAvatar()
	a.likedChanges = nil
	if a.likeCancel != nil {
		a.likeCancel()
	}
	if a.pageCancel != nil {
		a.pageCancel()
	}
	a.pageGeneration++
	a.clearReturnPage()
	a.beginPagePresentation()
	a.resetLibrary()
	a.model.Page = catalog.Page{}
	a.model.Loading = false
	a.model.Error = ""
	a.model.ErrorScope = ""
	a.history = nil
	a.historyIndex = -1
	a.model.CanBack, a.model.CanForward = false, false
}

func (a *desktop) clearAccountPlayback() {
	a.restoredTrack = false
	a.model.Queue = nil
	a.model.Current = catalog.Item{}
	a.queueIndex = -1
	a.queueGeneration++
	a.model.PlaybackError = ""
	a.model.clearLyrics("")
	a.model.Liked = false
	a.model.Position = 0
	a.model.Duration = 0
	a.model.Playing = false
	a.model.Video = false
	a.syncVideo()
	mygo.NowPlaying.Clear()
	a.savePlayback()
}
func (a *desktop) signOut() {
	if a.accountBusy || (!a.model.SignedIn && !nativeRestoreDeferred(&a.model)) {
		return
	}
	a.stopAccountLogin()
	// Busy while it asks, so a second sign-out can't ask again.
	a.accountBusy = true
	a.model.confirm = &nativeConfirmation{
		title:  a.tr("nativeSignOutTitle"),
		body:   a.tr("nativeSignOutConfirm"),
		action: a.tr("nativeSignOutButton"),
		run:    a.signOutConfirmed,
		cancel: func() { a.accountBusy = false },
	}
	a.invalidate()
}

// signOutConfirmed signs out once the listener has said so.
func (a *desktop) signOutConfirmed() {
	a.accountBusy = false
	a.stopAccountLogin()
	a.accountState.flow.cancelPending()
	a.accountGeneration++
	generation := a.accountGeneration
	s := &a.accountState
	s.revision++
	revision := s.revision
	s.session = nil
	s.restored = true
	s.ready = false
	a.model.AccountRestore = ""
	a.accountBusy = true
	if a.playCancel != nil {
		a.playCancel()
	}
	if a.prepareCancel != nil {
		a.prepareCancel()
	}
	a.cancelSeek()
	a.cancelResume()
	a.preparedID = ""
	a.playGeneration++
	a.loadPending = false
	a.model.PlaybackLoading = false
	a.catalog.ClearSession()
	a.model.SignedIn = false
	a.model.MusicPremium = false
	a.selectDownloads("guest", true)
	a.forgetLibrarySnapshot()
	a.clearAccountContent()
	a.clearAccountPlayback()
	mygo.App.SetMenu(a.menu())
	ctx := s.flow.begin(a.ctx, generation)
	go func() {
		s.work.Lock()
		storageErr := s.store.Delete(accountsession.AllowPrompt)
		librarysnapshot.Remove(a.librarySnapshotPath)
		s.work.Unlock()
		configureErr := a.configurePlayer(ctx, player.AccountSession{Revision: revision})
		a.post(func() {
			accepted, flowErr := s.flow.finish(ctx, generation, a.accountGeneration, nil, func() error { return nil })
			if !accepted {
				return
			}
			a.accountBusy = false
			s.ready = configureErr == nil && flowErr == nil
			if s.ready {
				a.downloadsOnline(false, "")
				s.configured = player.AccountSession{Revision: revision}
			}
			if storageErr != nil {
				// Keep the clear-local-data action available for a retry.
				a.model.AccountRestore = accountRestoreDeferred
				s.restored = false
				a.accountMessage("nativeAccountStorageError")
			} else if configureErr != nil || flowErr != nil {
				a.accountMessage("nativeAccountError")
			} else {
				recordAccountDiagnostic(a.diagnosticPath, "signed_out")
				a.model.Error = ""
				a.openRoute("home")
			}
		})
	}()
}
