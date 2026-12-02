package app

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EchoMusicApp/Echo-Music/internal/lansync"
	"github.com/EchoMusicApp/Echo-Music/internal/playstate"
	"github.com/EchoMusicApp/Echo-Music/internal/settings"
	"github.com/EchoMusicApp/Echo-Music/internal/youtube"
)

type echoConnectHandoffReceiver struct {
	lansync.Handler
	accept func(lansync.HandoffPayload, func() bool) lansync.PeerState
}

func (*echoConnectHandoffReceiver) GetState(func() bool) lansync.PeerState {
	return lansync.PeerState{DeviceID: "phone-test"}
}

func (r *echoConnectHandoffReceiver) ApplyHandoff(payload lansync.HandoffPayload, authorized func() bool) lansync.PeerState {
	return r.accept(payload, authorized)
}

func (*echoConnectHandoffReceiver) OnPeersChanged([]lansync.Peer) {}

func TestEchoConnectUnpairAfterHandoffAcceptedLeavesSourcePaused(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	tone := filepath.Join(t.TempDir(), "tone.wav")
	if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=duration=30", tone).CombinedOutput(); err != nil {
		t.Fatalf("making a tone: %v: %s", err, out)
	}
	a := newTestApp(t)
	t.Cleanup(a.player.Stop)
	a.current = youtube.MusicItem{VideoID: "playing-track"}
	if err := a.player.Play(tone); err != nil || !a.player.Playing() {
		t.Fatalf("starting source playback: %v", err)
	}

	handler := &echoConnectHandoffReceiver{}
	receiver, err := lansync.NewManager("phone-test", "Phone", "android", t.TempDir(), handler)
	if err != nil {
		t.Fatal(err)
	}
	a.lan, err = lansync.NewManager("desktop-test", "Desktop", "desktop", t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	receiverID, receiverPin, err := lansync.ParsePairingCode(receiver.PairingCode())
	if err != nil {
		t.Fatal(err)
	}
	senderID, senderPin, err := lansync.ParsePairingCode(a.lan.PairingCode())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.lan.SetPairedPeer(receiverID, receiverPin); err != nil {
		t.Fatal(err)
	}
	if err := receiver.SetPairedPeer(senderID, senderPin); err != nil {
		t.Fatal(err)
	}
	a.settings.PairedPeerID, a.settings.PairedPeerPin = receiverID, receiverPin
	accepted := make(chan bool, 1)
	reply := make(chan struct{})
	handler.accept = func(payload lansync.HandoffPayload, authorized func() bool) lansync.PeerState {
		if !authorized() || len(payload.Items) != 1 || payload.Items[0].VideoID != "playing-track" || !payload.PlayImmediately {
			t.Errorf("receiver got an invalid handoff: %+v", payload)
			return lansync.PeerState{}
		}
		accepted <- a.player.Playing()
		<-reply
		// Unpair after accepting playback, but before the receiver can send its reply.
		if err := receiver.SetPairedPeer("", ""); err != nil {
			t.Error(err)
		}
		return lansync.PeerState{DeviceID: receiverID, Playing: true}
	}
	if err := receiver.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(receiver.Stop)
	if err := a.lan.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.lan.Stop)
	peer := lansync.Peer{ID: receiverID, Host: "127.0.0.1", Port: receiver.Port()}

	var send func()
	a.run = func(work func()) {
		if a.lanHandoffSend.busy() {
			send = work
			return
		}
		work()
	}
	a.sendHandoffToPeer(peer)
	if send == nil {
		t.Fatalf("the handoff never started sending: %s", a.lanStatus)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		send()
	}()

	select {
	case sourcePlaying := <-accepted:
		if sourcePlaying {
			t.Error("the source was still playing when the receiver accepted playback")
		}
	case <-done:
		close(reply)
		t.Fatalf("the receiver did not accept the handoff: %s", a.lanStatus)
	}
	a.togglePlayLocal()
	if !a.player.Paused() || !a.lanHandoffSend.busy() {
		t.Error("local Play resumed the source or abandoned the accepted handoff")
	}
	close(reply)
	<-done
	if a.lanStatus != "Could not confirm the playback handoff." {
		t.Fatalf("expected the revoked reply to fail, got %q", a.lanStatus)
	}
	if a.lanActivePeerID != "" {
		t.Fatal("lost reply attached the remote controller")
	}
	a.unpairLAN()
	if !a.player.Paused() || a.lanHandoff.busy() || a.lanHandoffSend.busy() {
		t.Fatal("unpair must leave the source paused and cancel the handoff")
	}
}

func TestEchoConnectBundleKeepsSessionLocal(t *testing.T) {
	a := &app{
		settings: settings.Settings{DeviceID: "desktop-test"},
		account: accountState{session: &session{
			cookie:  "SAPISID=fake-session-for-test",
			details: youtube.AccountDetails{Email: "account@example.test"},
		}},
		syncedPlaylists: []lansync.PlaylistSyncDTO{{SyncID: "local:test", Title: "Local playlist"}},
	}
	bundle, err := json.Marshal(a.buildLocalSyncBundle())
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"googleAccount", "fake-session-for-test", "account@example.test"} {
		if strings.Contains(string(bundle), private) {
			t.Fatal("Echo Connect included private account data")
		}
	}
	if !strings.Contains(string(bundle), "local:test") {
		t.Fatal("Echo Connect omitted the local playlist")
	}
}

func TestEchoConnectLegacyPairingRequiresNewCard(t *testing.T) {
	loaded, err := settings.Parse([]byte(`{"pairedPeerId":"phone-test","pairToken":"old-test-token"}`))
	if err != nil {
		t.Fatal(err)
	}
	a := &app{settings: loaded, lan: new(lansync.Manager)}
	if a.isPairedLANPeer("phone-test") {
		t.Fatal("legacy pairing state enabled peer controls without a certificate fingerprint")
	}
}

