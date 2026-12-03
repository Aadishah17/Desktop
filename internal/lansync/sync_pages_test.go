package lansync

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type pagedSyncTestLibrary struct {
	fakeHandler

	mu       sync.Mutex
	local    SyncBundle
	received []SyncBundle
}

func (h *pagedSyncTestLibrary) ApplySyncBundle(bundle SyncBundle, authorized func() bool) SyncBundle {
	if !h.MergeSyncBundle(bundle, authorized) {
		return SyncBundle{}
	}
	return h.LocalSyncBundle(authorized)
}

func (h *pagedSyncTestLibrary) LocalSyncBundle(authorized func() bool) SyncBundle {
	if !authorized() {
		return SyncBundle{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.local
}

func (h *pagedSyncTestLibrary) MergeSyncBundle(bundle SyncBundle, authorized func() bool) bool {
	if !authorized() {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.received = append(h.received, bundle)
	h.local.LocalPlaylists = append(h.local.LocalPlaylists, bundle.LocalPlaylists...)
	return true
}

func (h *pagedSyncTestLibrary) assertReceived(t *testing.T, want ...SyncBundle) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.received) != len(want) {
		t.Fatalf("merged %d bundles, want %d", len(h.received), len(want))
	}
	for i, bundle := range want {
		if !reflect.DeepEqual(h.received[i], bundle) {
			t.Errorf("received bundle %d differs from the uploaded library", i)
		}
	}
}

func largePagedLibrary(t *testing.T, id string) SyncBundle {
	t.Helper()
	tracks := make([]TrackDTO, 3500)
	titleSuffix := strings.Repeat("音🌙é", 150)
	for i := range tracks {
		tracks[i] = TrackDTO{
			VideoID:     fmt.Sprintf("%s-%d", id, i),
			Title:       fmt.Sprintf("Track %d %s", i, titleSuffix),
			Artist:      "音楽",
			DurationSec: 180 + i%60,
		}
	}
	bundle := SyncBundle{
		SenderID:       id,
		SenderName:     id,
		LocalPlaylists: []PlaylistSyncDTO{{SyncID: "local-" + id, Title: "Favorites 🎶 " + id, Tracks: tracks}},
		Episodes:       []EpisodeDTO{{VideoID: "podcast-" + id, PositionMs: 30000}},
	}
	encoded, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) <= maxMessageBytes || len(encoded) > maxSyncBundleBytes {
		t.Fatalf("test library has %d bytes, need more than %d and at most %d", len(encoded), maxMessageBytes, maxSyncBundleBytes)
	}
	return bundle
}

func TestPagedSyncExchangesLargeLibraries(t *testing.T) {
	for _, direction := range []struct{ sender, receiver string }{
		{sender: "first", receiver: "second"},
		{sender: "second", receiver: "first"},
	} {
		t.Run(direction.sender+"-to-"+direction.receiver, func(t *testing.T) {
			upload := largePagedLibrary(t, direction.sender)
			wantReply := largePagedLibrary(t, direction.receiver)
			// Give the fake live library its own slice so merging cannot change the expected reply.
			local := wantReply
			local.LocalPlaylists = append([]PlaylistSyncDTO(nil), wantReply.LocalPlaylists...)
			receiverLibrary := &pagedSyncTestLibrary{local: local}
			sender := testManager(t, direction.sender, nil)
			receiver := testManager(t, direction.receiver, receiverLibrary)
			pairDevices(t, sender, receiver)
			pairDevices(t, receiver, sender)
			peer := startTestServer(t, receiver)

			reply, err := sender.SendSync(t.Context(), peer, upload)
			if err != nil {
				t.Fatal(err)
			}
			receiverLibrary.assertReceived(t, upload)
			if !reflect.DeepEqual(reply, wantReply) {
				t.Fatal("reply differs from the receiver's pre-merge library")
			}
		})
	}
}

func TestPagedSyncDiscardsPartialUploadWhenPairingChanges(t *testing.T) {
	upload := largePagedLibrary(t, "sender")
	encoded, err := json.Marshal(upload)
	if err != nil {
		t.Fatal(err)
	}
	library := &pagedSyncTestLibrary{local: SyncBundle{SenderID: "receiver"}}
	sender := testManager(t, "sender", nil)
	receiver := testManager(t, "receiver", library)
	pairDevices(t, sender, receiver)
	pairDevices(t, receiver, sender)
	peer := startTestServer(t, receiver)
	client := testTLSClient(t, receiver, []tls.Certificate{sender.identity})
	client.Timeout = 10 * time.Second

	page := syncPage{
		SenderID:   sender.deviceID,
		TransferID: "00112233445566778899aabbccddeeff",
		Op:         "upload",
		Data:       encoded[:syncPageBytes],
	}
	var ack syncPage
	if err := requestJSON(t.Context(), client, peer.BaseURL()+syncPagePath, http.MethodPost, page, &ack); err != nil {
		t.Fatalf("first upload page: %v", err)
	}
	if ack.SenderID != receiver.deviceID || ack.TransferID != page.TransferID || ack.Op != page.Op || ack.Page != 0 || ack.Last || len(ack.Data) != 0 {
		t.Fatal("unexpected first-page acknowledgement")
	}
	library.assertReceived(t)

	if err := receiver.SetPairedPeer("", ""); err != nil {
		t.Fatal(err)
	}
	pairDevices(t, receiver, sender)
	page.Page = 1
	page.Data = encoded[syncPageBytes : 2*syncPageBytes]
	if err := requestJSON(t.Context(), client, peer.BaseURL()+syncPagePath, http.MethodPost, page, &ack); err == nil {
		t.Fatal("new pairing accepted a page from the previous transfer")
	}
	library.assertReceived(t)

	if _, err := sender.SendSync(t.Context(), peer, upload); err != nil {
		t.Fatalf("a fresh transfer after re-pairing failed: %v", err)
	}
	library.assertReceived(t, upload)
}

func TestPagedSyncFallsBackToOlderSecurePeer(t *testing.T) {
	library := &pagedSyncTestLibrary{local: SyncBundle{SenderID: "legacy"}}
	sender := testManager(t, "sender", nil)
	legacy := testManager(t, "legacy", library)
	pairDevices(t, sender, legacy)
	pairDevices(t, legacy, sender)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sync", legacy.protected(legacy.handleSync))
	server := httptest.NewUnstartedServer(mux)
	server.TLS = legacy.newServer(t.Context()).TLSConfig
	server.StartTLS()
	t.Cleanup(server.Close)
	peer := Peer{ID: legacy.DeviceID(), Host: "127.0.0.1", Port: server.Listener.Addr().(*net.TCPAddr).Port}
	upload := SyncBundle{
		SenderID: sender.DeviceID(),
		LocalPlaylists: []PlaylistSyncDTO{{SyncID: "local:small", Title: "Small", Tracks: []TrackDTO{
			{VideoID: "shared-track", Title: "Shared track"},
		}}},
	}
	reply, err := sender.SendSync(t.Context(), peer, upload)
	if err != nil {
		t.Fatal(err)
	}
	library.assertReceived(t, upload)
	if reply.SenderID != legacy.DeviceID() || !reflect.DeepEqual(reply.LocalPlaylists, upload.LocalPlaylists) {
		t.Fatal("incorrect legacy reply after the first page returned 404")
	}
}
