package main

import (
	"bytes"
	"context"
	"embed"
	"image/png"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"ytmgo/internal/accountsession"
	"ytmgo/internal/audioquality"
	"ytmgo/internal/catalog"
	"ytmgo/internal/downloads"
	"ytmgo/internal/language"
	"ytmgo/internal/player"
	"ytmgo/internal/videoquality"
	"ytmgo/locales"
)

//go:embed locales/en.json resources/icon.png resources/tray.png
var assets embed.FS

type historyEntry struct {
	route, query string
	params       string
	page         catalog.Page
	likedChanges likedMusicChanges
	openedCover  nativeCollectionMatch
	needsReload  bool
}

// UI state belongs to the main thread. Workers deliver results through post;
// request generations prevent an old search or track from replacing a new one.
type desktop struct {
	window                          *mygo.Window
	tray                            *mygo.Tray
	prefs                           *Preferences
	shortcut                        *shortcutBinding
	languagePath                    string
	lyricsLayoutPath                string
	audioQualityPath                string
	videoQualityPath                string
	playbackPath                    string
	restoredTrack                   bool // shown paused until the first explicit play
	diagnosticPath                  string
	acceptanceProbe                 *acceptanceProbe
	homeArtworkQA                   *homeArtworkQA
	lastArtworkView                 artworkReturnView
	playbackErrorCategory           string
	playbackErrorDetails            player.FailureDetails
	nextProgressFrame               time.Time
	model                           UIModel
	catalog                         *catalog.Client
	player                          *player.Player
	downloads                       *downloads.Manager
	downloadRevision                downloads.Revision
	collectionDownloads             map[collectionLocation]string
	pendingCollections              int
	appIconOnce                     sync.Once
	appIconImage                    ui.ImageSource
	video                           *player.Video
	videoID                         string
	videoAvailableID                string // the track VideoAvailable was learned for
	fullScreenBefore                bool   // the window was full screen before the video took it
	videoFrame                      *ui.Bitmap
	videoFrameNumber                uint64
	videoActive                     atomic.Bool
	windowVisible                   bool
	powerPlaybackSuspended          bool
	powerGeneration                 uint64
	art                             *artworkCache
	artworkScale                    float64
	ctx                             context.Context
	cancel                          context.CancelFunc
	pageCancel, playCancel          context.CancelFunc
	prepareCancel                   context.CancelFunc
	seekCancel                      context.CancelFunc
	resumeCancel                    context.CancelFunc
	preparedID                      string
	preparedQuality                 audioquality.Quality
	likeCancel                      context.CancelFunc
	likedChanges                    likedMusicChanges // edits since the current Liked Music page was requested
	libraryRequest                  *libraryRequest
	librarySnapshotPath             string
	libraryScope                    string
	libraryPage                     *catalog.Page
	libraryWrites                   sync.WaitGroup
	libraryWriteRevision            atomic.Uint64
	pageGeneration, playGeneration  uint64
	accountGeneration               uint64
	accountState                    accountState
	queueGeneration, seekGeneration uint64
	likeGeneration                  uint64
	accountBusy                     bool
	videoGeneration                 atomic.Uint64
	loadPending                     bool
	queueIndex                      int
	queueOriginalOrder              []int // current row indices in the original, unshuffled order
	history                         []historyEntry
	historyIndex                    int
	returnPage                      *pageReturn
	browseParams                    string
	quitting, endedHandled          bool
	unmutedVolume                   float64
}

