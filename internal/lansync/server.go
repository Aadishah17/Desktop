package lansync

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EchoMusicApp/Echo-Music/internal/proc"
)

// TrackDTO is the wire representation of a queued song or podcast episode shared between Android and Desktop.
type TrackDTO struct {
	VideoID     string `json:"videoId"`
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Album       string `json:"album,omitempty"`
	DurationSec int    `json:"durationSec,omitempty"`
	Thumbnail   string `json:"thumbnail,omitempty"`
	IsPodcast   bool   `json:"isPodcast,omitempty"`
}

// EpisodeDTO represents podcast episode listening progress synced between devices.
type EpisodeDTO struct {
	VideoID    string `json:"videoId"`
	PositionMs int64  `json:"positionMs"`
	DurationMs int64  `json:"durationMs,omitempty"`
	Finished   bool   `json:"finished,omitempty"`
	UpdatedAt  int64  `json:"updatedAt,omitempty"`
	Title      string `json:"title,omitempty"`
	Show       string `json:"show,omitempty"`
	Thumbnail  string `json:"thumbnail,omitempty"`
}

// PeerState is returned by GET /v1/state and POST /v1/control.
type PeerState struct {
	DeviceID   string       `json:"deviceId"`
	DeviceName string       `json:"deviceName"`
	Platform   string       `json:"platform"`
	Playing    bool         `json:"playing"`
	Volume     float64      `json:"volume"`
	PositionMs int64        `json:"positionMs"`
	DurationMs int64        `json:"durationMs"`
	Shuffle    bool         `json:"shuffle"`
	Repeat     string       `json:"repeat"`
	Current    *TrackDTO    `json:"current,omitempty"`
	Queue      []TrackDTO   `json:"queue"`
	Index      int          `json:"index"`
	Source     string       `json:"source,omitempty"`
	Episodes   []EpisodeDTO `json:"episodes,omitempty"`
	UpdatedAt  int64        `json:"updatedAt"`
}

// ControlCommand is sent to POST /v1/control for Echo Connect remote control.
type ControlCommand struct {
	Action           string    `json:"action"` // play, pause, toggle, next, previous, seek, volume, play_index, queue_add, shuffle, repeat
	PositionMs       int64     `json:"positionMs,omitempty"`
	Volume           float64   `json:"volume,omitempty"`
	Index            int       `json:"index,omitempty"`
	Shuffle          *bool     `json:"shuffle,omitempty"`
	Repeat           string    `json:"repeat,omitempty"`
	ControllerPeerID string    `json:"controllerPeerId,omitempty"`
	Item             *TrackDTO `json:"item,omitempty"`
}

// HandoffPayload is sent to POST /v1/handoff to transfer playback and Up Next queue to a peer.
type HandoffPayload struct {
	Items           []TrackDTO   `json:"items"`
	Index           int          `json:"index"`
	PositionMs      int64        `json:"positionMs"`
	Source          string       `json:"source,omitempty"`
	PlayImmediately bool         `json:"playImmediately"`
	Episodes        []EpisodeDTO `json:"episodes,omitempty"`
}

// EpisodesSyncPayload is exchanged on POST /v1/episodes/sync.
type EpisodesSyncPayload struct {
	Episodes []EpisodeDTO `json:"episodes"`
}

// PlaylistSyncDTO represents a local or Spotify playlist synced between paired devices.
type PlaylistSyncDTO struct {
	SyncID      string     `json:"syncId"`
	Title       string     `json:"title"`
	Thumbnail   string     `json:"thumbnail,omitempty"`
	IsSpotify   bool       `json:"isSpotify,omitempty"`
	UpdatedAtMs int64      `json:"updatedAtMs,omitempty"`
	Tracks      []TrackDTO `json:"tracks"`
}

