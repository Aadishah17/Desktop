package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/EchoMusicApp/Echo-Music/internal/lansync"
	"github.com/EchoMusicApp/Echo-Music/internal/settings"
	"github.com/EchoMusicApp/Echo-Music/internal/youtube"
)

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
