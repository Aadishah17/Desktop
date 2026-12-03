package lansync

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"sync/atomic"
	"time"
)

const maxMessageBytes = 4 << 20

// ErrMessageTooLarge reports an Echo Connect request or response over the wire limit.
var ErrMessageTooLarge = errors.New("Echo Connect message exceeds 4 MiB")

var errPeerRouteNotFound = errors.New("peer returned 404 Not Found")

type pairingSnapshot struct {
	peerPin
	revision uint64
}

func (m *Manager) currentPair() pairingSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel == nil {
		return pairingSnapshot{revision: m.pairRevision}
	}
	return pairingSnapshot{peerPin: m.pair, revision: m.pairRevision}
}

func (m *Manager) newServer(ctx context.Context) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/state", m.protected(m.handleState))
	mux.HandleFunc("/v1/control", m.protected(m.handleControl))
	mux.HandleFunc("/v1/handoff", m.protected(m.handleHandoff))
	mux.HandleFunc("/v1/episodes/sync", m.protected(m.handleEpisodesSync))
	mux.HandleFunc("/v1/sync", m.protected(m.handleSync))
	mux.HandleFunc(syncPagePath, m.protected(m.handleSyncPage))

	return &http.Server{
		TLSConfig: &tls.Config{
			Certificates:           []tls.Certificate{m.identity},
			MinVersion:             tls.VersionTLS12,
			ClientAuth:             tls.RequireAnyClientCert,
			SessionTicketsDisabled: true,
			VerifyConnection: func(state tls.ConnectionState) error {
				if !m.currentPair().verifies(state.PeerCertificates) {
					return errUntrustedPeer
				}
				return nil
			},
		},
		Handler:           mux,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
}

type requestAuthorization struct {
	peerID string
	revision uint64
	valid  func() bool
}

func (m *Manager) protected(handler func(http.ResponseWriter, *http.Request, requestAuthorization)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A keep-alive connection may have been established before the user unpaired.
		pair := m.currentPair()
		if r.TLS == nil || !pair.verifies(r.TLS.PeerCertificates) {
			http.Error(w, "Echo Connect pairing required", http.StatusForbidden)
			return
		}
		ctx := r.Context()
		auth := requestAuthorization{peerID: pair.id, revision: pair.revision, valid: func() bool {
			return ctx.Err() == nil && m.currentPair() == pair
		}}
		if auth.check(w) {
			handler(w, r, auth)
		}
	}
}

func (a requestAuthorization) check(w http.ResponseWriter) bool {
	if !a.valid() {
		http.Error(w, "Echo Connect pairing required", http.StatusForbidden)
		return false
	}
	return true
}

func (a requestAuthorization) decodeRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.ContentLength > maxMessageBytes {
		http.Error(w, ErrMessageTooLarge.Error(), http.StatusRequestEntityTooLarge)
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMessageBytes))
	err := decoder.Decode(dst)
	if err == nil {
		err = decoder.Decode(new(json.RawMessage))
		if err == io.EOF {
			return a.check(w)
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, ErrMessageTooLarge.Error(), http.StatusRequestEntityTooLarge)
		return false
	}
	http.Error(w, "invalid Echo Connect message", http.StatusBadRequest)
	return false
}

func (a requestAuthorization) writeReply(w http.ResponseWriter, reply any) {
	data, err := json.Marshal(reply)
	if err != nil {
		http.Error(w, "could not encode Echo Connect response", http.StatusInternalServerError)
		return
	}
	if a.check(w) {
		if len(data) > maxMessageBytes {
			http.Error(w, ErrMessageTooLarge.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}
}

func (m *Manager) FetchState(ctx context.Context, peer Peer) (PeerState, error) {
	var out PeerState
	err := m.request(ctx, peer, http.MethodGet, "/v1/state", nil, &out)
	if err == nil && out.DeviceID != peer.ID {
		err = errUntrustedPeer
	}
	return out, err
}

func (m *Manager) SendControl(ctx context.Context, peer Peer, cmd ControlCommand) (PeerState, error) {
	var out PeerState
	err := m.request(ctx, peer, http.MethodPost, "/v1/control", cmd, &out)
	if err == nil && out.DeviceID != peer.ID {
		err = errUntrustedPeer
	}
	return out, err
}

// ErrHandoffNotSent indicates that the request did not obtain a connection.
var ErrHandoffNotSent = errors.New("Echo Connect handoff was not sent")

func (m *Manager) SendHandoff(ctx context.Context, peer Peer, payload HandoffPayload) (PeerState, error) {
	var deliveryPossible atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { deliveryPossible.Store(true) },
	})
	var out PeerState
	err := m.request(ctx, peer, http.MethodPost, "/v1/handoff", payload, &out)
	if err == nil && out.DeviceID != peer.ID {
		err = errUntrustedPeer
	}
	if err != nil && !deliveryPossible.Load() {
		err = errors.Join(ErrHandoffNotSent, err)
	}
	return out, err
}

