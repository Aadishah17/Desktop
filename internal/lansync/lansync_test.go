package lansync

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"
)

func TestMessageLimitUsesEncodedBytes(t *testing.T) {
	auth := requestAuthorization{valid: func() bool { return true }}
	full := strings.Repeat("é", (maxMessageBytes-2)/2)
	oversized := full + "!"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input string
		if r.Method == http.MethodGet {
			auth.writeReply(w, oversized)
		} else if auth.decodeRequest(w, r, &input) {
			auth.writeReply(w, input)
		}
	}))
	defer server.Close()

	var reply string
	if err := requestJSON(t.Context(), server.Client(), server.URL, http.MethodPost, full, &reply); err != nil || reply != full {
		t.Fatalf("message at the wire limit did not round trip: %v", err)
	}
	if err := requestJSON(t.Context(), server.Client(), server.URL, http.MethodPost, oversized, &reply); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("oversized outgoing message returned %v", err)
	}
	if err := requestJSON(t.Context(), server.Client(), server.URL, http.MethodGet, nil, &reply); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("oversized reply returned %v", err)
	}

	encoded, err := json.Marshal(oversized)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/sync", strings.NewReader(string(encoded)))
	recorder := httptest.NewRecorder()
	if auth.decodeRequest(recorder, request, &reply) || recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized inbound message returned HTTP %d", recorder.Code)
	}
}

type fakeHandler struct {
	state    PeerState
	episodes []EpisodeDTO
	synced   SyncBundle
}

type unavailableEpisodeHandler struct{ fakeHandler }

func (*unavailableEpisodeHandler) MergeEpisodes([]EpisodeDTO, func() bool) []EpisodeDTO {
	return nil
}

func (f *fakeHandler) GetState(authorized func() bool) PeerState {
	if !authorized() {
		return PeerState{}
	}
	return f.state
}

func (f *fakeHandler) ApplyControl(cmd ControlCommand, authorized func() bool) PeerState {
	if !authorized() {
		return PeerState{}
	}
	switch cmd.Action {
	case "play":
		f.state.Playing = true
	case "pause":
		f.state.Playing = false
	case "seek":
		f.state.PositionMs = cmd.PositionMs
	case "volume":
		f.state.Volume = cmd.Volume
	}
	return f.state
}
func (f *fakeHandler) ApplyHandoff(payload HandoffPayload, authorized func() bool) PeerState {
	if !authorized() {
		return PeerState{}
	}
	f.state.Queue = payload.Items
	f.state.Index = payload.Index
	f.state.PositionMs = payload.PositionMs
	f.state.Source = payload.Source
	f.state.Playing = payload.PlayImmediately
	f.episodes = MergeEpisodeLists(f.episodes, payload.Episodes)
	return f.state
}
func (f *fakeHandler) MergeEpisodes(episodes []EpisodeDTO, authorized func() bool) []EpisodeDTO {
	if !authorized() {
		return nil
	}
	f.episodes = MergeEpisodeLists(f.episodes, episodes)
	return f.episodes
}
func (f *fakeHandler) OnPeersChanged([]Peer) {}
func (f *fakeHandler) ApplySyncBundle(b SyncBundle, authorized func() bool) SyncBundle {
	if !authorized() {
		return SyncBundle{}
	}
	b.SenderID = f.state.DeviceID
	return b
}

func (f *fakeHandler) LocalSyncBundle(authorized func() bool) SyncBundle {
	if !authorized() {
		return SyncBundle{}
	}
	reply := f.synced
	reply.SenderID = f.state.DeviceID
	return reply
}

func (f *fakeHandler) MergeSyncBundle(bundle SyncBundle, authorized func() bool) bool {
	if !authorized() {
		return false
	}
	f.synced = bundle
	return true
}

func TestMDNSPacketRoundtrip(t *testing.T) {
	pkt := buildServiceResponse(
		ServiceType,
		"EchoMusic-abc123."+ServiceType,
		"echomusic-abc123.local.",
		42420,
		net.IPv4(192, 168, 1, 55),
		map[string]string{
			"id":       "abc123",
			"name":     "Pixel 7a",
			"platform": "android",
			"version":  "2",
		},
	)

	msg, err := parseDNSMessage(pkt)
	if err != nil {
		t.Fatalf("parseDNSMessage failed: %v", err)
	}
	if !msg.isResponse {
		t.Fatal("expected response packet")
	}

	svc := newMDNSService("desktop-1", "MacBook", "desktop", 50000, nil)
	svc.handlePacket(nil, &net.UDPAddr{IP: net.IPv4(192, 168, 1, 55), Port: 5353}, pkt)

	peers := svc.Peers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 peer, got %d", len(peers))
	}
	if peers[0].ID != "abc123" || peers[0].Name != "Pixel 7a" || peers[0].Platform != "android" || peers[0].Port != 42420 {
		t.Fatalf("unexpected peer: %+v", peers[0])
	}
}

