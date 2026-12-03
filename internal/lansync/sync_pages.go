package lansync

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

const (
	syncPagePath         = "/v1/sync/page"
	syncPageBytes        = 2 << 20
	maxSyncBundleBytes   = 32 << 20
	maxSyncPages         = maxSyncBundleBytes / syncPageBytes
	syncTransferLifetime = 2 * time.Minute
	syncPageTimeout      = 45 * time.Second
)

// ErrSyncBundleTooLarge reports a library above the paged sync limit.
var ErrSyncBundleTooLarge = errors.New("Echo Connect library exceeds 32 MiB")

var errInvalidSyncPage = errors.New("invalid Echo Connect library sync page")

type syncPage struct {
	SenderID   string `json:"senderId"`
	TransferID string `json:"transferId"`
	Op         string `json:"op"`
	Page       int    `json:"page"`
	Data       []byte `json:"data,omitempty"`
	Last       bool   `json:"last,omitempty"`
}

func validTransferID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, ch := range id {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}

func (p syncPage) validData() bool {
	return len(p.Data) > 0 && len(p.Data) <= syncPageBytes &&
		(p.Last || len(p.Data) == syncPageBytes && p.Page+1 < maxSyncPages)
}

func (p syncPage) answers(request syncPage, peerID string) bool {
	return p.SenderID == peerID && p.TransferID == request.TransferID &&
		p.Op == request.Op && p.Page == request.Page
}

func (m *Manager) SendSync(ctx context.Context, peer Peer, bundle SyncBundle) (SyncBundle, error) {
	pin := m.currentPair()
	bundle.SenderID = m.deviceID
	data, err := json.Marshal(bundle)
	if err != nil {
		return SyncBundle{}, err
	}
	if len(data) > maxSyncBundleBytes {
		return SyncBundle{}, ErrSyncBundleTooLarge
	}

	ctx, cancel := context.WithTimeout(ctx, syncTransferLifetime)
	defer cancel()
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return SyncBundle{}, err
	}
	request := syncPage{SenderID: m.deviceID, TransferID: hex.EncodeToString(token[:]), Op: "upload"}
	for offset := 0; offset < len(data); offset += syncPageBytes {
		end := min(offset+syncPageBytes, len(data))
		request.Page, request.Data, request.Last = offset/syncPageBytes, data[offset:end], end == len(data)
		reply, err := m.requestSyncPage(ctx, pin, peer, request)
		if request.Page == 0 && errors.Is(err, errPeerRouteNotFound) {
			return m.sendLegacySync(ctx, pin, peer, bundle)
		}
		if err != nil {
			return SyncBundle{}, err
		}
		if len(reply.Data) != 0 || reply.Last != request.Last {
			return SyncBundle{}, errInvalidSyncPage
		}
	}

	request.Op, request.Data, request.Last = "download", nil, false
	var received []byte
	for page := range maxSyncPages {
		request.Page = page
		reply, err := m.requestSyncPage(ctx, pin, peer, request)
		if err != nil {
			return SyncBundle{}, err
		}
		if !reply.validData() {
			return SyncBundle{}, errInvalidSyncPage
		}
		received = append(received, reply.Data...)
		if reply.Last {
			var out SyncBundle
			if err := json.Unmarshal(received, &out); err != nil {
				return SyncBundle{}, err
			}
			if out.SenderID != peer.ID || m.currentPair() != pin {
				return SyncBundle{}, errUntrustedPeer
			}
			return out, nil
		}
	}
	return SyncBundle{}, errInvalidSyncPage
}

func (m *Manager) requestSyncPage(ctx context.Context, pin pairingSnapshot, peer Peer, request syncPage) (syncPage, error) {
	var reply syncPage
	err := m.requestForPair(ctx, pin, peer, http.MethodPost, syncPagePath, request, &reply, syncPageTimeout)
	if errors.Is(err, ErrMessageTooLarge) {
		err = ErrSyncBundleTooLarge
	}
	if err == nil && !reply.answers(request, peer.ID) {
		err = errInvalidSyncPage
	}
	return reply, err
}

func (m *Manager) sendLegacySync(ctx context.Context, pin pairingSnapshot, peer Peer, bundle SyncBundle) (SyncBundle, error) {
	var out SyncBundle
	err := m.requestForPair(ctx, pin, peer, http.MethodPost, "/v1/sync", bundle, &out, 5*time.Second)
	if err == nil && out.SenderID != peer.ID {
		err = errUntrustedPeer
	}
	return out, err
}

// A manager keeps one inbound transfer for the current pairing, guarded by its mutex.
type syncTransfer struct {
	id       string
	data     []byte
	applying bool
	ready    bool
	expiry   *time.Timer
}

func (m *Manager) clearSyncTransferLocked() {
	if m.syncTransfer != nil {
		m.syncTransfer.expiry.Stop()
		m.syncTransfer = nil
	}
}