// SyncBundle holds the library content exchanged between paired devices.
type SyncBundle struct {
	SenderID         string            `json:"senderId"`
	SenderName       string            `json:"senderName"`
	SentAtMs         int64             `json:"sentAtMs"`
	LocalPlaylists   []PlaylistSyncDTO `json:"localPlaylists,omitempty"`
	SpotifyPlaylists []PlaylistSyncDTO `json:"spotifyPlaylists,omitempty"`
	Episodes         []EpisodeDTO      `json:"episodes,omitempty"`
}

// Handler bridges the LAN Sync HTTP server to the host app's main-thread state.
// Check authorized on the main thread before reading or changing protected state.
type Handler interface {
	GetState(authorized func() bool) PeerState
	ApplyControl(cmd ControlCommand, authorized func() bool) PeerState
	ApplyHandoff(payload HandoffPayload, authorized func() bool) PeerState
	// MergeEpisodes returns nil when the queued merge could not run.
	MergeEpisodes(episodes []EpisodeDTO, authorized func() bool) []EpisodeDTO
	OnPeersChanged(peers []Peer)
	ApplySyncBundle(bundle SyncBundle, authorized func() bool) SyncBundle
	LocalSyncBundle(authorized func() bool) SyncBundle
	MergeSyncBundle(bundle SyncBundle, authorized func() bool) bool
}

type Manager struct {
	deviceID   string
	deviceName string
	platform   string
	handler    Handler
	identity   tls.Certificate

	mu           sync.Mutex
	cancel       context.CancelFunc
	srv          *http.Server
	ln           net.Listener
	mdns         *mdnsService
	port         int
	pair         peerPin
	pairRevision uint64
	usb          *Peer
	syncTransfer *syncTransfer
}

func NewManager(deviceID, deviceName, platform, identityDir string, handler Handler) (*Manager, error) {
	if deviceID == "" {
		deviceID = randomHexID()
	}
	if !validDeviceID(deviceID) {
		return nil, fmt.Errorf("invalid Echo Connect device ID")
	}
	if strings.TrimSpace(deviceName) == "" {
		deviceName = defaultDeviceName()
	}
	if platform == "" {
		platform = "desktop"
	}
	identity, err := loadIdentity(identityDir)
	if err != nil {
		return nil, fmt.Errorf("load Echo Connect identity: %w", err)
	}
	return &Manager{
		deviceID:   deviceID,
		deviceName: deviceName,
		platform:   platform,
		handler:    handler,
		identity:   identity,
	}, nil
}

func (m *Manager) DeviceID() string   { return m.deviceID }
func (m *Manager) DeviceName() string { return m.deviceName }

func (m *Manager) PairingCode() string {
	fingerprint := sha256.Sum256(m.identity.Certificate[0])
	return pairingPrefix + ":" + m.deviceID + ":" + hex.EncodeToString(fingerprint[:])
}