func main() {
	if handled, code := runUpdateCommand(); handled {
		os.Exit(code)
	}
	setupUpdater()
	// Keep the established storage locations while changing the display name.
	// MyGo otherwise derives user data, caches and logs from App.Name().
	storageName, displayName := "ytmgo", "ytmGO"
	if !mygo.App.IsPackaged() {
		storageName, displayName = storageName+" Dev", displayName+" Dev"
	}
	mygo.App.SetName(storageName)
	for _, kind := range []mygo.PathName{mygo.PathUserData, mygo.PathCache, mygo.PathLogs} {
		path, err := mygo.App.Path(kind)
		if err != nil {
			log.Fatal("ytmGO: application storage directory unavailable")
		}
		mygo.App.SetPath(kind, path)
	}
	mygo.App.SetName(displayName)
	if !mygo.App.RequestSingleInstanceLock() {
		return
	}
	dataDir, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		log.Fatal("ytmgo: application data directory unavailable")
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &desktop{ctx: ctx, cancel: cancel, prefs: &Preferences{path: filepath.Join(dataDir, "appearance")}, languagePath: filepath.Join(dataDir, "language"), queueIndex: -1, historyIndex: -1, unmutedVolume: 0.7}
	a.diagnosticPath = filepath.Join(dataDir, "native-diagnostics")
	a.acceptanceProbe = loadAcceptanceProbe(a.diagnosticPath, time.Now())
	a.accountState.store = &accountsession.Store{Secrets: nativeAccountSecrets{}, Path: filepath.Join(dataDir, "account", "session.enc")}
	a.librarySnapshotPath = filepath.Join(dataDir, "account", "library-snapshot.json")
	recordPlaybackDiagnostic(a.diagnosticPath, "audio", "ready")
	recordPlaybackDiagnostic(a.diagnosticPath, "video", "ready")
	a.model = UIModel{Route: "home", Appearance: a.prefs.Appearance(), Language: language.Load(a.languagePath), Volume: 0.7, Version: applicationBuildLabel()}
	a.lyricsLayoutPath = filepath.Join(dataDir, "lyrics-layout")
	a.model.LyricsExpanded = loadLyricsExpanded(a.lyricsLayoutPath)
	a.audioQualityPath = filepath.Join(dataDir, "audio-quality")
	a.model.AudioQuality = audioquality.Load(a.audioQualityPath)
	a.videoQualityPath = filepath.Join(dataDir, "video-quality")
	a.model.VideoQuality = videoquality.Load(a.videoQualityPath)
	a.playbackPath = filepath.Join(dataDir, "playback-session.json")
	a.restorePlayback()
	mygo.Theme.SetSource(mygo.ThemeSource(a.model.Appearance))
	mygo.App.SetLanguages(language.Supported...)
	a.applyLanguage()
	a.catalog = catalog.NewWithOptions(catalog.Options{Language: language.ServiceLanguage(mygo.App.Locale())})
	mygo.App.OnLocaleChanged(func(string) { a.localeChanged() })
	mygo.App.SetMenu(a.menu())
	mygo.App.OnActivate(func(bool) { a.show() })
	mygo.App.OnSecondInstance(func([]string, string) { a.show() })
	mygo.App.OnWindowAllClosed(func() {
		if runtime.GOOS != "darwin" && a.tray == nil {
			mygo.App.Quit()
		}
	})
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		a.quitting = true
		a.savePlayback()
		a.cancelResume()
		a.closeAccount()
		a.cancel()
	})
	mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
		// Keep the parent alive until cancellation has reaped every login child.
		// Its bounded kill timer cannot run after this process has exited.
		a.accountState.loginWait.Wait()
		a.libraryWrites.Wait()
		if a.downloads != nil {
			a.downloads.Close()
		}
		mygo.GlobalShortcut.UnregisterAll()
		mygo.NowPlaying.Clear()
		if a.video != nil {
			a.video.Close()
		}
		if a.player != nil {
			a.player.Close()
		}
	})
	mygo.App.WhenReady(func() {
		a.player, err = player.New()
		a.video, _ = player.NewVideo(a.player)
		if err != nil {
			a.setError("nativeRuntimeMissing")
		}
		if a.player != nil {
			a.player.SetAudioQuality(a.model.AudioQuality)
			a.player.SetVolume(a.model.Volume)
			if a.restoredTrack {
				a.publishPausedTrack()
			}
		}
		mygo.NowPlaying.OnCommand(func(cmd mygo.MediaCommand, pos time.Duration) {
			if a.player == nil {
				return
			}
			switch cmd {
			case mygo.MediaPlay:
				a.resume()
			case mygo.MediaPause:
				a.pause()
			case mygo.MediaNext:
				a.next()
			case mygo.MediaPrevious:
				a.previous()
			case mygo.MediaSeek:
				a.seek(pos.Seconds())
			}
			a.invalidate()
		})
		mygo.Power.OnSuspend(a.suspendForPower)
		mygo.Power.OnResume(a.resumeAfterPower)
		a.art = newArtworkCache(a.ctx, func() {
			a.invalidate()
		})
		if dir, err := mygo.App.Path(mygo.PathCache); err == nil {
			a.art.disk = &artworkDisk{dir: filepath.Join(dir, "artwork-v1")}
		}
		a.initDownloads(dataDir)
		titleBar, titleBarHeight := mainWindowTitleBar(runtime.GOOS)
		a.window = mygo.NewWindow(mygo.WindowOptions{Title: locales.AppName(), Width: 1440, Height: 940, MinWidth: 380, MinHeight: 640, StateKey: "native-main", TitleBarStyle: titleBar, TitleBarHeight: titleBarHeight, BackgroundColor: "light-dark(#e7e7ea, #050506)", Content: ui.View(a.view)})
		a.updateArtworkScale()
		a.window.OnMove(a.updateArtworkScale)
		a.window.OnResize(a.updateArtworkScale)
		mygo.Screen.OnDisplaysChanged(a.updateArtworkScale)
		a.windowVisible = true
		showWindowContent := func() {
			wasVisible := a.windowVisible
			a.windowVisible = true
			a.syncVideo()
			if !wasVisible && a.model.restorePageViewport != nil {
				a.invalidate()
			}
		}
		a.window.OnHide(func() { a.cancelShortcut(); a.windowVisible = false; a.syncVideo() })
		a.window.OnShow(showWindowContent)
		a.window.OnMinimize(func() { a.cancelShortcut(); a.windowVisible = false; a.syncVideo() })
		a.window.OnRestore(showWindowContent)
		// Leaving full screen any way (the window's button, the system's
		// shortcut) ends the video's full screen view with it.
		a.window.OnLeaveFullScreen(func() {
			if a.model.VideoFullScreen {
				a.model.VideoFullScreen = false
				a.invalidate()
			}
		})
		a.window.OnFocus(func() { a.refreshAccount() })
		a.window.OnBlur(a.cancelShortcut)
		a.window.OnClose(func(e *mygo.CloseEvent) {
			if !a.quitting && (runtime.GOOS == "darwin" || a.tray != nil) {
				e.PreventDefault()
				a.window.Hide()
			}
		})
		icon, _ := assets.ReadFile("resources/tray.png")
		a.tray, err = mygo.NewTray(mygo.TrayOptions{ID: "si.kyun.ytmgo.player", Icon: icon, IconIsTemplate: true, ToolTip: locales.AppName(), Menu: a.trayMenu()})
		if err != nil {
			log.Print("ytmgo: tray unavailable")
		}
		a.initGlobalShortcut(filepath.Join(dataDir, "global-shortcut"))
		a.navigate("home")
		a.startAccountPolling()
		a.startHomeArtworkQA()
		if a.player != nil {
			go a.watchPlayback()
			if a.acceptanceProbe != nil {
				go a.samplePlayback()
			}
		}
		if a.downloads != nil {
			go a.watchDownloads()
		}
		go a.watchVideo()
	})
	if err = mygo.App.Run(); err != nil {
		a.cancel()
		a.stopAccountLogin()
		a.accountState.loginWait.Wait()
		log.Fatal("ytmgo: desktop runtime could not start")
	}
}

