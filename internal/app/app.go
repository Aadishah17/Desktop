package app

import (
	"context"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/EchoMusicApp/Echo-Music/internal/artwork"
	"github.com/EchoMusicApp/Echo-Music/internal/audio"
	"github.com/EchoMusicApp/Echo-Music/internal/cookies"
	"github.com/EchoMusicApp/Echo-Music/internal/discordrpc"
	"github.com/EchoMusicApp/Echo-Music/internal/ga4"
	"github.com/EchoMusicApp/Echo-Music/internal/history"
	"github.com/EchoMusicApp/Echo-Music/internal/lansync"
	"github.com/EchoMusicApp/Echo-Music/internal/lru"
	"github.com/EchoMusicApp/Echo-Music/internal/lyrics"
	"github.com/EchoMusicApp/Echo-Music/internal/m3"
	"github.com/EchoMusicApp/Echo-Music/internal/mcpcontrol"
	"github.com/EchoMusicApp/Echo-Music/internal/player"
	"github.com/EchoMusicApp/Echo-Music/internal/posthog"
	"github.com/EchoMusicApp/Echo-Music/internal/proc"
	"github.com/EchoMusicApp/Echo-Music/internal/report"
	"github.com/EchoMusicApp/Echo-Music/internal/sentry"
	"github.com/EchoMusicApp/Echo-Music/internal/settings"
	"github.com/EchoMusicApp/Echo-Music/internal/systemmedia"
	"github.com/EchoMusicApp/Echo-Music/internal/youtube"
	"github.com/EchoMusicApp/Echo-Music/internal/ytdlp"
)

type app struct {
	mcp                                  *mcpcontrol.Server
	mcpSearch, mcpAdd, mcpPlayback       mcpcontrol.Limiter
	mcpLocal, mcpRatings, mcpCollections mcpcontrol.Limiter
	mcpSearchCache                       *lru.Cache[string, youtube.MusicItem]
	mcpError                             string
	mcpAdvanced                          bool
	mcpLastTool                          string
	mcpLastAt                            time.Time
	mcpLastFailed                        bool

	lan              *lansync.Manager
	lanPeers         []lansync.Peer
	lanRemoteStates  map[string]lansync.PeerState
	lanRemoteStateAt time.Time
	lanActivePeerID  string
	lanSuppressUntil time.Time
	lanHandoff       task
	lanHandoffSend   task
	lanHandoffPaused bool
	lanPairRevision  uint64
	lanError         string
	lanStatus        string
	pairDialog       *pairDialogState
	syncedPlaylists  []lansync.PlaylistSyncDTO
	lanSyncLogs      []string
	lanLastSyncAt    time.Time
	lanSync          task

	settingsTab          int
	settingsRailExpanded bool
	settingsScrolls      [8]ui.ScrollState

	desktop      *desktop
	router       *ui.Router
	player       *player.Player
	media        systemmedia.Session
	discord      *discordrpc.Session
	thumbs       *artwork.Cache
	displayScale float32

	run           func(work func())
	sleep         func(ctx context.Context, delay time.Duration) error
	openURL       func(url string) error
	keepRunning   func(reason string) func()
	capture       func(event string, properties map[string]any) error
	sendCrash     func(crash sentry.Crash) error
	bundled       func(name string) bool
	notifications func() bool

	settings     settings.Settings
	saver        settings.Writer
	settingsSeen []byte
	colors       *m3.Colors
	colorsPath   string
	colorsSeen   []byte
	playSave     playbackSave

	account       accountState
	scrobble      scrobbler
	keyboard      keyboardState
	openPath      func(path string) error
	hasPremium    func(ctx context.Context, cookie string) (bool, error)
	logsDir       string
	notice        string
	noticeHelp    bool
	noticePremium bool

	theme themeState

	page                           *pageData
	location                       string
	routed                         routed
	pageLoad                       task
	pageMore                       task
	pageSimilar                    task
	pages                          *lru.Cache[string, *pageData]
	details                        *lru.Cache[string, detail]
	carousels                      *lru.Cache[string, *m3.CarouselState]
	list                           *ui.ListState
	listWidthLastFrame             float32
	detailCompact                  bool
	settingsNavHidden              bool
	lastSettingsY                  float32
	lastNavRoute                   routeID
	fullScreen                     fullScreenState
	pull                           pullState
	swipe                          swipeState
	swipeMods                      ui.Modifiers
	railItems, railFooter          []m3.NavItem
	search                         searchState
	searchField, detailSearchField ui.Handle
	settingsSearch                 settingsSearchState
	writing                        map[string]bool
	accountMenuOpen                bool
	detailFilter                   string
	detailSearchOpen               bool
	detailSearchHadFocus           bool
	detailSort                     playlistSort
	detailSortOpen                 bool
	menu                           itemMenu
	cover                          cardCover
	playerCover                    coverState
	miniCover                      coverState
	bylineFor                      bylineKey
	bylineParts                    []youtube.BylinePart
	artMemo                        map[artKey]*ui.Bitmap

	crash          *crashState
	toolHelp       *toolHelpState
	updates        updateState
	newPlaylist    *newPlaylistState
	deletePlaylist *deletePlaylistState
	addToPlaylist  *addToPlaylistState
	privacy        privacyState

	knownPlaylists knownPlaylists

	playback
	aiFilter   aiFilterState
	nowPlaying nowPlayingState
	notch      notchState

	historyPath         string
	history             []history.Entry
	historyLoaded       bool
	historyLoading      bool
	historyDiscard      bool
	confirmClearHistory bool
	historyWriter       history.Writer
	statsRangeDays      int
	stats               statsMemo

	downloads downloads

	audioCacheMu       sync.RWMutex
	audioCache         *audio.Cache
	audioAuth          audioAuth
	traces             resolveTraces
	nerd               *nerdState
	playing            playingAudio
	retiredAudioCaches []*audio.Cache
	cacheSongsText     string
	cacheLimitError    string
	cacheDirectoryText string
	cacheDirError      string
	report             task
	reportError        string
	tools              report.Info
	toolsLoaded        bool
	toolsLookup        task

	eqApplied  [player.EQBandCount]float64
	eqDebounce task

	lyricsSource   lyrics.Source
	lyricsPrefetch task
	collectInfo    func(ctx context.Context, app string) report.Info

	stop         chan struct{}
	stopOnce     sync.Once
	shutdownOnce sync.Once
}