func (m *Manager) SetPairedPeer(deviceID, fingerprint string) error {
	var pair peerPin
	if deviceID != "" || fingerprint != "" {
		var err error
		pair, err = newPeerPin(deviceID, fingerprint)
		if err != nil {
			return err
		}
		if pair.id == m.deviceID || pair.fingerprint == sha256.Sum256(m.identity.Certificate[0]) {
			return fmt.Errorf("enter the other device's Echo Connect pairing code")
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pair != pair {
		m.pair = pair
		m.pairRevision++
		m.usb = nil
		m.clearSyncTransferLocked()
	}
	return nil
}

func (m *Manager) Port() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.port
}

const (
	preferredDesktopPort = 45871
	preferredAndroidPort = 45870
)

func (m *Manager) Start(parent context.Context) error {
	m.mu.Lock()
	if m.cancel != nil {
		m.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(parent)
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", preferredDesktopPort))
	if err != nil {
		ln, err = net.Listen("tcp", ":0")
	}
	if err != nil {
		cancel()
		m.mu.Unlock()
		return err
	}
	tcpAddr, _ := ln.Addr().(*net.TCPAddr)
	port := 0
	if tcpAddr != nil {
		port = tcpAddr.Port
	}

	srv := m.newServer(ctx)
	mdns := newMDNSService(m.deviceID, m.deviceName, m.platform, port, func([]Peer) {
		if m.handler != nil && ctx.Err() == nil {
			m.handler.OnPeersChanged(m.Peers())
		}
	})

	m.cancel = cancel
	m.srv = srv
	m.ln = ln
	m.port = port
	m.mdns = mdns
	m.mu.Unlock()

	go func() {
		_ = srv.Serve(tls.NewListener(ln, srv.TLSConfig))
	}()

	if err := mdns.Start(ctx); err != nil {
		// Paired peers can still reach the TLS server over USB without multicast.
		_ = err
	}
	go m.adbBridgeLoop(ctx, port)
	go m.usbDiscoveryLoop(ctx)
	return nil
}

func findADBPath() string {
	if p, err := exec.LookPath("adb"); err == nil {
		return p
	}
	name := "adb"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	candidates := []string{"/opt/homebrew/bin/adb", "/usr/local/bin/adb"}
	for _, dir := range []string{os.Getenv("ANDROID_HOME"), os.Getenv("ANDROID_SDK_ROOT")} {
		if dir != "" {
			candidates = append(candidates, filepath.Join(dir, "platform-tools", name))
		}
	}
	if dir := os.Getenv("LOCALAPPDATA"); runtime.GOOS == "windows" && dir != "" {
		candidates = append(candidates, filepath.Join(dir, "Android", "Sdk", "platform-tools", name))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, "Library", "Android", "sdk", "platform-tools", name),
			filepath.Join(home, "Android", "Sdk", "platform-tools", name))
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

// adbBridgeLoop sets up adb reverse/forward tunnels when an Android device is attached over USB,
// allowing Echo Connect to work seamlessly even on Wi-Fi networks with AP/client isolation.
func (m *Manager) adbBridgeLoop(ctx context.Context, desktopPort int) {
	adbPath := findADBPath()
	if adbPath == "" {
		return
	}
	syncTunnels := func() {
		if m.currentPair().id == "" {
			return
		}
		if desktopPort > 0 {
			cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			_ = proc.Command(cctx, adbPath, "reverse", fmt.Sprintf("tcp:%d", desktopPort), fmt.Sprintf("tcp:%d", desktopPort)).Run()
			cancel()
		}
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = proc.Command(cctx, adbPath, "forward", fmt.Sprintf("tcp:%d", preferredAndroidPort), fmt.Sprintf("tcp:%d", preferredAndroidPort)).Run()
		cancel()
	}
	syncTunnels()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			syncTunnels()
		}
	}
}

func (m *Manager) Stop() {
	m.mu.Lock()
	cancel := m.cancel
	srv := m.srv
	ln := m.ln
	mdns := m.mdns
	m.cancel = nil
	m.pairRevision++
	m.srv = nil
	m.ln = nil
	m.mdns = nil
	m.port = 0
	m.usb = nil
	m.clearSyncTransferLocked()
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if mdns != nil {
		mdns.Stop()
	}
	if srv != nil {
		_ = srv.Close()
	}
	if ln != nil {
		_ = ln.Close()
	}
}

func (m *Manager) Peers() []Peer {
	m.mu.Lock()
	mdns := m.mdns
	usb := m.usb
	m.mu.Unlock()
	var peers []Peer
	if mdns != nil {
		peers = mdns.Peers()
	}
	if usb != nil {
		discovered := false
		for _, p := range peers {
			discovered = discovered || p.ID == usb.ID
		}
		if !discovered {
			peers = append(peers, *usb)
		}
	}
	sort.Slice(peers, func(i, j int) bool {
		return strings.ToLower(peers[i].Name) < strings.ToLower(peers[j].Name)
	})
	return peers
}