func (a *desktop) post(fn func()) {
	if a.ctx.Err() != nil {
		return
	}
	mygo.RunOnMain(func() {
		if a.ctx.Err() == nil {
			fn()
			a.invalidate()
		}
	})
}

func (a *desktop) show() {
	// Reopening ytmgo must recover an existing login window, including an
	// unfinished second-factor step, in addition to the helper's own Dock entry.
	if a.accountState.login != nil && a.accountState.login.Focus() == nil {
		return
	}
	if a.window != nil && !a.window.IsDestroyed() {
		a.window.Show()
		a.window.Restore()
		a.window.Focus()
	}
}

func (a *desktop) updateArtworkScale() {
	scale := mygo.Screen.DisplayMatching(a.window.Bounds()).ScaleFactor
	if scale > 0 && scale != a.artworkScale {
		a.artworkScale = scale
		a.invalidate()
	}
}

func (a *desktop) view(c *ui.Context) {
	if a.windowVisible && a.model.Playing && !a.loadPending && a.player != nil {
		now := c.Now()
		if !now.Before(a.nextProgressFrame) {
			a.model.Position = a.player.Snapshot().Position.Seconds()
			a.nextProgressFrame = now.Add(350 * time.Millisecond)
		}
		c.After(a.nextProgressFrame.Sub(now))
	}
	frame := a.art.beginFrame()
	actions := a.actions(&frame)
	a.prepareHomeArtworkQA(c, &actions)
	nativeView(c, &a.model, actions)
	a.prefetchNextCover(&frame)
	if frame.submit() {
		c.Invalidate()
	}
	a.syncVideo()
}