func TestEchoConnectPauseReplyUsesLocalQueue(t *testing.T) {
	a := newTestApp(t)
	a.lan = new(lansync.Manager)
	a.settings.DeviceID = "desktop-test"
	a.settings.PairedPeerID = "phone-test"
	a.settings.PairedPeerPin = strings.Repeat("a", 64)
	a.lanPeers = []lansync.Peer{{ID: "phone-test"}}
	a.current = youtube.MusicItem{VideoID: "source-track"}
	a.queue.replace(a.current, []youtube.MusicItem{a.current}, 0, "Source queue")
	a.lanRemoteStates = map[string]lansync.PeerState{
		"phone-test": {DeviceID: "phone-test", Current: &lansync.TrackDTO{VideoID: "remote-track"}},
	}
	handler := &appLANHandler{a: a, manager: a.lan}

	paused := handler.ApplyControl(
		lansync.ControlCommand{Action: "pause", ControllerPeerID: "phone-test"},
		func() bool { return true },
	)
	if paused.Current == nil || paused.Current.VideoID != "source-track" || len(paused.Queue) != 1 ||
		paused.Queue[0].VideoID != "source-track" || paused.Playing {
		t.Fatalf("pause returned a different track or queue: %+v", paused)
	}
	if a.current.VideoID != "remote-track" || a.lanActivePeerID != "phone-test" {
		t.Fatal("the controller did not attach after capturing the local queue")
	}
}

func TestEchoConnectSameCardInvalidatesQueuedCompletion(t *testing.T) {
	a := &app{
		lan: new(lansync.Manager),
		settings: settings.Settings{
			PairedPeerID:  "phone-test",
			PairedPeerPin: strings.Repeat("a", 64),
		},
	}
	old := a.currentLANPair()
	a.invalidateLANPairing()
	if a.sameLANPair(old, "phone-test") || !a.sameLANPair(a.currentLANPair(), "phone-test") {
		t.Fatal("queued work from the previous pairing is still current")
	}
}

func TestEchoConnectUnmatchedAdvanceKeepsHandoffPaused(t *testing.T) {
	a := newTestApp(t)
	a.current = youtube.MusicItem{VideoID: "source-track"}
	a.queue.replace(a.current, []youtube.MusicItem{a.current, {VideoID: "next-track"}}, 0, "")
	a.lanHandoffPaused = true
	a.run = func(func()) { t.Fatal("an outdated advance started a new track") }
	a.followed("removed-track")
	if !a.lanHandoffPaused || a.current.VideoID != "source-track" {
		t.Fatal("an outdated advance replaced the paused source")
	}
}

func TestEchoConnectFailedStreamRestartsAtTheHandoffPosition(t *testing.T) {
	a, _ := tonesApp(t, 30)
	a.current = youtube.MusicItem{VideoID: "source-track"}
	a.queue.replace(a.current, []youtube.MusicItem{a.current}, 0, "")
	const pausedAt = 12 * time.Second
	if err := a.player.PlayAt(filepath.Join(t.TempDir(), "unavailable.wav"), pausedAt, true); err != nil {
		t.Fatal(err)
	}
	a.pauseForLANHandoff()
	pollUntil(t, a, "the paused source decoder to fail", func() bool { return a.player.Failure() != "" })
	a.resumeLocal()
	if !a.player.Playing() || a.player.Position() < pausedAt || a.lanHandoffPaused {
		t.Fatalf("the restarted source is playing=%v at %v, want playing at %v", a.player.Playing(), a.player.Position(), pausedAt)
	}
}

func TestEchoConnectPausedAdvancePreservesEpisodePosition(t *testing.T) {
	a, _ := tonesApp(t, 30)
	a.current = youtube.MusicItem{VideoID: "source-track"}
	next := youtube.MusicItem{VideoID: "next-episode", Kind: youtube.KindEpisode}
	a.queue.replace(a.current, []youtube.MusicItem{a.current, next}, 0, "")
	const savedAt = 12 * time.Second
	a.episodes = []playstate.Episode{{VideoID: next.VideoID, Position: savedAt}}
	a.preloaded = preloadedAudio{id: next.VideoID}
	a.pauseForLANHandoff()
	a.followed(next.VideoID)
	paused := a.buildLANPeerState()
	if paused.Playing || paused.Current == nil || paused.Current.VideoID != next.VideoID || paused.PositionMs != savedAt.Milliseconds() {
		t.Fatalf("the paused handoff snapshot lost the saved episode position: %+v", paused)
	}
	a.resumeLocal()
	if !a.player.Playing() || a.player.Position() < savedAt {
		t.Fatalf("the episode is playing=%v at %v, want playing at %v", a.player.Playing(), a.player.Position(), savedAt)
	}
}

func TestEchoConnectRevokedRequestDoesNotRunAppAction(t *testing.T) {
	mgr := new(lansync.Manager)
	a := &app{
		lan: mgr,
		settings: settings.Settings{
			PairedPeerID:  "new-peer",
			PairedPeerPin: strings.Repeat("a", 64),
		},
	}
	h := &appLANHandler{a: a, manager: mgr}
	if got := lanMain(h, func() bool { return false }, func(*app) string {
		t.Error("old peer's request reached the app after pairing changed")
		return "leaked state"
	}); got != "" {
		t.Fatal("revoked request returned app state")
	}
	if got := lanMain(h, func() bool { return true }, func(*app) string { return "current state" }); got != "current state" {
		t.Fatal("current peer's request did not reach the app")
	}
}