func TestPairedControlHandoffAndSync(t *testing.T) {
	h := &fakeHandler{
		state: PeerState{
			DeviceID:   "desk-1",
			DeviceName: "Mac",
			Platform:   "desktop",
			Volume:     0.5,
		},
		episodes: []EpisodeDTO{{VideoID: "ep1", PositionMs: 30000, UpdatedAt: 100}},
		synced: SyncBundle{LocalPlaylists: []PlaylistSyncDTO{{Title: "Local Favorites"}}},
	}
	server := testManager(t, "desk-1", h)
	mgr := testManager(t, "phone-1", nil)
	pairDevices(t, server, mgr)
	pairDevices(t, mgr, server)
	peer := startTestServer(t, server)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	st, err := mgr.SendControl(ctx, peer, ControlCommand{Action: "volume", Volume: 0.85})
	if err != nil || st.Volume != 0.85 {
		t.Fatalf("volume control failed: st=%+v err=%v", st, err)
	}

	st, err = mgr.SendHandoff(ctx, peer, HandoffPayload{
		Items:           []TrackDTO{{VideoID: "song1", Title: "Hello", Artist: "Adele"}},
		Index:           0,
		PositionMs:      42500,
		PlayImmediately: true,
		Episodes:        []EpisodeDTO{{VideoID: "ep1", PositionMs: 90000, UpdatedAt: 200}},
	})
	if err != nil || !st.Playing || st.PositionMs != 42500 || len(st.Queue) != 1 {
		t.Fatalf("handoff failed: st=%+v err=%v", st, err)
	}

	merged, err := mgr.SyncEpisodes(ctx, peer, []EpisodeDTO{{VideoID: "ep2", PositionMs: 12000, UpdatedAt: 150}})
	if err != nil || len(merged) != 2 {
		t.Fatalf("episode sync failed: merged=%+v err=%v", merged, err)
	}
	var bundle SyncBundle
	if err := json.Unmarshal([]byte(`{"googleAccount":{"cookie":"test-only"},"localPlaylists":[{"syncId":"local-1","title":"Favorites"}]}`), &bundle); err != nil {
		t.Fatal(err)
	}
	synced, err := mgr.SendSync(ctx, peer, bundle)
	if err != nil || len(synced.LocalPlaylists) != 1 {
		t.Fatalf("playlist sync failed: %+v, %v", synced, err)
	}
	data, err := json.Marshal(synced)
	if err != nil || strings.Contains(string(data), "test-only") || strings.Contains(string(data), "googleAccount") {
		t.Fatalf("legacy account field was not discarded: %s, %v", data, err)
	}
}

func TestHandoffReportsWhenNoConnectionWasMade(t *testing.T) {
	sender := testManager(t, "sender", nil)
	receiver := testManager(t, "receiver", &fakeHandler{state: PeerState{DeviceID: "receiver"}})
	pairDevices(t, sender, receiver)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	_, err = sender.SendHandoff(t.Context(), Peer{ID: "receiver", Host: "127.0.0.1", Port: port}, HandoffPayload{})
	if !errors.Is(err, ErrHandoffNotSent) {
		t.Fatalf("dial failure did not report that the command was unsent: %v", err)
	}
}

func TestEpisodeSyncDistinguishesEmptyFromUnavailable(t *testing.T) {
	for _, test := range []struct {
		name    string
		handler Handler
		wantErr bool
	}{
		{"empty", &fakeHandler{}, false},
		{"unavailable", &unavailableEpisodeHandler{}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := testManager(t, "desktop", test.handler)
			phone := testManager(t, "phone", nil)
			pairDevices(t, server, phone)
			pairDevices(t, phone, server)
			peer := startTestServer(t, server)
			episodes, err := phone.SyncEpisodes(t.Context(), peer, nil)
			if (err != nil) != test.wantErr || !test.wantErr && (episodes == nil || len(episodes) != 0) {
				t.Fatalf("episode sync returned %v, %v", episodes, err)
			}
		})
	}
}

func TestOnlyThePairedCertificateIsAccepted(t *testing.T) {
	server := testManager(t, "desk-1", &fakeHandler{state: PeerState{DeviceID: "desk-1"}})
	paired := testManager(t, "phone-1", nil)
	stranger := testManager(t, "other-1", nil)
	peer := startTestServer(t, server)
	ctx := context.Background()
	if _, err := paired.FetchState(ctx, peer); err == nil {
		t.Fatal("unpaired client sent a request")
	}
	pairDevices(t, server, paired)
	pairDevices(t, stranger, server)
	if _, err := stranger.FetchState(ctx, peer); err == nil {
		t.Fatal("server accepted a different client certificate")
	}
	_, wrongPin, err := ParsePairingCode(stranger.PairingCode())
	if err != nil {
		t.Fatal(err)
	}
	if err := paired.SetPairedPeer(server.deviceID, wrongPin); err != nil {
		t.Fatal(err)
	}
	if _, err := paired.FetchState(ctx, peer); err == nil {
		t.Fatal("client accepted a different server certificate")
	}

	plain := &http.Client{Timeout: time.Second}
	if response, err := plain.Get(strings.Replace(peer.BaseURL(), "https://", "http://", 1) + "/v1/state"); err == nil {
		response.Body.Close()
		if response.StatusCode == http.StatusOK {
			t.Fatal("server accepted plaintext HTTP")
		}
	}

	withoutCertificate := testTLSClient(t, server, nil)
	if response, err := withoutCertificate.Get(peer.BaseURL() + "/v1/state"); err == nil {
		response.Body.Close()
		t.Fatal("server accepted HTTPS without a client certificate")
	}
}

