package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/EchoMusicApp/Echo-Music/internal/lansync"
	"github.com/EchoMusicApp/Echo-Music/internal/m3"
	"github.com/EchoMusicApp/Echo-Music/internal/youtube"
)

type pairDialogState struct {
	open bool
	code string
	err  string
}

func (a *app) showLANPairing() {
	if a.lan == nil {
		return
	}
	a.pairDialog = &pairDialogState{open: true}
	a.refresh()
}

func (a *app) pairCodeDialog(c *ui.Context) {
	d := a.pairDialog
	if d == nil {
		return
	}
	if !d.open || a.lan == nil {
		a.pairDialog = nil
		return
	}
	sc := m3.Of(c).Scheme
	m3.Dialog(c, &d.open, 460, func() {
		m3.EmphasizedText(c, m3.HeadlineSmall, "Pair Echo Connect devices")
		m3.Text(c, m3.BodyMedium, "Open Echo Connect settings on both devices. Copy each device's pairing card directly from its app and paste it on the other device.").TextColor(sc.OnSurfaceVariant)
		if m3.Button(c, m3.ButtonSpec{Label: "Copy this device's card", Kind: m3.Tonal, Key: "pair-copy"}).Clicked() {
			c.WriteClipboard(a.lan.PairingCode())
		}
		box := ui.Column(c.Key("pair-code-box")).Padding(12, 16).Radius(m3.Large).Background(sc.SurfaceContainerHighest)
		if box.FocusWithin() {
			box.Border(2, sc.Primary)
		}
		box.Children(func() {
			ui.TextInputBase(c.Key("pair-code-field"), &d.code).
				Placeholder("Paste the other device's card").Label("Other device's pairing card").
				TextColor(sc.OnSurface).FontSize(16).AutoFocus().OnSubmit(a.submitPairCode)
		})
		if d.err != "" {
			m3.Text(c, m3.BodyMedium, d.err).TextColor(sc.Error).MaxLines(3)
		}
		ui.Row(c).Gap(8).Justify(ui.End).AlignItems(ui.Center).Children(func() {
			if m3.Button(c, m3.ButtonSpec{Label: "Cancel", Kind: m3.TextOnly, Key: "pair-cancel"}).Clicked() {
				a.pairDialog = nil
			}
			if m3.Button(c, m3.ButtonSpec{Label: "Pair", Disabled: strings.TrimSpace(d.code) == "", Key: "pair-submit"}).Clicked() {
				a.submitPairCode()
			}
		})
	})
}

func (a *app) submitPairCode() {
	d := a.pairDialog
	if d == nil || a.lan == nil {
		return
	}
	id, fingerprint, err := lansync.ParsePairingCode(d.code)
	if err != nil {
		d.err = "Paste the complete pairing card from the other device."
		a.refresh()
		return
	}
	if id == a.lan.DeviceID() {
		d.err = "Use the other device's card."
		a.refresh()
		return
	}
	if err := a.lan.SetPairedPeer(id, fingerprint); err != nil {
		d.err = "Could not save this pairing card."
		a.refresh()
		return
	}
	a.invalidateLANPairing()
	a.settings.PairedPeerID = id
	a.settings.PairedPeerPin = fingerprint
	a.settings.PairedPeerName = ""
	a.lanActivePeerID = ""
	a.lanRemoteStates = nil
	a.saveSettings()
	a.pairDialog = nil
	a.lanStatus = "Card saved. Add this device's card on the other device to connect."
	a.refresh()
}

func (a *app) unpairLAN() {
	a.invalidateLANPairing()
	if a.lan != nil {
		_ = a.lan.SetPairedPeer("", "")
		a.lanPeers = a.lan.Peers()
	}
	a.settings.PairedPeerID = ""
	a.settings.PairedPeerName = ""
	a.settings.PairedPeerPin = ""
	a.lanActivePeerID = ""
	a.lanRemoteStates = nil
	a.saveSettings()
	a.lanStatus = "Device unpaired"
	a.refresh()
}