func (a *desktop) prefetchNextCover(frame *artworkFrame) {
	if frame.playerEdge > 0 && a.preparedID != "" {
		next := nextPreparedTrack(a.model.Queue, a.queueIndex, a.model.Repeat)
		if next.ID == a.preparedID && next.Artwork != "" &&
			frame.key(next.Artwork, frame.playerEdge, artPrefetch) != frame.key(a.model.Current.Artwork, frame.playerEdge, artPlayer) {
			frame.get(next.Artwork, frame.playerEdge, artPrefetch)
		}
	}
}

func (a *desktop) actions(frame *artworkFrame) ViewActions {
	actions := ViewActions{artworkScale: a.artworkScale, artworkPeek: frame.peek, artworkReplayed: frame.replayed, artworkRevision: frame.covers.Revocation(), LyricsClock: a.lyricsClock, BeginShortcut: a.beginShortcut, CancelShortcut: a.cancelShortcut, SetShortcut: a.setShortcut, Tr: a.tr, TrArgs: a.trArgs, Navigate: a.navigate, Search: a.search, Open: a.openItem, Play: a.playItem, QueueAppend: a.appendQueue, QueueRemove: a.removeFromQueue, PlayQueue: a.playQueue, LoadMore: a.loadMore, Video: a.setVideo, FullScreen: a.setVideoFullScreen, SetAudioQuality: a.setAudioQuality, SetVideoQuality: a.setVideoQuality, SetLyricsExpanded: a.setLyricsExpanded, RetryPlayback: a.retryPlayback, Toggle: a.toggle, Next: a.next, Previous: a.previous, Like: a.like, Shuffle: a.shuffle, Repeat: a.repeat, Mute: a.mute, Back: func() { a.travel(-1) }, Forward: func() { a.travel(1) }, Reload: a.reload, RetryLibrary: a.retryLibrary, Account: a.signIn, SignOut: a.signOut, RestoreAccount: a.retryAccountRestore, SkipRestore: a.skipAccountRestore, Seek: a.seek, Volume: a.volume, Appearance: a.setAppearance, Language: a.setLanguage, Artwork: frame.get, ArtworkTint: frame.tint}
	actions.AppIcon = a.appIcon()
	if isCollectionRoute(a.model.Route) {
		actions.PlayCollectionRow = a.playCollectionRow
	}
	actions.artworkReturnView = &a.lastArtworkView
	actions.pageReturnPainted = a.finishPageReturn
	if a.downloads != nil {
		actions.Download = a.downloadItem
		actions.DownloadCollection = a.downloadPage
		actions.collectionDownloadNotice = a.collectionDownloads[a.currentCollectionLocation()]
		actions.DownloadPause = a.pauseDownload
		// A menu may outlive the library it was opened on.
		revision := a.downloadRevision
		actions.DownloadRemove = func(ids ...string) { a.removeDownloads(revision, ids) }
		actions.DownloadRemoveAll = a.confirmRemoveAllDownloads
		actions.DownloadMany = a.enqueueDownloads
	}
	if style, _ := mainWindowTitleBar(runtime.GOOS); style == mygo.TitleBarHidden {
		actions.AppMenu = a.appMenu
	}
	return actions
}