func newApp() *app {
	a := &app{
		router:         ui.NewRouter(routeByID(routeHome).path("")),
		player:         player.New(playerOptions()...),
		settings:       settings.Defaults(),
		openURL:        mygo.Shell.OpenExternal,
		keepRunning:    mygo.Power.KeepRunning,
		bundled:        proc.Bundled,
		nowPlaying:     nowPlayingState{queueSelectionAnchor: -1, queueSelectionCursor: -1},
		page:           &pageData{scroll: &ui.ScrollState{}},
		list:           &ui.ListState{},
		pages:          lru.New[string, *pageData](pageCacheLimit),
		details:        lru.New[string, detail](pageCacheLimit),
		carousels:      lru.New[string, *m3.CarouselState](pageCacheLimit * 4),
		writing:        make(map[string]bool),
		stop:           make(chan struct{}),
		statsRangeDays: 14,
		swipeMods:      ui.Shift,
		keyboard:       keyboardState{hintDelay: hintDelay},
	}
	a.notifications = mygo.NotificationsSupported
	a.scrobble = newScrobbler()
	a.playback = newPlayback(audio.NewURLs(resolveAudio(youtube.NewClient(youtube.Options{}), &a.audioAuth, &a.traces)), a.settings.Volume)
	a.aiFilter = newAIFilter()
	a.cacheSongsText = strconv.Itoa(a.settings.CacheSongs)
	a.run = func(work func()) {
		go func() {
			defer a.recoverBackground("background work")
			work()
		}()
	}
	a.sleep = sleep
	var captures []func(string, map[string]any) error
	if key := posthogKey(); key != "" {
		client := &posthog.Client{Key: key}
		captures = append(captures, client.Capture)
	}
	if id, secret := ga4Config(); id != "" && secret != "" {
		client := &ga4.Client{MeasurementID: id, APISecret: secret}
		captures = append(captures, client.Capture)
	}
	if len(captures) > 0 {
		a.capture = func(event string, properties map[string]any) error {
			var firstErr error
			for _, fn := range captures {
				if err := fn(event, properties); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			return firstErr
		}
	}
	if dsn := sentryDSN(); dsn != "" {
		client, err := sentry.New(dsn, mygo.App.Version())
		if err != nil {
			log.Printf("setting up crash reports: %v", err)
		} else {
			a.sendCrash = client.Capture
		}
	}
	a.hasPremium = ytdlp.HasPremium
	a.openPath = func(path string) error { return a.desktop.openPath(path) }
	a.account = newAccountState(func(auth *youtube.CookieAuth) *youtube.Client {
		return youtube.NewClient(youtube.Options{CookieAuth: auth})
	}, cookies.Sources)
	a.thumbs = artwork.New(&http.Client{Timeout: 30 * time.Second}, a.refresh)
	a.collectInfo = report.Collect
	return a
}

func (a *app) update(fn func()) {
	if a.desktop != nil {
		inner := fn
		fn = func() {
			defer a.recoverMain("updating the window")
			inner()
		}
	}
	a.desktop.update(fn)
}

func (a *app) refresh() { a.desktop.invalidate() }

func (a *app) saveSettings() { a.saver.Save(&a.settings) }

func (a *app) client() *youtube.Client {
	if s := a.account.session; s != nil {
		return s.client
	}
	return a.account.public
}

func (a *app) signedIn() bool { return a.account.session != nil }

func (a *app) currentAudioCache() *audio.Cache {
	a.audioCacheMu.RLock()
	defer a.audioCacheMu.RUnlock()
	return a.audioCache
}

func (a *app) replaceAudioCache(cache *audio.Cache) *audio.Cache {
	a.audioCacheMu.Lock()
	defer a.audioCacheMu.Unlock()
	previous := a.audioCache
	if previous != nil && previous != cache {
		a.retiredAudioCaches = append(a.retiredAudioCaches, previous)
	}
	a.audioCache = cache
	return previous
}

func (a *app) closeAudioCaches() {
	a.audioCacheMu.Lock()
	caches := a.retiredAudioCaches
	caches = append(caches, a.audioCache)
	a.retiredAudioCaches, a.audioCache = nil, nil
	a.audioCacheMu.Unlock()
	for _, cache := range caches {
		cache.Close()
	}
}

func sleep(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
