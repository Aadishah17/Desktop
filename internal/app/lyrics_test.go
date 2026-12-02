package app

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/EchoMusicApp/Echo-Music/internal/credits"
	"github.com/EchoMusicApp/Echo-Music/internal/lansync"
	"github.com/EchoMusicApp/Echo-Music/internal/lyrics"
	"github.com/EchoMusicApp/Echo-Music/internal/m3"
	"github.com/EchoMusicApp/Echo-Music/internal/playstate"
	"github.com/EchoMusicApp/Echo-Music/internal/youtube"
)

func TestDankLyricsComeBeforeYouTubeMusic(t *testing.T) {
	a := newTestApp(t)
	a.lyricsSource = func(context.Context, lyrics.Query) (lyrics.Result, error) {
		return lyrics.Result{
			Source: "Better Lyrics",
			Synced: []lyrics.Line{
				{At: 0, Text: "first words", Words: []lyrics.Word{{At: 0, Text: "first "}, {At: time.Second, Text: "words"}}},
				{At: 30 * time.Second, Text: "second words", Words: []lyrics.Word{{At: 30 * time.Second, Text: "second "}, {At: 31 * time.Second, Text: "words"}}},
			},
		}, nil
	}
	a.queue.restore(playstate.State{Items: tracks("a"), Index: 0, RecStart: -1})
	a.current = a.queue.current()
	tt := ui.NewTester(a.miniPlayer, miniWidth, miniHeight)
	a.setMiniShown(true)
	tt.Frame()
	if err := tt.Click("Lyrics"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("first words") {
		t.Fatalf("the lyrics are %q", tt.Texts())
	}
	if err := tt.Click("Where these lyrics come from"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("Better Lyrics") {
		t.Fatalf("the source is not named: %q", tt.Texts())
	}
}

func TestTheNextTracksLyricsArePrefetched(t *testing.T) {
	a := newTestApp(t)
	var asked []lyrics.Query
	a.lyricsSource = func(_ context.Context, q lyrics.Query) (lyrics.Result, error) {
		asked = append(asked, q)
		return lyrics.Result{}, nil
	}
	a.queue.restore(playstate.State{Items: tracks("a", "b"), Index: 0, RecStart: -1})
	a.current = a.queue.current()
	a.prefetchNextLyrics()
	if len(asked) != 1 || asked[0].Title != "Track b" {
		t.Fatalf("prefetched %#v", asked)
	}
}

func TestStartingATrackPrefetchesTheNext(t *testing.T) {
	a := newTestApp(t)
	var asked []string
	a.lyricsSource = func(_ context.Context, q lyrics.Query) (lyrics.Result, error) {
		asked = append(asked, q.Title)
		return lyrics.Result{}, nil
	}
	q := tracks("a", "b")
	a.play(q[0], q)
	if len(asked) != 1 || asked[0] != "Track b" {
		t.Fatalf("prefetched %v", asked)
	}
}

func TestPrefetchSkipsTheLastTrackAndEpisodes(t *testing.T) {
	for _, items := range [][]youtube.MusicItem{
		tracks("a"),
		{{VideoID: "a", Title: "Track a", Kind: youtube.KindTrack}, {VideoID: "b", Title: "Episode b", Kind: youtube.KindEpisode}},
	} {
		a := newTestApp(t)
		asked := 0
		a.lyricsSource = func(context.Context, lyrics.Query) (lyrics.Result, error) {
			asked++
			return lyrics.Result{}, nil
		}
		a.queue.restore(playstate.State{Items: items, Index: 0, RecStart: -1})
		a.current = a.queue.current()
		a.prefetchNextLyrics()
		if asked != 0 {
			t.Fatalf("%v prefetched %d times", items, asked)
		}
	}
}

func TestLyricsAreLookedUpAgainOnceTheLengthIsKnown(t *testing.T) {
	a := newTestApp(t)
	var asked []time.Duration
	a.lyricsSource = func(_ context.Context, q lyrics.Query) (lyrics.Result, error) {
		asked = append(asked, q.Duration)
		if q.Duration == 0 {
			return lyrics.Result{}, nil
		}
		return lyrics.Result{Source: "Better Lyrics", Synced: []lyrics.Line{{At: 0, Text: "word timed", Words: []lyrics.Word{{At: 0, Text: "word timed"}}}}}, nil
	}
	a.queue.restore(playstate.State{Items: tracks("a"), Index: 0, RecStart: -1})
	a.current = a.queue.current()
	a.total = 0
	a.loadLyrics()
	if len(asked) != 1 || asked[0] != 0 || a.nowPlaying.lyrics.footer != "Source: YouTube Music" {
		t.Fatalf("the first lookup asked for %v and found %q", asked, a.nowPlaying.lyrics.footer)
	}
	a.total = 212 * time.Second
	a.refreshLyrics()
	if len(asked) != 2 || asked[1] != 212*time.Second {
		t.Fatalf("the second lookup asked for %v", asked)
	}
	if len(a.nowPlaying.lyrics.synced) != 1 || a.nowPlaying.lyrics.footer != "Source: Better Lyrics" {
		t.Fatalf("the lyrics are %#v from %q", a.nowPlaying.lyrics.synced, a.nowPlaying.lyrics.footer)
	}
	a.refreshLyrics()
	a.loadLyrics()
	if len(asked) != 2 {
		t.Fatalf("the lyrics were asked for %v", asked)
	}
}

func TestLyricsUseTheArtistKnownForTheTrack(t *testing.T) {
	a := newTestApp(t)
	var asked lyrics.Query
	a.lyricsSource = func(_ context.Context, q lyrics.Query) (lyrics.Result, error) {
		asked = q
		return lyrics.Result{}, nil
	}
	a.queue.restore(playstate.State{Items: []youtube.MusicItem{{VideoID: "song", Title: "E85", Kind: youtube.KindTrack, Duration: "2:34"}}, Index: 0, RecStart: -1})
	a.current = a.queue.current()
	a.scrobble.credits.Put("song", credits.Credits{Artist: "Don Toliver", Album: "OCTANE"})
	a.total = 154 * time.Second
	a.loadLyrics()
	if asked.Artist != "Don Toliver" || asked.Album != "OCTANE" || asked.Duration != 154*time.Second {
		t.Fatalf("the lyrics were looked up as %+v", asked)
	}
}

func TestEchoConnectLyricsFollowTheRemotePlayer(t *testing.T) {
	a := newTestApp(t)
	a.lan = new(lansync.Manager)
	a.settings.PairedPeerID, a.settings.PairedPeerPin = "phone", "test-pin"
	a.lanPeers = []lansync.Peer{{ID: "phone"}}
	a.lanActivePeerID = "phone"
	a.nowPlaying.open, a.nowPlaying.tab = true, tabLyrics
	var requestedTitles []string
	a.lyricsSource = func(_ context.Context, query lyrics.Query) (lyrics.Result, error) {
		requestedTitles = append(requestedTitles, query.Title)
		return lyrics.Result{Synced: []lyrics.Line{
			{At: 0, Text: "Opening line"},
			{At: 20 * time.Second, Text: "Current line"},
			{At: 21 * time.Second, Text: "Next line"},
			{At: 22 * time.Second, Text: "Later line"},
		}}, nil
	}

	state := lansync.PeerState{
		DeviceID: "phone", Playing: true, PositionMs: 20_600, DurationMs: 180_000,
		Current: &lansync.TrackDTO{VideoID: "remote-track", Title: "First song"},
	}
	a.saveLANPeerState(state)
	if a.nowPlaying.lyrics.videoID != "remote-track" {
		t.Fatal("the open lyrics view did not load the remote track")
	}
	tt := ui.NewTester(a.syncedLyrics, 400, 400)
	if got := a.nowPlaying.lyrics.followed; got != 1 {
		t.Fatalf("followed line = %d at the remote position, want 1", got)
	}
	tt.Advance(600 * time.Millisecond)
	if got := a.nowPlaying.lyrics.followed; got != 2 {
		t.Fatalf("followed line = %d between remote polls, want 2", got)
	}
	tt.Advance(2 * time.Second)
	if got := a.nowPlaying.lyrics.followed; got != 2 {
		t.Fatalf("followed line = %d after remote updates stopped, want 2", got)
	}

	state.Playing, state.PositionMs = false, 20_500
	a.saveLANPeerState(state)
	tt.Frame()
	tt.Advance(time.Second)
	if got := a.nowPlaying.lyrics.followed; got != 1 {
		t.Fatalf("followed line = %d after the remote player paused and sought, want 1", got)
	}
	state.Current = &lansync.TrackDTO{VideoID: "second-track", Title: "Second song"}
	a.saveLANPeerState(state)
	if !slices.Equal(requestedTitles, []string{"First song", "Second song"}) {
		t.Fatalf("looked up lyrics for %q", requestedTitles)
	}
}

func TestTheSungLineSitsInTheMiddleOfTheLyrics(t *testing.T) {
	a := newTestApp(t)
	lines := make([]lyrics.Line, 10)
	for i := range lines {
		lines[i] = lyrics.Line{At: time.Duration(i) * 6 * time.Second, Text: fmt.Sprintf("line %d", i)}
	}
	a.lyricsSource = func(context.Context, lyrics.Query) (lyrics.Result, error) {
		return lyrics.Result{Synced: lines}, nil
	}
	a.queue.restore(playstate.State{Items: tracks("a"), Index: 0, RecStart: -1})
	a.current = a.queue.current()
	a.total, a.resumeID, a.scrub = 4*time.Minute, a.current.VideoID, 24
	a.nowPlaying.tab = tabLyrics
	tt := ui.NewTester(a.miniPlayer, miniWidth, miniHeight)
	a.setMiniShown(true)
	for range 4 {
		tt.Frame()
	}
	sung, ok := tt.Find(lines[4].Text)
	if !ok {
		t.Fatalf("the line being sung is not shown: %q", tt.Texts())
	}
	modes, ok := tt.Find("Synced lyrics")
	if !ok {
		t.Fatalf("the lyrics have no switch: %q", tt.Texts())
	}
	footer, ok := tt.Find("Open Echo Music")
	if !ok {
		t.Fatalf("the mini player has no buttons: %q", tt.Texts())
	}
	middle := (modes.Y + modes.H + footer.Y) / 2
	if got := sung.Y + sung.H/2; got < middle-32 || got > middle+32 {
		t.Fatalf("the sung line is at %.0f, not in the middle of the lyrics at %.0f", got, middle)
	}
}

func TestTheOpeningLyricStartsNearTheLyricsControls(t *testing.T) {
	a := newTestApp(t)
	a.lyricsSource = func(context.Context, lyrics.Query) (lyrics.Result, error) {
		return lyrics.Result{Synced: []lyrics.Line{
			{At: 0, Text: "opening line"},
			{At: 5 * time.Second, Text: "next line"},
		}}, nil
	}
	a.queue.restore(playstate.State{Items: tracks("a"), Index: 0, RecStart: -1})
	a.current = a.queue.current()
	a.total = 3 * time.Minute
	a.nowPlaying.tab = tabLyrics
	tt := ui.NewTester(a.miniPlayer, miniWidth, miniHeight)
	a.setMiniShown(true)
	for range 4 {
		tt.Frame()
	}
	opening, ok := tt.Find("opening line")
	if !ok {
		t.Fatalf("the opening lyric is missing: %q", tt.Texts())
	}
	mode, ok := tt.Find("Synced lyrics")
	if !ok {
		t.Fatalf("the lyrics mode controls are missing: %q", tt.Texts())
	}
	gap := opening.Y - (mode.Y + mode.H)
	if gap < 30 {
		t.Fatalf("the opening lyric is %.0f DIPs below the lyrics controls, want centered (>= 30)", gap)
	}
}

func TestLyricWordsLightAsTheyAreSung(t *testing.T) {
	sc := m3.New(m3.Config{}, true).Scheme
	line := lyrics.Line{At: 0, Text: "one two three", Words: []lyrics.Word{
		{At: 0, Text: "one "},
		{At: time.Second, Text: "two "},
		{At: 2 * time.Second, Text: "three"},
	}}
	spans := lyricWords(line, time.Second, sc.OnSurface)
	if len(spans) != 3 || spans[0].Text != "one " || spans[1].Text != "two " || spans[2].Text != "three" {
		t.Fatalf("the words are %#v", spans)
	}
	if spans[0].Color != sc.OnSurface || spans[1].Color != sc.OnSurface {
		t.Fatalf("the words sung are not lit: %#v", spans)
	}
	if spans[2].Color == sc.OnSurface {
		t.Fatalf("the word still to come is lit: %#v", spans)
	}
}