func (a *desktop) watchPlayback() {
	watchPlaybackChanges(a.ctx, a.player.Changes(), func() player.State {
		var state player.State
		a.post(func() {
			state = a.player.Snapshot()
			a.applyPlaybackState(state)
		})
		return state
	})
}

// The native mixer wakes us at the track boundary. Only an active session
// needs a watchdog for missed notifications or an audio device failure.
func watchPlaybackChanges(ctx context.Context, changes <-chan struct{}, refresh func() player.State) {
	var watchdog <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-changes:
		case <-watchdog:
		}
		state := refresh()
		watchdog = nil
		if state.Playing || state.Loading {
			watchdog = time.After(5 * time.Second)
		}
	}
}

// Run on the UI thread. Native events and the watchdog both read the current
// session; foreground completions reconcile again after releasing their guard.
func (a *desktop) applyPlaybackState(state player.State) {
	if a.loadPending || a.restoredTrack || a.model.Current.ID == "" {
		return
	}
	a.learnVideo(state)
	a.model.Playing, a.model.PlaybackLoading = state.Playing, state.Loading
	a.model.Position = state.Position.Seconds()
	if state.Duration > 0 {
		a.model.Duration = state.Duration.Seconds()
	}
	if state.Error != "" {
		if a.playbackErrorCategory != state.Error || a.playbackErrorDetails != state.ErrorDetails {
			recordPlaybackDiagnostic(a.diagnosticPath, "audio", state.Error, state.ErrorDetails)
			a.playbackErrorCategory, a.playbackErrorDetails = state.Error, state.ErrorDetails
		}
		a.playbackFailure(state)
	} else if state.Playing && !state.Loading {
		a.model.PlaybackError = ""
		if a.playbackErrorCategory != "" {
			recordPlaybackDiagnostic(a.diagnosticPath, "audio", "ready")
			a.playbackErrorCategory, a.playbackErrorDetails = "", player.FailureDetails{}
		}
	}
	playState := mygo.PlaybackPaused
	if state.Playing {
		playState = mygo.PlaybackPlaying
	}
	mygo.NowPlaying.SetPlayback(playState, state.Position)
	if state.Ended && state.Error == "" && !a.endedHandled &&
		a.seekCancel == nil && a.resumeCancel == nil && !a.powerPlaybackSuspended {
		a.endedHandled = true
		if a.model.Repeat == 2 {
			a.resume()
		} else {
			a.next()
		}
	}
}

func (a *desktop) menuItem(label, shortcut string, fn func()) *mygo.MenuItem {
	return &mygo.MenuItem{Label: label, Accelerator: shortcut, Click: func(*mygo.MenuItem, *mygo.Window) {
		if a.model.ShortcutRecording && shortcut != "" {
			a.cancelShortcut()
			a.model.ShortcutError = "nativeShortcutReserved"
			a.invalidate()
			return
		}
		fn()
	}}
}

func (a *desktop) menu() *mygo.Menu {
	return a.menuWithUpdates(updateMenuItem)
}