func (a *app) appendSyncLog(msg string) {
	stamp := time.Now().Format("15:04:05")
	line := "[" + stamp + "] " + msg
	a.lanSyncLogs = append([]string{line}, a.lanSyncLogs...)
	if len(a.lanSyncLogs) > 20 {
		a.lanSyncLogs = a.lanSyncLogs[:20]
	}
}

func (a *app) forceSyncWithPeer(peer lansync.Peer) {
	if !a.isPairedLANPeer(peer.ID) || a.lanSync.busy() {
		return
	}
	bundle := a.buildLocalSyncBundle()
	pair := a.currentLANPair()
	startTask(a, &a.lanSync, 2*time.Minute, func(ctx context.Context) (lansync.SyncBundle, error) {
		return pair.manager.SendSync(ctx, peer, bundle)
	}, func(reply lansync.SyncBundle, err error) {
		if !a.sameLANPair(pair, peer.ID) {
			return
		}
		if err != nil {
			a.lanStatus = "Could not sync with the paired device."
			if errors.Is(err, lansync.ErrMessageTooLarge) {
				a.lanStatus = "The library exceeds Echo Connect’s 4 MiB transfer limit."
			}
			if errors.Is(err, lansync.ErrSyncBundleTooLarge) {
				a.lanStatus = "The library exceeds Echo Connect’s 32 MiB sync limit."
			}
			a.appendSyncLog(a.lanStatus)
		} else {
			a.applyIncomingSyncBundle(reply)
		}
		a.refresh()
	})
}

func (a *app) buildLocalSyncBundle() lansync.SyncBundle {
	var local []lansync.PlaylistSyncDTO
	for _, pl := range a.syncedPlaylists {
		if !pl.IsSpotify {
			pl.Tracks = slices.Clone(pl.Tracks)
			local = append(local, pl)
		}
	}
	return lansync.SyncBundle{
		SenderID:       a.settings.DeviceID,
		SenderName:     a.settings.DeviceName,
		SentAtMs:       time.Now().UnixMilli(),
		LocalPlaylists: local,
		Episodes:       a.localEpisodesDTO(),
	}
}

func (a *app) applyIncomingSyncBundle(bundle lansync.SyncBundle) {
	a.lanLastSyncAt = time.Now()
	var parts []string

	localCount := a.mergeSyncedPlaylists(bundle.LocalPlaylists, false)
	spotifyCount := a.mergeSyncedPlaylists(bundle.SpotifyPlaylists, true)
	if localCount > 0 {
		parts = append(parts, fmt.Sprintf("%d local playlists", localCount))
	}
	if spotifyCount > 0 {
		parts = append(parts, fmt.Sprintf("%d Spotify playlists", spotifyCount))
	}

	if len(bundle.Episodes) > 0 {
		a.mergeEpisodesFromLAN(bundle.Episodes)
		parts = append(parts, fmt.Sprintf("%d episodes", len(bundle.Episodes)))
	}

	summary := "Synced"
	if len(parts) > 0 {
		summary += ": " + strings.Join(parts, ", ")
	}
	a.lanStatus = summary
	a.appendSyncLog(summary)
	if r, id := a.route(); r.id == routeLibrary {
		if !a.signedIn() && a.location == a.router.Location() && localCount+spotifyCount > 0 {
			a.loadPage(r, id)
		} else {
			a.navigate(routeLibrary)
		}
	}
}

