package app

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/EchoMusicApp/Echo-Music/internal/lansync"
	"github.com/EchoMusicApp/Echo-Music/internal/settings"
)

func TestHomeShowsOnlyLivePairedAndroidPlayback(t *testing.T) {
	a := stateApp(t, &switchable{mode: "offline"}, false)
	a.lan = new(lansync.Manager)
	a.settings.PairedPeerID, a.settings.PairedPeerPin = "phone", "test-pin"
	peer := lansync.Peer{ID: "phone", Platform: "android"}
	a.lanPeers = []lansync.Peer{peer}
	tt := open(a, "/home")
	mustShow(t, tt, "You are offline")
	mustNotShow(t, tt, "Continue here")

	state := lansync.PeerState{
		DeviceID: peer.ID, DeviceName: "Pixel", Platform: "android",
		Playing: true, PositionMs: 43_580, DurationMs: 180_000,
		Current: &lansync.TrackDTO{VideoID: "remote-song", Title: "Remote song", Artist: "Remote artist"},
	}
	poll := func() {
		a.saveLANPeerState(state)
		a.lanRemoteStateAt = tt.Now()
		tt.Frame()
	}
	poll()
	mustShow(t, tt, "Playing on Pixel", "Remote song", "0:43 · Remote artist", "Continue here")
	state.PositionMs = 44_710
	poll()
	mustShow(t, tt, "0:44 · Remote artist")

	a.navigate(routeExplore)
	tt.Frame()
	tt.Advance(time.Second)
	mustNotShow(t, tt, "Continue here")
	a.navigate(routeHome)
	tt.Frame()
	mustShow(t, tt, "Continue here")
	tt.Advance(3 * lanStatePollInterval)
	mustNotShow(t, tt, "Continue here")

	poll()
	mustShow(t, tt, "Continue here")
	a.lanPeers = nil
	tt.Frame()
	mustNotShow(t, tt, "Continue here")
	a.lanPeers = []lansync.Peer{peer}
	state.Platform = "desktop"
	poll()
	mustNotShow(t, tt, "Continue here")
	state.Platform, state.Playing = "android", false
	poll()
	mustNotShow(t, tt, "Continue here")
	state.Playing = true
	a.settings.Zoom, a.settings.RailExpanded = settings.MaxZoom, true
	const narrowWidth = 860
	tt.SetSize(narrowWidth, 700)
	poll()
	tt.Advance(time.Second)
	if button, ok := tt.Find("Continue here"); !ok || button.W <= 0 || button.X+button.W > narrowWidth {
		t.Fatalf("Continue here is clipped at maximum zoom: %+v", button)
	}
	a.unpairLAN()
	tt.Frame()
	mustNotShow(t, tt, "Continue here")
}

type continueTestPhone struct {
	lansync.Handler
	state, pauseReply lansync.PeerState
	commands          chan lansync.ControlCommand
}

func (p *continueTestPhone) GetState(authorized func() bool) lansync.PeerState {
	if !authorized() {
		return lansync.PeerState{}
	}
	return p.state
}

func (p *continueTestPhone) ApplyControl(cmd lansync.ControlCommand, authorized func() bool) lansync.PeerState {
	if !authorized() {
		return lansync.PeerState{}
	}
	p.commands <- cmd
	return p.pauseReply
}

func (*continueTestPhone) OnPeersChanged([]lansync.Peer) {}