func (a *desktop) menuWithUpdates(newUpdateItem func() *mygo.MenuItem) *mygo.Menu {
	return mygo.NewMenu([]*mygo.MenuItem{
		applicationMenuWithUpdates(newUpdateItem, a.showAbout),
		{Label: locales.MenuFile(), Submenu: []*mygo.MenuItem{a.menuItem(locales.MenuShowApp(), "CmdOrCtrl+1", a.show), {Role: mygo.RoleClose}, mygo.Separator(), {Role: mygo.RoleQuit}}},
		{Role: mygo.RoleEditMenu},
		{Label: locales.MenuPlayback(), Submenu: []*mygo.MenuItem{
			a.menuItem(locales.MenuPlayPause(), "CmdOrCtrl+P", a.toggle), a.menuItem(locales.MenuNext(), "CmdOrCtrl+Right", a.next), a.menuItem(locales.MenuPrevious(), "CmdOrCtrl+Left", a.previous), mygo.Separator(), a.menuItem(locales.MenuLike(), "", a.like), a.menuItem(locales.MenuVolumeUp(), "CmdOrCtrl+Up", func() { a.volume(a.model.Volume + 0.05) }), a.menuItem(locales.MenuVolumeDown(), "CmdOrCtrl+Down", func() { a.volume(a.model.Volume - 0.05) }), a.menuItem(locales.MenuMute(), "CmdOrCtrl+Shift+M", a.mute)}},
		{Label: locales.MenuView(), Submenu: []*mygo.MenuItem{
			a.menuItem(locales.MenuHome(), "CmdOrCtrl+Shift+H", func() { a.navigate("home") }), a.menuItem(locales.MenuExplore(), "", func() { a.navigate("explore") }), a.menuItem(locales.MenuLibrary(), "CmdOrCtrl+L", func() { a.model.showLibrary = true; a.show(); a.invalidate() }), mygo.Separator(), a.menuItem(locales.MenuPanel(), "CmdOrCtrl+J", func() { a.model.Panel = !a.model.Panel; a.invalidate() }), a.menuItem(locales.MenuLyrics(), "", func() { a.model.Panel = true; a.model.PanelTab = "lyrics"; a.invalidate() }), a.menuItem(locales.MenuImmersive(), "CmdOrCtrl+Shift+F", func() { a.model.Immersive = !a.model.Immersive; a.invalidate() }), a.menuItem(locales.MenuSidebar(), "CmdOrCtrl+B", func() { a.model.SidebarCollapsed = !a.model.SidebarCollapsed; a.invalidate() }), {Label: locales.MenuLanguage(), Submenu: a.languageMenu()}, {Role: mygo.RoleToggleFullScreen}}},
		{Role: mygo.RoleWindowMenu},
		{Label: locales.MenuAccount(), Submenu: a.accountMenuItems()},
		helpMenuWithUpdates([]*mygo.MenuItem{a.menuItem(locales.MenuShortcuts(), "CmdOrCtrl+/", func() { a.model.Shortcuts = true; a.invalidate() }), a.menuItem(locales.MenuAbout(), "", a.showAbout)}, newUpdateItem),
	})
}

// appIcon is the app icon, decoded once, for About.
func (a *desktop) appIcon() ui.ImageSource {
	a.appIconOnce.Do(func() {
		data, err := assets.ReadFile("resources/icon.png")
		if err != nil {
			return
		}
		if img, err := png.Decode(bytes.NewReader(data)); err == nil {
			a.appIconImage = ui.NewBitmap(img)
		}
	})
	return a.appIconImage
}

// showAbout opens About ytmGO in the window (nativeAbout).
func (a *desktop) showAbout() {
	a.show()
	a.model.About = true
	a.invalidate()
}

func (a *desktop) accountMenuItems() []*mygo.MenuItem {
	items := []*mygo.MenuItem{a.menuItem(locales.MenuSignIn(), "", a.signIn)}
	if a.model.SignedIn {
		items = append(items, a.menuItem(locales.MenuSignOut(), "", a.signOut))
	}
	return items
}

func (a *desktop) invalidate() {
	if a.window != nil {
		a.window.Invalidate()
	}
}
func (a *desktop) trayMenu() *mygo.Menu {
	return mygo.NewMenu([]*mygo.MenuItem{a.menuItem(locales.TrayOpen(), "", a.show), mygo.Separator(), a.menuItem(locales.MenuPlayPause(), "", a.toggle), a.menuItem(locales.MenuNext(), "", a.next), a.menuItem(locales.MenuPrevious(), "", a.previous), mygo.Separator(), a.menuItem(locales.TrayQuit(), "", func() { mygo.App.Quit() })})
}