func (m *Manager) setSyncTransferLocked(transfer *syncTransfer) {
	m.clearSyncTransferLocked()
	m.syncTransfer = transfer
	transfer.expiry = time.AfterFunc(syncTransferLifetime, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.syncTransfer == transfer && !transfer.applying {
			m.clearSyncTransferLocked()
		}
	})
}

func (m *Manager) syncAuthorizedLocked(ctx context.Context, auth requestAuthorization) bool {
	return ctx.Err() == nil && m.cancel != nil && m.pairRevision == auth.revision
}

func (m *Manager) handleSyncPage(w http.ResponseWriter, r *http.Request, auth requestAuthorization) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	controller := http.NewResponseController(w)
	deadline := time.Now().Add(syncPageTimeout)
	_ = controller.SetReadDeadline(deadline)
	_ = controller.SetWriteDeadline(deadline)

	var request syncPage
	if !auth.decodeRequest(w, r, &request) {
		return
	}
	if request.SenderID != auth.peerID {
		http.Error(w, "wrong Echo Connect peer", http.StatusForbidden)
		return
	}
	if !validTransferID(request.TransferID) || request.Page < 0 || request.Page >= maxSyncPages {
		http.Error(w, errInvalidSyncPage.Error(), http.StatusBadRequest)
		return
	}
	reply := syncPage{SenderID: m.deviceID, TransferID: request.TransferID, Op: request.Op, Page: request.Page}
	var status int
	switch request.Op {
	case "upload":
		reply.Last = request.Last
		if !request.validData() {
			status = http.StatusBadRequest
			break
		}
		var pending *syncTransfer
		pending, status = m.collectSyncPage(r.Context(), auth, request)
		if pending != nil {
			status = m.applySyncTransfer(r.Context(), auth, pending)
		}
	case "download":
		if len(request.Data) != 0 || request.Last {
			status = http.StatusBadRequest
			break
		}
		reply.Data, reply.Last, status = m.downloadSyncPage(r.Context(), auth, request)
	default:
		status = http.StatusBadRequest
	}
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}
	auth.writeReply(w, reply)
}

func (m *Manager) collectSyncPage(ctx context.Context, auth requestAuthorization, page syncPage) (*syncTransfer, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.syncAuthorizedLocked(ctx, auth) {
		return nil, http.StatusForbidden
	}
	transfer := m.syncTransfer
	if transfer == nil || transfer.id != page.TransferID {
		if page.Page != 0 || (transfer != nil && transfer.applying) {
			return nil, http.StatusConflict
		}
		transfer = &syncTransfer{id: page.TransferID}
		m.setSyncTransferLocked(transfer)
	}
	if transfer.applying || transfer.ready || page.Page != len(transfer.data)/syncPageBytes {
		return nil, http.StatusConflict
	}
	transfer.data = append(transfer.data, page.Data...)
	if !page.Last {
		return nil, 0
	}
	transfer.applying = true
	transfer.expiry.Stop()
	return transfer, 0
}

func (m *Manager) applySyncTransfer(ctx context.Context, auth requestAuthorization, transfer *syncTransfer) int {
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.syncTransfer == transfer {
			m.clearSyncTransferLocked()
		}
	}()

	var incoming SyncBundle
	if err := json.Unmarshal(transfer.data, &incoming); err != nil {
		return http.StatusBadRequest
	}
	if incoming.SenderID != auth.peerID || !auth.valid() {
		return http.StatusForbidden
	}

	// Freeze the reply before merging so the incoming tracks do not inflate the reverse transfer.
	snapshot := m.handler.LocalSyncBundle(auth.valid)
	if snapshot.SenderID != m.deviceID {
		return http.StatusServiceUnavailable
	}
	reply, err := json.Marshal(snapshot)
	if err != nil {
		return http.StatusInternalServerError
	}
	if len(reply) > maxSyncBundleBytes {
		return http.StatusRequestEntityTooLarge
	}
	if !m.handler.MergeSyncBundle(incoming, auth.valid) {
		return http.StatusServiceUnavailable
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.syncAuthorizedLocked(ctx, auth) || m.syncTransfer != transfer {
		return http.StatusForbidden
	}
	m.setSyncTransferLocked(&syncTransfer{id: transfer.id, data: reply, ready: true})
	return 0
}

func (m *Manager) downloadSyncPage(ctx context.Context, auth requestAuthorization, page syncPage) ([]byte, bool, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.syncAuthorizedLocked(ctx, auth) {
		return nil, false, http.StatusForbidden
	}
	transfer := m.syncTransfer
	offset := page.Page * syncPageBytes
	if transfer == nil || transfer.id != page.TransferID || !transfer.ready || offset >= len(transfer.data) {
		return nil, false, http.StatusConflict
	}
	end := min(offset+syncPageBytes, len(transfer.data))
	last := end == len(transfer.data)
	if last {
		m.clearSyncTransferLocked()
	}
	return transfer.data[offset:end], last, 0
}