func (m *Manager) SyncEpisodes(ctx context.Context, peer Peer, episodes []EpisodeDTO) ([]EpisodeDTO, error) {
	var out EpisodesSyncPayload
	err := m.request(ctx, peer, http.MethodPost, "/v1/episodes/sync", EpisodesSyncPayload{Episodes: episodes}, &out)
	return out.Episodes, err
}

func (m *Manager) request(ctx context.Context, peer Peer, method, path string, body, out any) error {
	return m.requestForPair(ctx, m.currentPair(), peer, method, path, body, out, 5*time.Second)
}

func (m *Manager) requestForPair(ctx context.Context, pin pairingSnapshot, peer Peer, method, path string, body, out any, timeout time.Duration) error {
	if pin.id == "" || pin.id != peer.ID || m.currentPair() != pin {
		return errUntrustedPeer
	}
	if _, err := netip.ParseAddr(peer.Host); err != nil || peer.Port < 1 || peer.Port > 65535 {
		return errors.New("invalid Echo Connect peer address")
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: 900 * time.Millisecond}).DialContext,
			TLSClientConfig: &tls.Config{
				Certificates: []tls.Certificate{m.identity},
				MinVersion:   tls.VersionTLS12,
				// Discovery gives an address, not a certificate name or authority.
				// Verify the exact certificate from the user's pairing card instead.
				InsecureSkipVerify: true,
				VerifyConnection: func(state tls.ConnectionState) error {
					if m.currentPair() != pin || !pin.verifies(state.PeerCertificates) {
						return errUntrustedPeer
					}
					return nil
				},
			},
			DisableKeepAlives: true,
		},
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	err := requestJSON(ctx, client, peer.BaseURL()+path, method, body, out)
	if err != nil && ctx.Err() == nil && peer.Host != "127.0.0.1" && peer.Port != m.Port() {
		var netErr *net.OpError
		// A failed write or read may have applied the command. Retry POST only after a dial failure.
		if method == http.MethodGet || (errors.As(err, &netErr) && netErr.Op == "dial") {
			peer.Host = "127.0.0.1"
			err = requestJSON(ctx, client, peer.BaseURL()+path, method, body, out)
		}
	}
	if err == nil && m.currentPair() != pin {
		return errUntrustedPeer
	}
	return err
}

func requestJSON(ctx context.Context, client *http.Client, url, method string, body, out any) error {
	var encoded []byte
	if body != nil {
		var err error
		encoded, err = json.Marshal(body)
		if err != nil {
			return err
		}
		if len(encoded) > maxMessageBytes {
			return ErrMessageTooLarge
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return ErrMessageTooLarge
	}
	if resp.StatusCode == http.StatusNotFound {
		return errPeerRouteNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("peer returned %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMessageBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxMessageBytes {
		return ErrMessageTooLarge
	}
	return json.Unmarshal(data, out)
}

// The pairing card gives us an identity even when multicast discovery is unavailable.
func (m *Manager) usbDiscoveryLoop(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		pin := m.currentPair()
		if pin.id != "" && m.Port() != preferredAndroidPort {
			candidate := Peer{ID: pin.id, Host: "127.0.0.1", Port: preferredAndroidPort}
			probe, cancel := context.WithTimeout(ctx, time.Second)
			state, err := m.FetchState(probe, candidate)
			cancel()
			var peer *Peer
			if err == nil {
				candidate.Name, candidate.Platform, candidate.LastSeen = state.DeviceName, state.Platform, time.Now()
				peer = &candidate
			}
			m.mu.Lock()
			changed := ctx.Err() == nil && m.pairRevision == pin.revision && ((m.usb == nil) != (peer == nil) ||
				m.usb != nil && peer != nil && (m.usb.Name != peer.Name || m.usb.Platform != peer.Platform))
			if changed {
				m.usb = peer
			}
			m.mu.Unlock()
			if changed && m.handler != nil {
				m.handler.OnPeersChanged(m.Peers())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