func (a *app) mergeSyncedPlaylists(incoming []lansync.PlaylistSyncDTO, isSpotify bool) int {
	if len(incoming) == 0 {
		return 0
	}
	count := 0
	for _, in := range incoming {
		in.IsSpotify = isSpotify
		if in.SyncID == "" {
			prefix := "local:"
			if isSpotify {
				prefix = "spotify:"
			}
			in.SyncID = prefix + strings.ToLower(strings.TrimSpace(in.Title))
		}
		idx := slices.IndexFunc(a.syncedPlaylists, func(existing lansync.PlaylistSyncDTO) bool {
			return existing.SyncID == in.SyncID ||
				(existing.IsSpotify == isSpotify && strings.EqualFold(strings.TrimSpace(existing.Title), strings.TrimSpace(in.Title)))
		})
		if idx == -1 {
			in.Tracks = dedupeTrackDTOs(in.Tracks)
			a.syncedPlaylists = append(a.syncedPlaylists, in)
		} else {
			cur := a.syncedPlaylists[idx]
			if in.UpdatedAtMs >= cur.UpdatedAtMs {
				cur.Title = in.Title
				if in.Thumbnail != "" {
					cur.Thumbnail = in.Thumbnail
				}
				cur.UpdatedAtMs = in.UpdatedAtMs
			}
			cur.Tracks = dedupeTrackDTOs(append(cur.Tracks, in.Tracks...))
			a.syncedPlaylists[idx] = cur
		}
		count++
	}
	a.saveSyncedPlaylists()
	return count
}

func dedupeTrackDTOs(tracks []lansync.TrackDTO) []lansync.TrackDTO {
	seen := make(map[string]struct{}, len(tracks))
	out := make([]lansync.TrackDTO, 0, len(tracks))
	for _, t := range tracks {
		key := t.VideoID
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(t.Title)) + "|" + strings.ToLower(strings.TrimSpace(t.Artist))
		}
		if key == "|" || key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, t)
	}
	return out
}

func syncedPlaylistsPath() string {
	dir, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "echo_connect_playlists.json")
}

func (a *app) loadSyncedPlaylists() {
	p := syncedPlaylistsPath()
	if p == "" {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var list []lansync.PlaylistSyncDTO
	if err := json.Unmarshal(raw, &list); err == nil {
		a.syncedPlaylists = list
	}
}

func (a *app) saveSyncedPlaylists() {
	p := syncedPlaylistsPath()
	if p == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if raw, err := json.MarshalIndent(a.syncedPlaylists, "", "  "); err == nil {
		_ = os.WriteFile(p, raw, 0o600)
	}
}

func (a *app) syncedLibrarySections() []youtube.MusicSection {
	var localItems, spotifyItems []youtube.MusicItem
	for _, pl := range a.syncedPlaylists {
		sub := fmt.Sprintf("%d tracks", len(pl.Tracks))
		if pl.IsSpotify {
			sub = "Spotify · " + sub
		} else {
			sub = "Local · " + sub
		}
		item := youtube.MusicItem{
			ID:         "synced:" + pl.SyncID,
			PlaylistID: "synced:" + pl.SyncID,
			Title:      pl.Title,
			Subtitle:   sub,
			Thumbnail:  pl.Thumbnail,
			Kind:       youtube.KindPlaylist,
		}
		if pl.IsSpotify {
			spotifyItems = append(spotifyItems, item)
		} else {
			localItems = append(localItems, item)
		}
	}
	var sections []youtube.MusicSection
	if len(localItems) > 0 {
		sections = append(sections, youtube.MusicSection{Title: "Synced Local Playlists", Items: localItems})
	}
	if len(spotifyItems) > 0 {
		sections = append(sections, youtube.MusicSection{Title: "Spotify Playlists", Items: spotifyItems})
	}
	return sections
}

func (a *app) syncWithPairedPeer() {
	if peer, ok := a.pairedLANPeer(); ok {
		a.forceSyncWithPeer(peer)
	}
}

func (a *app) syncedPlaylistBrowseResult(id string) *youtube.BrowseResult {
	syncID := strings.TrimPrefix(id, "synced:")
	for _, pl := range a.syncedPlaylists {
		if pl.SyncID == syncID {
			items := make([]youtube.MusicItem, 0, len(pl.Tracks))
			for _, t := range pl.Tracks {
				if t.VideoID == "" && t.Title == "" {
					continue
				}
				items = append(items, trackDTOToMusicItem(t))
			}
			desc := "Synced Local Playlist"
			if pl.IsSpotify {
				desc = "Synced from Spotify"
			}
			return &youtube.BrowseResult{
				Title:       pl.Title,
				Description: desc,
				Thumbnail:   pl.Thumbnail,
				Items:       items,
			}
		}
	}
	return nil
}