func TestUnpairRevokesExistingConnections(t *testing.T) {
	server := testManager(t, "desk-1", &fakeHandler{state: PeerState{DeviceID: "desk-1"}})
	paired := testManager(t, "phone-1", nil)
	pairDevices(t, server, paired)
	peer := startTestServer(t, server)
	client := testTLSClient(t, server, []tls.Certificate{paired.identity})
	stateURL := peer.BaseURL() + "/v1/state"
	response, err := client.Get(stateURL)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("paired request failed: %s", response.Status)
	}
	if err := server.SetPairedPeer("", ""); err != nil {
		t.Fatal(err)
	}
	var reused bool
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stateURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if !reused || response.StatusCode != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 on reused connection, got %s (reused=%t)", response.Status, reused)
	}
}

type delayedControlHandler struct {
	fakeHandler
	queued  chan struct{}
	release chan struct{}
}

func (h *delayedControlHandler) ApplyControl(cmd ControlCommand, authorized func() bool) PeerState {
	close(h.queued)
	<-h.release
	return h.fakeHandler.ApplyControl(cmd, authorized)
}

func TestQueuedControlCannotSurviveUnpairAndRePair(t *testing.T) {
	h := &delayedControlHandler{
		fakeHandler: fakeHandler{state: PeerState{DeviceID: "desk-1"}},
		queued:      make(chan struct{}),
		release:     make(chan struct{}),
	}
	defer close(h.release)
	server := testManager(t, "desk-1", h)
	client := testManager(t, "phone-1", nil)
	pairDevices(t, server, client)
	pairDevices(t, client, server)
	peer := startTestServer(t, server)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := client.SendControl(ctx, peer, ControlCommand{Action: "play"})
		result <- err
	}()
	select {
	case <-h.queued:
	case <-ctx.Done():
		t.Fatal("control request did not reach the handler")
	}
	if err := server.SetPairedPeer("", ""); err != nil {
		t.Fatal(err)
	}
	pairDevices(t, server, client)
	h.release <- struct{}{}
	if err := <-result; err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("queued request was not rejected: %v", err)
	}
	if h.state.Playing {
		t.Fatal("queued control changed playback after pairing was replaced")
	}
}

func TestIdentityPersistsAndPairingCardsAreStrict(t *testing.T) {
	dir := t.TempDir()
	first, err := NewManager("desk_1", "Desktop", "desktop", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewManager("desk_1", "Desktop", "desktop", dir, nil)
	if err != nil || first.PairingCode() != second.PairingCode() {
		t.Fatalf("identity changed on reload: %v", err)
	}
	id, fingerprint, err := ParsePairingCode(" " + first.PairingCode() + "\n")
	if err != nil || id != "desk_1" || len(fingerprint) != 64 {
		t.Fatalf("could not read valid key: %v", err)
	}
	for _, code := range []string{"123456", "echoconnect-v2:ü:" + fingerprint, "echoconnect-v2:device:" + strings.Repeat("A", 64), "echoconnect-v2:device:" + fingerprint[:63]} {
		if _, _, err := ParsePairingCode(code); err == nil {
			t.Errorf("accepted invalid pairing code %q", code)
		}
	}
}

func testManager(t *testing.T, id string, handler Handler) *Manager {
	t.Helper()
	mgr, err := NewManager(id, id, "desktop", t.TempDir(), handler)
	if err != nil {
		t.Fatal(err)
	}
	_, mgr.cancel = context.WithCancel(context.Background())
	t.Cleanup(mgr.Stop)
	return mgr
}

func pairDevices(t *testing.T, mgr, peer *Manager) {
	t.Helper()
	id, fingerprint, err := ParsePairingCode(peer.PairingCode())
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetPairedPeer(id, fingerprint); err != nil {
		t.Fatal(err)
	}
}

func startTestServer(t *testing.T, mgr *Manager) Peer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := mgr.newServer(context.Background())
	mgr.srv = srv
	mgr.ln = ln
	mgr.port = ln.Addr().(*net.TCPAddr).Port
	go func() { _ = srv.Serve(tls.NewListener(ln, srv.TLSConfig)) }()
	return Peer{ID: mgr.deviceID, Host: "127.0.0.1", Port: mgr.port}
}

func testTLSClient(t *testing.T, server *Manager, certificates []tls.Certificate) *http.Client {
	t.Helper()
	id, fingerprint, err := ParsePairingCode(server.PairingCode())
	if err != nil {
		t.Fatal(err)
	}
	pin, err := newPeerPin(id, fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{
		Certificates:       certificates,
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if !pin.verifies(state.PeerCertificates) {
				return errUntrustedPeer
			}
			return nil
		},
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: time.Second}
}