func TestHomeContinueUsesTheConfirmedPhoneQueue(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stillPlaying bool
	}{
		{name: "phone paused"},
		{name: "phone still playing", stillPlaying: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := tonesApp(t, 30)
			previewTrack := lansync.TrackDTO{VideoID: "preview", Title: "Preview track", DurationSec: 30}
			actualTrack := lansync.TrackDTO{VideoID: "actual", Title: "Confirmed track", DurationSec: 30}
			preview := lansync.PeerState{
				DeviceID: "phone", DeviceName: "Pixel", Platform: "android",
				Playing: true, Current: &previewTrack, PositionMs: 500,
			}
			reply := preview
			reply.Current, reply.Playing, reply.PositionMs = &actualTrack, tc.stillPlaying, 1_250
			reply.Queue, reply.Index, reply.Source = []lansync.TrackDTO{previewTrack, actualTrack}, 1, "Phone queue"
			handler := &continueTestPhone{state: preview, pauseReply: reply, commands: make(chan lansync.ControlCommand, 1)}
			phone, err := lansync.NewManager(preview.DeviceID, preview.DeviceName, preview.Platform, t.TempDir(), handler)
			if err != nil {
				t.Fatal(err)
			}
			desktop, err := lansync.NewManager("desktop", "Desktop", "desktop", t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			_, phonePin, err := lansync.ParsePairingCode(phone.PairingCode())
			if err != nil {
				t.Fatal(err)
			}
			_, desktopPin, err := lansync.ParsePairingCode(desktop.PairingCode())
			if err != nil {
				t.Fatal(err)
			}
			if err := desktop.SetPairedPeer(phone.DeviceID(), phonePin); err != nil {
				t.Fatal(err)
			}
			if err := phone.SetPairedPeer(desktop.DeviceID(), desktopPin); err != nil {
				t.Fatal(err)
			}
			if err := phone.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(phone.Stop)
			if err := desktop.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(desktop.Stop)

			peer := lansync.Peer{ID: phone.DeviceID(), Host: "127.0.0.1", Port: phone.Port()}
			a.lan, a.lanPeers = desktop, []lansync.Peer{peer}
			a.settings.DeviceID = desktop.DeviceID()
			a.settings.PairedPeerID, a.settings.PairedPeerPin = peer.ID, phonePin
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			state, err := desktop.FetchState(ctx, peer)
			if err != nil {
				t.Fatal(err)
			}
			a.saveLANPeerState(state)
			tt := open(a, "/home")
			mustShow(t, tt, "Preview track", "Continue here")

			var handoffSteps []func()
			a.run = func(work func()) {
				if a.lanHandoff.busy() {
					handoffSteps = append(handoffSteps, work)
					return
				}
				work()
			}
			if err := tt.Click("Continue here"); err != nil {
				t.Fatal(err)
			}
			if len(handoffSteps) != 1 {
				t.Fatalf("Continue here scheduled %d handoff steps, want the preflight", len(handoffSteps))
			}
			handoffSteps[0]()
			if len(handoffSteps) != 2 {
				t.Fatalf("preflight left %d handoff steps, want a pause request", len(handoffSteps))
			}
			tt.Frame()
			mustShow(t, tt, "Moving…")
			if a.player.Playing() || a.queue.len() != 0 {
				t.Fatal("Desktop started playback before the phone acknowledged the pause")
			}
			handoffSteps[1]()
			select {
			case cmd := <-handler.commands:
				if cmd.Action != "pause" || cmd.ControllerPeerID != desktop.DeviceID() {
					t.Fatalf("the phone received %+v, want a pause from the paired Desktop", cmd)
				}
			default:
				t.Fatal("the phone did not receive the pause")
			}
			tt.Frame()
			if tc.stillPlaying {
				if a.player.Playing() || a.queue.len() != 0 {
					t.Fatal("Desktop accepted a handoff while the phone was still playing")
				}
				mustShow(t, tt, "Could not hand off playback from the paired device.", "Continue here")
				return
			}
			if got := ids(a.queue.items); !slices.Equal(got, []string{"preview", "actual"}) || a.queue.index != 1 {
				t.Fatalf("Desktop resumed queue %v at index %d", got, a.queue.index)
			}
			if !a.player.Playing() || a.player.Position() < 1250*time.Millisecond || a.scrub != 1.25 {
				t.Fatalf("Desktop playing=%t, position=%s, scrub=%v, want playback starting at 1.25s", a.player.Playing(), a.player.Position(), a.scrub)
			}
			mustNotShow(t, tt, "Continue here", "Playing on Pixel")
		})
	}
}
