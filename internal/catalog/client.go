// Package catalog provides the native client's YouTube Music catalog.
// Requests use the current WEB_REMIX protocol. Responses are reduced to public
// display metadata; upstream bodies, cookies and playback URLs are never logged.
package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"ytmgo/internal/netproxy"
)

var defaultTransport = sync.OnceValue(func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = netproxy.Proxy
	return transport
})

const (
	serviceOrigin = "https://music.youtube.com"
	// Matches the bundled youtubei.js YTMUSIC WEB_REMIX client contract.
	musicClientVersion       = "1.20250219.01.00"
	requestTimeout           = 20 * time.Second
	maxResponseBytes   int64 = 8 << 20
	maxItems                 = 500
	maxCacheEntries          = 128
)

var (
	ErrEmptyQuery               = errors.New("enter a search query")
	ErrQueryTooLong             = errors.New("search query exceeds 200 characters")
	ErrInvalidID                = errors.New("invalid YouTube Music item")
	ErrUnavailable              = errors.New("YouTube Music is unavailable")
	ErrInvalidResponse          = errors.New("YouTube Music returned an unsupported response")
	ErrStalledContinuation      = fmt.Errorf("%w: pagination stopped progressing", ErrInvalidResponse)
	ErrResponseTooLarge         = errors.New("YouTube Music response exceeded the size limit")
	ErrNoLyrics                 = errors.New("lyrics are not available for this track")
	ErrExpiredContinuation      = errors.New("this page has expired; refresh to load more")
	ErrAuthenticationRequired   = errors.New("sign in to YouTube Music to use your library")
	ErrInvalidSession           = errors.New("YouTube Music sign-in is incomplete")
	ErrSessionChanged           = errors.New("catalog_session_changed")
	ErrSessionExpired           = errors.New("catalog_session_expired")
	ErrAccountStatusUnavailable = errors.New("catalog_account_status_unavailable")
	videoIDPattern              = regexp.MustCompile(`^[a-zA-Z0-9_-]{11}$`)
	browseIDPattern             = regexp.MustCompile(`^[a-zA-Z0-9_.=-]{1,512}$`)
	browseParamsPattern         = regexp.MustCompile(`^[a-zA-Z0-9_+=%/.-]*$`)
	languagePattern             = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z]{2,8})?$`)
	regionPattern               = regexp.MustCompile(`^[A-Z]{2}$`)
)

// Item is either playable (ID is a video ID) or browseable (BrowseID is set).
// Kind is song, video, album, artist, playlist, podcast, episode, or browse.
type Item struct {
	ID           string        `json:"id,omitempty"`
	Title        string        `json:"title"`
	Artist       string        `json:"artist,omitempty"`
	Album        string        `json:"album,omitempty"`
	Artwork      string        `json:"artwork,omitempty"`
	Duration     time.Duration `json:"duration,omitempty"`
	Kind         string        `json:"kind"`
	BrowseID     string        `json:"browseId,omitempty"`
	BrowseParams string        `json:"browseParams,omitempty"`
	Liked        bool          `json:"liked,omitempty"`
	LikeKnown    bool          `json:"likeKnown,omitempty"`
}

// PlaybackMetadata keeps the public track fields needed by a local queue.
func (it Item) PlaybackMetadata() Item {
	if !videoIDPattern.MatchString(it.ID) {
		return Item{}
	}
	return Item{ID: it.ID, Title: it.Title, Artist: it.Artist, Album: it.Album,
		Artwork: safeArtwork(it.Artwork), Duration: max(0, it.Duration), Kind: it.Kind}
}

// LibraryMetadata is the bounded display metadata that may survive a restart.
// Rating state is refreshed on use rather than restored as authoritative.
func (it Item) LibraryMetadata() Item {
	if it.ID != "" && !videoIDPattern.MatchString(it.ID) || it.BrowseID != "" && !browseIDPattern.MatchString(it.BrowseID) || it.ID == "" && it.BrowseID == "" ||
		len(it.Title) > 4096 || len(it.Artist) > 4096 || len(it.Album) > 4096 || len(it.BrowseParams) > 8192 || !browseParamsPattern.MatchString(it.BrowseParams) ||
		it.Duration < 0 || it.Duration > 24*time.Hour {
		return Item{}
	}
	switch it.Kind {
	case "", "song", "video", "album", "artist", "playlist", "podcast", "episode", "browse":
	default:
		return Item{}
	}
	it.Artwork = safeArtwork(it.Artwork)
	it.Liked, it.LikeKnown = false, false
	return it
}

// PlaylistSection distinguishes a collection's own tracks from related shelves.
type PlaylistSection uint8

const (
	PlaylistSectionUnknown PlaylistSection = iota
	PlaylistSectionTracks
	PlaylistSectionExtras
)

type Shelf struct {
	Title           string          `json:"title"`
	Items           []Item          `json:"items"`
	PlaylistSection PlaylistSection `json:"-"`
}

// Items contains the flattened, deduplicated page contents. Shelves preserves
// the service's grouping and item order. Continuation is an opaque local handle,
// valid only on the originating Client for 30 minutes; it is not an API token.
type Page struct {
	Title        string  `json:"title"`
	Creator      string  `json:"creator,omitempty"`
	Subtitle     string  `json:"subtitle,omitempty"`
	Artwork      string  `json:"artwork,omitempty"`
	Shelves      []Shelf `json:"shelves"`
	Items        []Item  `json:"items"`
	Continuation string  `json:"continuation,omitempty"`

	// The next cursor may belong to recommendations after the last track.
	ContinuationSection PlaylistSection `json:"-"`
	// A separate full collection read can finish before browsing reaches
	// the last track. The ordered IDs are local to that page visit.
	CompleteTrackIDs []string `json:"-"`
}

// HTTPError contains only the operation, status and a fixed redirect category,
// never upstream response text, headers or URLs.
type HTTPError struct {
	Stage      string
	StatusCode int
	Redirect   string
}

// TransportError discards the dependency error entirely: net/http errors may
// embed credential-bearing URLs. Only a fixed category and API stage survive.
type TransportError struct{ Stage, Category string }

func (e *TransportError) Error() string { return e.Category }
func (e *TransportError) Unwrap() error { return ErrUnavailable }

func transportFailure(stage string, err error) error {
	category := "catalog_connection_failed"
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout() {
		category = "catalog_network_timeout"
	} else if errors.Is(err, io.ErrUnexpectedEOF) {
		category = "catalog_response_truncated"
	}
	return &TransportError{Stage: stage, Category: category}
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("YouTube Music %s returned HTTP %d", e.Stage, e.StatusCode)
}
func (e *HTTPError) Unwrap() error {
	if e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden {
		return ErrAuthenticationRequired
	}
	return ErrUnavailable
}

// Options permits an explicitly supplied transport (for example an application
// proxy) and locale. The client is copied; its cookie jar and redirects are
// disabled. Account cookies must be supplied explicitly with SetSession.
type Options struct {
	HTTPClient *http.Client
	Language   string
	Region     string
}

type continuation struct {
	endpoint, title string
	cursor          pageCursor
	visitorData     string
	payload         map[string]any
	album           *albumMetadata
	deferred        *continuation
	expires         time.Time
}
type lyricsReference struct {
	browseID string
	expires  time.Time
}

type Client struct {
	http                     *http.Client
	origin, language, region string
	mu                       sync.RWMutex
	continuations            map[string]continuation
	lyrics                   map[string]lyricsReference
	session                  *accountSession
	sessionGeneration        uint64
	pages                    responseCache[Page]
	queues                   responseCache[queueResult]
	lyricResults             responseCache[LyricsResult]
}

func New() *Client { return NewWithOptions(Options{}) }

// SetLanguage invalidates cached/in-flight display metadata without replacing
// the account session or interrupting playback.
func (c *Client) SetLanguage(language string) {
	if !languagePattern.MatchString(language) {
		language = "en"
	}
	c.mu.Lock()
	if c.language == language {
		c.mu.Unlock()
		return
	}
	c.language = language
	c.resetResponsesLocked()
	clear(c.lyrics)
	clear(c.continuations)
	c.mu.Unlock()
}

func NewWithOptions(options Options) *Client {
	client := &http.Client{}
	if options.HTTPClient != nil {
		*client = *options.HTTPClient
	} else {
		client.Transport = defaultTransport()
	}
	if client.Timeout <= 0 || client.Timeout > requestTimeout {
		client.Timeout = requestTimeout
	}
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	language, region := options.Language, options.Region
	if !languagePattern.MatchString(language) {
		language = "en"
	}
	if !regionPattern.MatchString(region) {
		region = "US"
	}
	return &Client{http: client, origin: serviceOrigin, language: language, region: region,
		continuations: make(map[string]continuation), lyrics: make(map[string]lyricsReference)}
}

func (c *Client) Search(ctx context.Context, query string) (Page, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return Page{}, ErrEmptyQuery
	}
	if !utf8.ValidString(query) || utf8.RuneCountInString(query) > 200 {
		return Page{}, ErrQueryTooLong
	}
	return c.page(ctx, "search", map[string]any{"query": query}, query)
}

func (c *Client) Home(ctx context.Context) (Page, error) {
	for attempt := 0; ; attempt++ {
		page, err := c.page(ctx, "browse", map[string]any{"browseId": "FEmusic_home"}, "Home")
		if !errors.Is(err, ErrInvalidResponse) || attempt == 1 || ctx.Err() != nil {
			return page, err
		}
		// The service occasionally returns an empty Home on a cold request.
		// Retry once on a fresh connection; never cache it as search results.
		c.http.CloseIdleConnections()
		ctx = Refresh(ctx)
	}
}
func (c *Client) Explore(ctx context.Context) (Page, error) {
	return c.page(ctx, "browse", map[string]any{"browseId": "FEmusic_explore"}, "Explore")
}

func (c *Client) Browse(ctx context.Context, id string) (Page, error) {
	return c.BrowseWithParams(ctx, id, "")
}

func (c *Client) BrowseWithParams(ctx context.Context, id, params string) (Page, error) {
	payload, err := browsePayload(id, params)
	if err != nil {
		return Page{}, err
	}
	return c.page(ctx, "browse", payload, "")
}

func browsePayload(id, params string) (map[string]any, error) {
	if !browseIDPattern.MatchString(id) || len(params) > 8192 || !browseParamsPattern.MatchString(params) {
		return nil, ErrInvalidID
	}
	payload := map[string]any{"browseId": id}
	if params != "" {
		payload["params"] = params
	}
	return payload, nil
}

func (c *Client) Library(ctx context.Context) (Page, error) {
	ctx, scope, err := c.operation(ctx)
	if err != nil {
		return Page{}, err
	}
	if scope.session == nil {
		return Page{}, ErrAuthenticationRequired
	}
	return c.page(ctx, "browse", map[string]any{"browseId": "FEmusic_library_landing"}, "Library")
}

func (c *Client) Continue(ctx context.Context, handle string) (Page, error) {
	ctx, _, err := c.operation(ctx)
	if err != nil {
		return Page{}, err
	}
	c.mu.RLock()
	entry, ok := c.continuations[handle]
	c.mu.RUnlock()
	if !ok || time.Now().After(entry.expires) {
		return Page{}, ErrExpiredContinuation
	}
	payload := entry.payload
	if !entry.cursor.query {
		payload = map[string]any{"continuation": entry.cursor.token}
	}
	return c.loadPage(ctx, entry.endpoint, payload, entry.title, entry.cursor, entry.visitorData, entry.album, entry.deferred, false)
}

func (c *Client) page(ctx context.Context, endpoint string, payload map[string]any, title string) (Page, error) {
	var album *albumMetadata
	id := textAt(payload, "browseId")
	if endpoint == "browse" && strings.HasPrefix(id, "MPRE") {
		album = &albumMetadata{}
	}
	key, _ := json.Marshal(payload)
	page, err := memoized(c, ctx, &c.pages, endpoint+":"+string(key), 2*time.Minute, 8<<20, pageBytes, func(work context.Context) (Page, error) {
		return c.loadPage(work, endpoint, payload, title, pageCursor{}, "", album, nil, IsCollectionID(id))
	})
	if err == nil && page.Continuation != "" {
		c.mu.RLock()
		_, valid := c.continuations[page.Continuation]
		c.mu.RUnlock()
		if !valid {
			return c.page(Refresh(ctx), endpoint, payload, title)
		}
	}
	return clonePage(page), err
}

func (c *Client) loadPage(ctx context.Context, endpoint string, payload map[string]any, title string, cursor pageCursor, visitorData string, album *albumMetadata, deferred *continuation, collectionRoot bool) (Page, error) {
	ctx, scope, err := c.operation(ctx)
	if err != nil {
		return Page{}, err
	}
	options := requestOptions{visitorData: visitorData}
	if cursor.query {
		options.queryContinuation = cursor.token
	}
	response, err := c.apiRequestWithOptions(ctx, endpoint, payload, options)
	if err != nil {
		return Page{}, err
	}
	page, token, err := parsePageForStream(response, collectionRoot, cursor.section)
	if err != nil {
		return Page{}, err
	}
	if cursor.token == "" && textAt(payload, "browseId") == "FEmusic_home" && len(page.Items) == 0 && len(page.Shelves) == 0 {
		return Page{}, ErrInvalidResponse
	}
	if page.Title == "" {
		page.Title = title
	}
	if album != nil {
		// Never mutate a context already shared by a remembered cursor.
		completed := completeAlbumTracks(&page, *album)
		album = &completed
	}
	if token.token != "" {
		// Continuations are bound to the visitor that produced the page. Keep
		// this opaque value with its local handle, not in global client state:
		// concurrent Home/Search requests can return different visitor IDs.
		if visitor := textAt(response, "responseContext", "visitorData"); validVisitorData(visitor) {
			visitorData = visitor
		}
		if token.deferred != nil {
			// Freeze the outer cursor's original request and visitor. Later
			// track pages may use a different body and refresh their visitor.
			deferred = &continuation{endpoint: endpoint, cursor: *token.deferred, title: page.Title, payload: payload, visitorData: visitorData, deferred: deferred}
			token.deferred = nil
		}
		if token.section != PlaylistSectionTracks {
			album = nil
		}
		deferred = &continuation{endpoint: endpoint, cursor: token, title: page.Title, payload: payload, visitorData: visitorData, album: album, deferred: deferred}
	}
	// Exhausting the main track stream exposes the saved outer stream through
	// the same opaque handle API. Failed requests leave the old handle usable.
	if deferred != nil {
		next := *deferred
		if err := next.cursor.follow(cursor, page); err != nil {
			return Page{}, err
		}
		page.ContinuationSection = next.cursor.section
		page.Continuation, err = c.rememberContinuation(scope, next)
		if err != nil {
			return Page{}, err
		}
	}
	if err := c.scopeError(scope); err != nil {
		return Page{}, err
	}
	return page, nil
}

func (c *Client) Queue(ctx context.Context, videoID string) ([]Item, error) {
	if !videoIDPattern.MatchString(videoID) {
		return nil, ErrInvalidID
	}
	ctx, scope, err := c.operation(ctx)
	if err != nil {
		return nil, err
	}
	result, err := memoized(c, ctx, &c.queues, videoID, 30*time.Second, 4<<20, func(q queueResult) int { return itemsBytes(q.items) + len(q.lyrics) }, func(work context.Context) (queueResult, error) {
		items, lyrics, err := c.watchQueue(work, videoID)
		return queueResult{items, lyrics}, err
	})
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if err := c.scopeErrorLocked(scope); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	if len(c.lyrics) >= maxCacheEntries {
		clear(c.lyrics)
	}
	c.lyrics[videoID] = lyricsReference{browseID: result.lyrics, expires: time.Now().Add(10 * time.Minute)}
	c.mu.Unlock()
	return append([]Item(nil), result.items...), nil
}

func (c *Client) watchQueue(ctx context.Context, videoID string) ([]Item, string, error) {
	response, err := c.api(ctx, "next", map[string]any{
		"videoId": videoID, "playlistId": "RDAMVM" + videoID,
		"enablePersistentPlaylistPanel": true, "isAudioOnly": true,
		"tunerSettingValue": "AUTOMIX_SETTING_NORMAL",
		"watchEndpointMusicSupportedConfigs": map[string]any{"watchEndpointMusicConfig": map[string]any{
			"hasPersistentPlaylistPanel": true, "musicVideoType": "MUSIC_VIDEO_TYPE_ATV",
		}},
	})
	if err != nil {
		return nil, "", err
	}
	return parseQueue(response)
}

// Track refreshes a selected track from the service's real watch queue. Search
// and browse cards may omit rating state; LikeKnown remains false when the
// service also omits it from next, rather than inventing an unliked status.
func (c *Client) Track(ctx context.Context, videoID string) (Item, error) {
	ctx, scope, err := c.operation(ctx)
	if err != nil {
		return Item{}, err
	}
	items, err := c.Queue(ctx, videoID)
	if err != nil {
		return Item{}, err
	}
	for _, item := range items {
		if item.ID == videoID {
			if err := c.scopeError(scope); err != nil {
				return Item{}, err
			}
			return item, nil
		}
	}
	return Item{}, ErrInvalidResponse
}

func (c *Client) Lyrics(ctx context.Context, videoID string) (string, error) {
	result, err := memoized(c, ctx, &c.lyricResults, "plain:"+videoID, 10*time.Minute, 2<<20, lyricsBytes, func(work context.Context) (LyricsResult, error) { return c.lyricsResult(work, videoID, false) })
	return result.Text, err
}

// Like changes only the explicitly selected track's account rating. The caller
// should invoke it in response to the user's like/unlike control.
func (c *Client) Like(ctx context.Context, videoID string, liked bool) error {
	if !videoIDPattern.MatchString(videoID) {
		return ErrInvalidID
	}
	ctx, scope, err := c.operation(ctx)
	if err != nil {
		return err
	}
	if scope.session == nil {
		return ErrAuthenticationRequired
	}
	endpoint := "like/removelike"
	if liked {
		endpoint = "like/like"
	}
	response, err := c.api(ctx, endpoint, map[string]any{"target": map[string]string{"videoId": videoID}})
	if err != nil {
		return err
	}
	if _, ok := response["responseContext"].(map[string]any); !ok {
		return ErrInvalidResponse
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.scopeErrorLocked(scope); err != nil {
		return err
	}
	// Ratings and library contents changed; keep unrelated lyric results.
	c.queues.invalidate()
	c.pages.invalidate()
	return nil
}

func (c *Client) api(ctx context.Context, endpoint string, payload map[string]any) (map[string]any, error) {
	return c.apiRequest(ctx, endpoint, payload, "")
}

func (c *Client) apiRequest(ctx context.Context, endpoint string, payload map[string]any, queryContinuation string) (map[string]any, error) {
	return c.apiRequestWithOptions(ctx, endpoint, payload, requestOptions{queryContinuation: queryContinuation})
}

type requestOptions struct {
	queryContinuation string
	visitorData       string
	allowLoggedOut    bool
	lyricsMobile      bool
}

// Visitor data remains in memory and is never exposed in the public Page.
func validVisitorData(value string) bool {
	if len(value) == 0 || len(value) > 4096 {
		return false
	}
	for _, ch := range value {
		if ch < '!' || ch > '~' {
			return false
		}
	}
	return true
}

func (c *Client) apiRequestWithOptions(ctx context.Context, endpoint string, payload map[string]any, options requestOptions) (map[string]any, error) {
	ctx, scope, err := c.operation(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if err := c.scopeError(scope); err != nil {
		return nil, err
	}
	requestPayload := make(map[string]any, len(payload)+1)
	for key, value := range payload {
		requestPayload[key] = value
	}
	c.mu.RLock()
	language, region := c.language, c.region
	c.mu.RUnlock()
	clientName, clientVersion, clientNumber := "WEB_REMIX", musicClientVersion, "67"
	if options.lyricsMobile {
		clientName, clientVersion, clientNumber = "ANDROID_MUSIC", lyricsClientVersion, "21"
	}
	clientContext := map[string]string{
		"clientName": clientName, "clientVersion": clientVersion, "hl": language, "gl": region,
	}
	if validVisitorData(options.visitorData) {
		clientContext["visitorData"] = options.visitorData
	}
	requestContext := map[string]any{"client": clientContext}
	if scope.session != nil && scope.session.onBehalfOfUser != "" {
		requestContext["user"] = map[string]string{"onBehalfOfUser": scope.session.onBehalfOfUser}
	}
	requestPayload["context"] = requestContext
	body, err := json.Marshal(requestPayload)
	if err != nil {
		return nil, ErrInvalidResponse
	}
	parameters := url.Values{"prettyPrint": {"false"}}
	if options.queryContinuation != "" {
		parameters.Set("ctoken", options.queryContinuation)
		parameters.Set("continuation", options.queryContinuation)
		parameters.Set("type", "next")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+"/youtubei/v1/"+endpoint+"?"+parameters.Encode(), bytes.NewReader(body))
	if err != nil {
		return nil, ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", serviceOrigin)
	req.Header.Set("Referer", serviceOrigin+"/")
	req.Header.Set("X-Youtube-Client-Name", clientNumber)
	req.Header.Set("X-Youtube-Client-Version", clientVersion)
	req.Header.Set("Accept-Language", language)
	if validVisitorData(options.visitorData) {
		req.Header.Set("X-Goog-Visitor-Id", options.visitorData)
	}
	authorize(req, scope.session)
	data, err := c.request(req, endpoint, maxResponseBytes)
	if scopeErr := c.scopeError(scope); scopeErr != nil {
		return nil, scopeErr
	}
	if err != nil {
		return nil, err
	}
	var response map[string]any
	if json.Unmarshal(data, &response) != nil || response == nil {
		return nil, ErrInvalidResponse
	}
	if _, ok := response["error"]; ok {
		return nil, ErrUnavailable
	}
	if !options.allowLoggedOut && req.Header.Get("Authorization") != "" {
		if loggedOut, _ := at(response, "responseContext", "mainAppWebResponseContext", "loggedOut").(bool); loggedOut {
			return nil, ErrAuthenticationRequired
		}
	}
	if err := c.scopeError(scope); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) request(req *http.Request, stage string, limit int64) ([]byte, error) {
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 Version/18.0 Safari/605.1.15")
	if req.Header.Get("Accept-Language") == "" {
		c.mu.RLock()
		req.Header.Set("Accept-Language", c.language)
		c.mu.RUnlock()
	}
	response, err := c.http.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		return nil, transportFailure(stage, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		failure := &HTTPError{Stage: stage, StatusCode: response.StatusCode}
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			failure.Redirect = redirectCategory(response.Header.Get("Location"), req.URL)
		}
		return nil, failure
	}
	if response.ContentLength > limit {
		return nil, ErrResponseTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		return nil, transportFailure(stage, err)
	}
	if int64(len(data)) > limit {
		return nil, ErrResponseTooLarge
	}
	return data, nil
}

func (c *Client) rememberContinuation(scope sessionScope, entry continuation) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", nil
	}
	handle := hex.EncodeToString(random[:])
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.scopeErrorLocked(scope); err != nil {
		return "", err
	}
	for key, value := range c.continuations {
		if time.Now().After(value.expires) {
			delete(c.continuations, key)
		}
	}
	if len(c.continuations) >= maxCacheEntries {
		oldestKey := ""
		var oldest time.Time
		for key, value := range c.continuations {
			if oldestKey == "" || value.expires.Before(oldest) {
				oldestKey, oldest = key, value.expires
			}
		}
		delete(c.continuations, oldestKey)
	}
	entry.expires = time.Now().Add(30 * time.Minute)
	c.continuations[handle] = entry
	return handle, nil
}