func (m *Manager) handleState(w http.ResponseWriter, r *http.Request, auth requestAuthorization) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth.writeReply(w, m.handler.GetState(auth.valid))
}

func (m *Manager) handleControl(w http.ResponseWriter, r *http.Request, auth requestAuthorization) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var cmd ControlCommand
	if !auth.decodeRequest(w, r, &cmd) {
		return
	}
	if cmd.ControllerPeerID != "" && cmd.ControllerPeerID != auth.peerID {
		http.Error(w, "wrong Echo Connect peer", http.StatusForbidden)
		return
	}
	auth.writeReply(w, m.handler.ApplyControl(cmd, auth.valid))
}

func (m *Manager) handleHandoff(w http.ResponseWriter, r *http.Request, auth requestAuthorization) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var payload HandoffPayload
	if !auth.decodeRequest(w, r, &payload) {
		return
	}
	auth.writeReply(w, m.handler.ApplyHandoff(payload, auth.valid))
}

func (m *Manager) handleEpisodesSync(w http.ResponseWriter, r *http.Request, auth requestAuthorization) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var payload EpisodesSyncPayload
	if !auth.decodeRequest(w, r, &payload) {
		return
	}
	merged := m.handler.MergeEpisodes(payload.Episodes, auth.valid)
	if merged == nil {
		if auth.check(w) {
			http.Error(w, "Echo Connect episode sync unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	auth.writeReply(w, EpisodesSyncPayload{Episodes: merged})
}

func (m *Manager) handleSync(w http.ResponseWriter, r *http.Request, auth requestAuthorization) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var bundle SyncBundle
	if !auth.decodeRequest(w, r, &bundle) {
		return
	}
	if bundle.SenderID != auth.peerID {
		http.Error(w, "wrong Echo Connect peer", http.StatusForbidden)
		return
	}
	auth.writeReply(w, m.handler.ApplySyncBundle(bundle, auth.valid))
}

// MergeEpisodeLists merges local and remote podcast episode progress slices, preferring finished
// episodes and further playback positions (or newer updatedAt timestamps when available).
func MergeEpisodeLists(local, remote []EpisodeDTO) []EpisodeDTO {
	byID := make(map[string]EpisodeDTO, len(local)+len(remote))
	mergeOne := func(ep EpisodeDTO) {
		if ep.VideoID == "" {
			return
		}
		cur, exists := byID[ep.VideoID]
		if !exists {
			byID[ep.VideoID] = ep
			return
		}
		winner := cur
		switch {
		case ep.Finished && !cur.Finished:
			winner = ep
		case cur.Finished && !ep.Finished:
			winner = cur
		case ep.UpdatedAt > 0 && cur.UpdatedAt > 0 && ep.UpdatedAt != cur.UpdatedAt:
			if ep.UpdatedAt > cur.UpdatedAt {
				winner = ep
			}
		case ep.PositionMs > cur.PositionMs:
			winner = ep
		}
		// Preserve richest metadata across both sides.
		if winner.Title == "" {
			winner.Title = firstNonEmpty(ep.Title, cur.Title)
		}
		if winner.Show == "" {
			winner.Show = firstNonEmpty(ep.Show, cur.Show)
		}
		if winner.Thumbnail == "" {
			winner.Thumbnail = firstNonEmpty(ep.Thumbnail, cur.Thumbnail)
		}
		if winner.DurationMs == 0 {
			winner.DurationMs = max(ep.DurationMs, cur.DurationMs)
		}
		byID[ep.VideoID] = winner
	}
	for _, ep := range local {
		mergeOne(ep)
	}
	for _, ep := range remote {
		mergeOne(ep)
	}
	out := make([]EpisodeDTO, 0, len(byID))
	for _, ep := range byID {
		out = append(out, ep)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].VideoID < out[j].VideoID
	})
	return out
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func randomHexID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func defaultDeviceName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "Echo Desktop"
	}
	h = strings.TrimSuffix(h, ".local")
	return h
}
