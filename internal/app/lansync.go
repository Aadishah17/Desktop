package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/EchoMusicApp/Echo-Music/internal/lansync"
	"github.com/EchoMusicApp/Echo-Music/internal/m3"
	"github.com/EchoMusicApp/Echo-Music/internal/playstate"
	"github.com/EchoMusicApp/Echo-Music/internal/youtube"
)

const lanStatePollInterval = time.Second

func (a *app) lanSyncEnabled() bool {
	return a.settings.LANSync == nil || *a.settings.LANSync
}

func (a *app) syncLANSync() {
	if !a.lanSyncEnabled() {
		a.closeLANSync()
		return
	}
	if a.lan != nil {
		return
	}
	identityDir, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		a.lanError = "Device identity storage unavailable."
		log.Printf("lansync: finding identity directory: %v", err)
		return
	}
	handler := &appLANHandler{a: a}
	mgr, err := lansync.NewManager(a.settings.DeviceID, a.settings.DeviceName, "desktop", identityDir, handler)
	if err != nil {
		a.lanError = "Could not open the device identity."
		log.Printf("lansync: opening identity: %v", err)
		return
	}
	handler.manager = mgr
	if a.settings.PairedPeerPin != "" {
		if err := mgr.SetPairedPeer(a.settings.PairedPeerID, a.settings.PairedPeerPin); err != nil {
			a.settings.PairedPeerPin = ""
			a.lanStatus = "Pair this device again to connect."
		}
	} else if a.settings.PairedPeerID != "" {
		a.lanStatus = "Pair this device again with a pairing card."
	}
	if a.settings.DeviceID == "" {
		a.settings.DeviceID = mgr.DeviceID()
		a.saveSettings()
	}
	if err := mgr.Start(context.Background()); err != nil {
		a.lanError = err.Error()
		log.Printf("lansync: failed to start: %v", err)
		return
	}
	a.lan = mgr
	a.lanError = ""
	a.lanPeers = mgr.Peers()
	a.loadSyncedPlaylists()
	log.Printf("lansync: started as %q (%s) on port %d", mgr.DeviceName(), mgr.DeviceID(), mgr.Port())
}

func (a *app) closeLANSync() {
	a.invalidateLANPairing()
	if a.lan != nil {
		_ = a.lan.SetPairedPeer("", "")
		a.lan.Stop()
		a.lan = nil
	}
	a.lanPeers = nil
	a.lanRemoteStates = nil
	a.lanActivePeerID = ""
	a.pairDialog = nil
}

type appLANHandler struct {
	a       *app
	manager *lansync.Manager
}

// Marshal inbound work onto the app thread without retaining a stale request
// when the manager stopped, pairing was revoked, or the UI timed out.
func lanMain[T any](h *appLANHandler, authorized func() bool, fn func(*app) T) T {
	return lanMainWithin(h, authorized, 2*time.Second, fn)
}

func lanMainWithin[T any](h *appLANHandler, authorized func() bool, timeout time.Duration, fn func(*app) T) T {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	result := make(chan T, 1)
	h.a.update(func() {
		if ctx.Err() != nil {
			return
		}
		a := h.a
		if a.lan != h.manager || !a.isPairedLANPeer(a.settings.PairedPeerID) || authorized == nil || !authorized() {
			var zero T
			result <- zero
			return
		}
		result <- fn(a)
	})
	select {
	case value := <-result:
		return value
	case <-ctx.Done():
		var zero T
		return zero
	}
}

func (h *appLANHandler) GetState(authorized func() bool) lansync.PeerState {
	return lanMain(h, authorized, (*app).buildLANPeerState)
}

func (h *appLANHandler) ApplyControl(cmd lansync.ControlCommand, authorized func() bool) lansync.PeerState {
	return lanMain(h, authorized, func(a *app) lansync.PeerState {
		switch cmd.Action {
		case "play":
			a.resume()
		case "pause":
			if cmd.ControllerPeerID != "" {
				a.lanHandoff.stop()
				a.pauseForLANHandoff()
				paused := a.buildLANPeerState()
				a.attachLANControllerByID(cmd.ControllerPeerID)
				a.refresh()
				return paused
			} else {
				a.pauseLocal()
			}
		case "toggle":
			a.togglePlayLocal()
		case "next":
			a.advanceLocal()
		case "previous":
			a.previousLocal()
		case "seek":
			a.seekLocal(time.Duration(cmd.PositionMs) * time.Millisecond)
		case "volume":
			v := cmd.Volume
			if v <= 1.0 && v >= 0 {
				v *= 100
			}
			a.setVolumeLocal(v)
			a.saveSettings()
		case "shuffle":
			if cmd.Shuffle != nil {
				a.setShuffleLocal(*cmd.Shuffle)
			}
		case "repeat":
			switch cmd.Repeat {
			case "one":
				a.repeat = repeatTrack
			case "all":
				a.repeat = repeatQueue
			default:
				a.repeat = repeatOff
			}
			a.syncPreload()
			a.syncSystemMedia()
		case "play_index":
			if cmd.Index >= 0 && cmd.Index < a.queue.len() {
				item := a.queue.items[cmd.Index]
				a.queue.index = cmd.Index
				a.startLocal(item)
			}
		case "queue_add":
			if cmd.Item != nil && cmd.Item.VideoID != "" {
				a.queue.insert(trackDTOToMusicItem(*cmd.Item), false, a.settings.AutoPlay)
				a.syncPreload()
			}
		}
		a.refresh()
		return a.buildLANPeerState()
	})
}

func (h *appLANHandler) ApplyHandoff(payload lansync.HandoffPayload, authorized func() bool) lansync.PeerState {
	return lanMain(h, authorized, func(a *app) lansync.PeerState {
		if a.lanHandoffSend.busy() {
			return lansync.PeerState{}
		}
		a.applyLANHandoff(payload)
		a.refresh()
		return a.buildLANPeerState()
	})
}

func (a *app) applyLANHandoff(payload lansync.HandoffPayload) {
	a.lanHandoff.stop()
	a.lanActivePeerID = ""
	a.lanSuppressUntil = time.Now().Add(2500 * time.Millisecond)
	if len(payload.Episodes) > 0 {
		a.mergeEpisodesFromLAN(payload.Episodes)
	}
	if len(payload.Items) > 0 {
		items := make([]youtube.MusicItem, 0, len(payload.Items))
		for _, dto := range payload.Items {
			if dto.VideoID != "" {
				items = append(items, trackDTOToMusicItem(dto))
			}
		}
		if len(items) > 0 {
			idx := payload.Index
			if idx < 0 || idx >= len(items) {
				idx = 0
			}
			target := items[idx]
			pos := time.Duration(payload.PositionMs) * time.Millisecond
			a.queue.replace(target, items, idx, payload.Source)
			a.current = target
			a.total = parseDuration(target.Duration)
			a.scrub = pos.Seconds()
			a.resumeID = target.VideoID
			a.resetUpNext(youtube.UpNextOptions{VideoID: target.VideoID})
			if payload.PlayImmediately {
				a.startTrackNow(target, pos, true)
			} else {
				a.pauseLocal()
			}
			a.savePlayback(0)
		}
	}
}

func (h *appLANHandler) MergeEpisodes(episodes []lansync.EpisodeDTO, authorized func() bool) []lansync.EpisodeDTO {
	return lanMain(h, authorized, func(a *app) []lansync.EpisodeDTO {
		return a.mergeEpisodesFromLAN(episodes)
	})
}

func (h *appLANHandler) OnPeersChanged(peers []lansync.Peer) {
	h.a.update(func() {
		if h.a.lan != h.manager {
			return
		}
		h.a.lanPeers = peers
		h.a.refresh()
	})
}

func (h *appLANHandler) ApplySyncBundle(bundle lansync.SyncBundle, authorized func() bool) lansync.SyncBundle {
	return lanMain(h, authorized, func(a *app) lansync.SyncBundle {
		if !a.isPairedLANPeer(bundle.SenderID) {
			return lansync.SyncBundle{}
		}
		a.applyIncomingSyncBundle(bundle)
		return a.buildLocalSyncBundle()
	})
}

func (h *appLANHandler) LocalSyncBundle(authorized func() bool) lansync.SyncBundle {
	return lanMain(h, authorized, (*app).buildLocalSyncBundle)
}

func (h *appLANHandler) MergeSyncBundle(bundle lansync.SyncBundle, authorized func() bool) bool {
	return lanMainWithin(h, authorized, 40*time.Second, func(a *app) bool {
		if !a.isPairedLANPeer(bundle.SenderID) {
			return false
		}
		a.applyIncomingSyncBundle(bundle)
		return true
	})
}

func (a *app) buildLANPeerState() lansync.PeerState {
	name := a.settings.DeviceName
	id := a.settings.DeviceID
	if a.lan != nil {
		if name == "" {
			name = a.lan.DeviceName()
		}
		if id == "" {
			id = a.lan.DeviceID()
		}
	}
	repeat := "off"
	switch a.repeat {
	case repeatTrack:
		repeat = "one"
	case repeatQueue:
		repeat = "all"
	}
	queueDTOs := make([]lansync.TrackDTO, 0, len(a.queue.items))
	for _, it := range a.queue.items {
		queueDTOs = append(queueDTOs, musicItemToTrackDTO(it))
	}
	var currentDTO *lansync.TrackDTO
	if a.current.VideoID != "" {
		d := musicItemToTrackDTO(a.current)
		currentDTO = &d
	}
	return lansync.PeerState{
		DeviceID:   id,
		DeviceName: name,
		Platform:   "desktop",
		Playing:    a.player.Playing(),
		Volume:     a.volume / 100.0,
		PositionMs: a.playbackPosition().Milliseconds(),
		DurationMs: a.total.Milliseconds(),
		Shuffle:    a.shuffle,
		Repeat:     repeat,
		Current:    currentDTO,
		Queue:      queueDTOs,
		Index:      a.queue.index,
		Source:     a.queue.source,
		Episodes:   a.localEpisodesDTO(),
		UpdatedAt:  time.Now().UnixMilli(),
	}
}

func (a *app) localEpisodesDTO() []lansync.EpisodeDTO {
	out := make([]lansync.EpisodeDTO, 0, len(a.episodes))
	for _, ep := range a.episodes {
		out = append(out, lansync.EpisodeDTO{
			VideoID:    ep.VideoID,
			PositionMs: ep.Position.Milliseconds(),
			DurationMs: ep.Duration.Milliseconds(),
			Title:      ep.Title,
			Show:       ep.Show,
			Thumbnail:  ep.Thumbnail,
		})
	}
	return out
}

func (a *app) mergeEpisodesFromLAN(remote []lansync.EpisodeDTO) []lansync.EpisodeDTO {
	existingByID := make(map[string]playstate.Episode, len(a.episodes))
	for _, ep := range a.episodes {
		existingByID[ep.VideoID] = ep
	}
	merged := lansync.MergeEpisodeLists(a.localEpisodesDTO(), remote)
	next := make([]playstate.Episode, 0, len(merged))
	for _, ep := range merged {
		if ep.VideoID != "" && ep.PositionMs > 0 && !ep.Finished && len(next) < playstate.MaxEpisodes {
			prev := existingByID[ep.VideoID]
			title := ep.Title
			if title == "" {
				title = prev.Title
			}
			show := ep.Show
			if show == "" {
				show = prev.Show
			}
			thumb := ep.Thumbnail
			if thumb == "" {
				thumb = prev.Thumbnail
			}
			dur := time.Duration(ep.DurationMs) * time.Millisecond
			if dur <= 0 {
				dur = prev.Duration
			}
			next = append(next, playstate.Episode{
				VideoID:   ep.VideoID,
				Position:  time.Duration(ep.PositionMs) * time.Millisecond,
				Duration:  dur,
				Title:     title,
				Show:      show,
				Thumbnail: thumb,
			})
		}
	}
	a.episodes = next
	if a.playSave.writer.Path != "" {
		state := a.queue.state(a.playbackPosition())
		state.Episodes = a.episodes
		a.playSave.writer.Save(state)
	}
	if a.page != nil {
		a.page.rowsDirty = true
	}
	a.hydrateEpisodes()
	return merged
}

func (a *app) activeLANPeer() (lansync.Peer, bool) {
	if !a.isPairedLANPeer(a.lanActivePeerID) {
		return lansync.Peer{}, false
	}
	return a.pairedLANPeer()
}

func (a *app) isPairedLANPeer(id string) bool {
	return a.lan != nil && id != "" && id == a.settings.PairedPeerID && a.settings.PairedPeerPin != ""
}

func (a *app) pairedLANPeer() (lansync.Peer, bool) {
	for _, p := range a.lanPeers {
		if a.isPairedLANPeer(p.ID) {
			return p, true
		}
	}
	return lansync.Peer{}, false
}

func (a *app) effectivePlaying() bool {
	if peer, ok := a.activeLANPeer(); ok {
		if st, exists := a.lanRemoteStates[peer.ID]; exists {
			return st.Playing
		}
		return false
	}
	return a.player.Playing()
}

func (a *app) attachLANControllerByID(peerID string) {
	if !a.isPairedLANPeer(peerID) {
		return
	}
	for _, p := range a.lanPeers {
		if p.ID == peerID {
			a.attachLANController(p)
			return
		}
	}
	a.lanActivePeerID = peerID
}

func (a *app) attachLANController(peer lansync.Peer) {
	if !a.isPairedLANPeer(peer.ID) {
		return
	}
	a.lanActivePeerID = peer.ID
	a.lanSuppressUntil = time.Now().Add(1500 * time.Millisecond)
	a.pauseLocal()
	a.lanStatus = "Controlling the paired device"
	if st, ok := a.lanRemoteStates[peer.ID]; ok {
		a.syncUIFromRemotePeerState(st)
	}
	a.refresh()
}

func (a *app) disconnectLANController() {
	a.lanActivePeerID = ""
	a.lanStatus = "Switched back to this Mac"
	a.refresh()
}

func (a *app) syncUIFromRemotePeerState(st lansync.PeerState) {
	if a.lanActivePeerID == "" || st.DeviceID != a.lanActivePeerID {
		return
	}
	previousTrack, previousTotal := a.current.VideoID, a.total
	if st.Current != nil && st.Current.VideoID != "" {
		item := trackDTOToMusicItem(*st.Current)
		if a.current.VideoID != item.VideoID || a.current.Title != item.Title {
			a.current = item
		}
		if st.DurationMs > 0 {
			a.total = time.Duration(st.DurationMs) * time.Millisecond
		} else {
			a.total = parseDuration(item.Duration)
		}
	}
	if !a.scrubbing {
		a.scrub = float64(st.PositionMs) / 1000.0
	}
	a.shuffle = st.Shuffle
	switch st.Repeat {
	case "one":
		a.repeat = repeatTrack
	case "all":
		a.repeat = repeatQueue
	default:
		a.repeat = repeatOff
	}
	if len(st.Queue) > 0 {
		items := make([]youtube.MusicItem, 0, len(st.Queue))
		for _, dto := range st.Queue {
			if dto.VideoID != "" {
				items = append(items, trackDTOToMusicItem(dto))
			}
		}
		if len(items) > 0 {
			idx := st.Index
			if idx < 0 || idx >= len(items) {
				idx = 0
			}
			a.queue.replace(items[idx], items, idx, st.Source)
		}
	}
	if previousTrack != a.current.VideoID || (previousTotal <= 0 && a.total > 0) {
		panelLyrics := (a.nowPlaying.open || a.nowPlaying.miniOpen) && a.nowPlaying.tab == tabLyrics
		if panelLyrics || a.notch.expanded || (a.fullScreen.open && a.fullScreen.lyricsMode) {
			a.loadLyrics()
		}
	}
}

func (a *app) sendTracksHandoffToPeer(peer lansync.Peer, tracks []youtube.MusicItem, index int, positionMs int64, source string) {
	dtos := make([]lansync.TrackDTO, 0, len(tracks))
	for _, it := range tracks {
		if it.VideoID != "" {
			dtos = append(dtos, musicItemToTrackDTO(it))
		}
	}
	if len(dtos) == 0 {
		return
	}
	if index < 0 || index >= len(dtos) {
		index = 0
	}
	a.sendLANHandoff(peer, func() lansync.HandoffPayload {
		return lansync.HandoffPayload{
			Items:           dtos,
			Index:           index,
			PositionMs:      positionMs,
			Source:          source,
			PlayImmediately: true,
			Episodes:        a.localEpisodesDTO(),
		}
	})
}

func (a *app) sendHandoffToPeer(peer lansync.Peer) {
	if !a.isPairedLANPeer(peer.ID) || a.current.VideoID == "" {
		return
	}
	a.sendLANHandoff(peer, func() lansync.HandoffPayload {
		return handoffPayload(a.buildLANPeerState())
	})
}

func handoffPayload(st lansync.PeerState) lansync.HandoffPayload {
	payload := lansync.HandoffPayload{
		Items:           st.Queue,
		Index:           st.Index,
		PositionMs:      st.PositionMs,
		Source:          st.Source,
		PlayImmediately: true,
		Episodes:        st.Episodes,
	}
	if len(payload.Items) == 0 && st.Current != nil {
		payload.Items = []lansync.TrackDTO{*st.Current}
		payload.Index = 0
	}
	return payload
}

func (a *app) sendLANHandoff(peer lansync.Peer, snapshot func() lansync.HandoffPayload) {
	if !a.isPairedLANPeer(peer.ID) || a.lanHandoffSend.busy() {
		return
	}
	pair := a.currentLANPair()
	startTask(a, &a.lanHandoff, 5*time.Second, func(ctx context.Context) (lansync.PeerState, error) {
		return pair.manager.FetchState(ctx, peer)
	}, func(_ lansync.PeerState, err error) {
		if !a.sameLANPair(pair, peer.ID) {
			return
		}
		if err != nil {
			a.lanStatus = "Could not reach the paired device."
			a.refresh()
			return
		}
		wasPlaying := a.player.Playing() || a.starting()
		a.pauseForLANHandoff()
		payload := snapshot()
		if len(payload.Items) == 0 {
			if wasPlaying {
				a.resumeLocal()
			}
			a.refresh()
			return
		}
		a.refresh()
		startTask(a, &a.lanHandoffSend, 5*time.Second, func(ctx context.Context) (lansync.PeerState, error) {
			return pair.manager.SendHandoff(ctx, peer, payload)
		}, func(st lansync.PeerState, err error) {
			if !a.sameLANPair(pair, peer.ID) {
				return
			}
			switch {
			case errors.Is(err, lansync.ErrHandoffNotSent):
				a.lanStatus = "Could not send the playback handoff."
				if wasPlaying && a.lanHandoffPaused {
					a.resumeLocal()
				}
			case err != nil:
				a.lanStatus = "Could not confirm the playback handoff."
			default:
				a.saveLANPeerState(st)
				a.attachLANController(peer)
				a.lanStatus = "Live sync active on " + st.DeviceName
			}
			a.refresh()
		})
	})
}

func (a *app) pauseForLANHandoff() {
	a.lanHandoffPaused = true
	a.suspendedWhilePlaying = false
	a.aiCheck.stop()
	a.stream.stop()
	a.seeking.stop()
	a.speeding.stop()
	a.preload.stop()
	a.player.CancelPreload()
	a.player.PauseAfterStreamChange()
	if tag, ok := a.player.Advanced(); ok {
		a.followed(tag)
	}
	a.finishEpisodeProgress(false)
	a.syncSystemMedia()
}

func (a *app) pullHandoffFromPeer(peer lansync.Peer) {
	if !a.isPairedLANPeer(peer.ID) || a.lanHandoffSend.busy() {
		return
	}
	fail := func(message string) {
		a.lanStatus, a.notice = message, message
		a.refresh()
	}
	pair, deviceID := a.currentLANPair(), a.settings.DeviceID
	startTask(a, &a.lanHandoff, 5*time.Second, func(ctx context.Context) (lansync.PeerState, error) {
		return pair.manager.FetchState(ctx, peer)
	}, func(st lansync.PeerState, err error) {
		if !a.sameLANPair(pair, peer.ID) {
			return
		}
		if err != nil {
			fail("Could not reach the paired device.")
			return
		}
		if len(st.Queue) == 0 && st.Current == nil {
			fail("The paired device has nothing playing.")
			return
		}
		startTask(a, &a.lanHandoff, 5*time.Second, func(ctx context.Context) (lansync.PeerState, error) {
			return pair.manager.SendControl(ctx, peer, lansync.ControlCommand{Action: "pause", ControllerPeerID: deviceID})
		}, func(paused lansync.PeerState, err error) {
			if !a.sameLANPair(pair, peer.ID) {
				return
			}
			payload := handoffPayload(paused)
			switch {
			case err != nil || paused.Playing:
				fail("Could not hand off playback from the paired device.")
			case len(payload.Items) == 0:
				fail("The paired device has nothing playing.")
			default:
				a.applyLANHandoff(payload)
				a.saveLANPeerState(paused)
				a.lanStatus = "Continuing from " + paused.DeviceName
				a.refresh()
			}
		})
	})
}

type lanPairing struct {
	manager     *lansync.Manager
	fingerprint string
	revision    uint64
}

func (a *app) currentLANPair() lanPairing {
	return lanPairing{manager: a.lan, fingerprint: a.settings.PairedPeerPin, revision: a.lanPairRevision}
}

func (a *app) sameLANPair(pair lanPairing, id string) bool {
	return a.currentLANPair() == pair && a.isPairedLANPeer(id)
}

func (a *app) invalidateLANPairing() {
	a.lanPairRevision++
	a.lanHandoff.stop()
	a.lanHandoffSend.stop()
	a.lanSync.stop()
}

func (a *app) saveLANPeerState(st lansync.PeerState) {
	if a.lanRemoteStates == nil {
		a.lanRemoteStates = make(map[string]lansync.PeerState)
	}
	a.lanRemoteStates[st.DeviceID] = st
	a.lanRemoteStateAt = time.Now()
	a.syncUIFromRemotePeerState(st)
}

func (a *app) refreshLANRemoteStates() {
	peer, ok := a.pairedLANPeer()
	if !ok {
		return
	}
	pair := a.currentLANPair()
	a.run(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		st, err := pair.manager.FetchState(ctx, peer)
		a.update(func() {
			if !a.sameLANPair(pair, peer.ID) {
				return
			}
			if err == nil && st.DeviceID == peer.ID {
				_, connected := a.lanRemoteStates[peer.ID]
				a.saveLANPeerState(st)
				if !connected {
					a.lanStatus = "Connected to " + st.DeviceName
					a.forceSyncWithPeer(peer)
				}
			} else {
				delete(a.lanRemoteStates, peer.ID)
			}
			a.refresh()
		})
	})
}

func (a *app) syncEpisodesWithPeers() {
	peer, ok := a.pairedLANPeer()
	if !ok {
		return
	}
	pair := a.currentLANPair()
	local := a.localEpisodesDTO()
	a.run(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		merged, err := pair.manager.SyncEpisodes(ctx, peer, local)
		if err == nil && len(merged) > 0 {
			a.update(func() {
				if a.sameLANPair(pair, peer.ID) {
					a.mergeEpisodesFromLAN(merged)
				}
			})
		}
	})
}

func (a *app) sendRemoteControl(peer lansync.Peer, cmd lansync.ControlCommand) {
	if !a.isPairedLANPeer(peer.ID) {
		return
	}
	pair := a.currentLANPair()
	a.run(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		st, err := pair.manager.SendControl(ctx, peer, cmd)
		a.update(func() {
			if !a.sameLANPair(pair, peer.ID) {
				return
			}
			if err != nil || st.DeviceID != peer.ID {
				a.lanStatus = "Could not control the paired device."
			} else {
				a.saveLANPeerState(st)
			}
			a.refresh()
		})
	})
}

func musicItemToTrackDTO(item youtube.MusicItem) lansync.TrackDTO {
	durSec := int(parseDuration(item.Duration).Seconds())
	return lansync.TrackDTO{
		VideoID:     item.VideoID,
		Title:       item.Title,
		Artist:      item.Artist,
		Album:       item.Album,
		DurationSec: durSec,
		Thumbnail:   item.Thumbnail,
		IsPodcast:   item.IsEpisode(),
	}
}

func trackDTOToMusicItem(dto lansync.TrackDTO) youtube.MusicItem {
	dur := ""
	if dto.DurationSec > 0 {
		m := dto.DurationSec / 60
		s := dto.DurationSec % 60
		dur = fmt.Sprintf("%d:%02d", m, s)
	}
	kind := youtube.KindTrack
	if dto.IsPodcast {
		kind = youtube.KindEpisode
	}
	return youtube.MusicItem{
		VideoID:   dto.VideoID,
		Title:     dto.Title,
		Artist:    dto.Artist,
		Album:     dto.Album,
		Duration:  dur,
		Thumbnail: dto.Thumbnail,
		Kind:      kind,
	}
}

func (a *app) lanSyncSetting(c *ui.Context) {
	sc := m3.Of(c).Scheme
	ui.Column(c.Key("lan-sync")).Gap(6).Children(func() {
		on := a.lanSyncEnabled()
		a.desktopSwitch(c, "Echo Connect (LAN Sync)", "Connect to a paired device for encrypted playback handoff, remote control, and sync.",
			on, func(v bool) {
				a.settings.LANSync = &v
				a.syncLANSync()
			})
		if on {
			if a.lanError != "" {
				m3.Text(c, m3.BodySmall, "LAN Sync error: "+a.lanError).TextColor(sc.Error)
			} else if a.lan != nil {
				m3.Text(c, m3.BodySmall, "Discoverable on Wi-Fi as "+a.lan.DeviceName()).TextColor(sc.OnSurfaceVariant)
			}
			if a.lan != nil {
				ui.Row(c).Gap(8).Children(func() {
					if m3.Button(c, m3.ButtonSpec{Label: "Pair a device", Kind: m3.Tonal, Key: "lan-pair-device"}).Clicked() {
						a.showLANPairing()
					}
					if a.isPairedLANPeer(a.settings.PairedPeerID) && m3.Button(c, m3.ButtonSpec{Label: "Unpair device", Kind: m3.TextOnly, Key: "lan-unpair-device"}).Clicked() {
						a.unpairLAN()
					}
				})
			}
			if a.lanStatus != "" {
				m3.Text(c, m3.BodySmall, a.lanStatus).TextColor(sc.Primary)
			}
			if len(a.lanPeers) == 0 {
				m3.Text(c, m3.BodySmall, "No nearby Echo Music devices found on this Wi-Fi yet.").TextColor(sc.OnSurfaceVariant)
			} else {
				ui.Column(c).Gap(8).Children(func() {
					for _, peer := range a.lanPeers {
						p := peer
						isLive := a.lanActivePeerID == p.ID
						isPaired := a.isPairedLANPeer(p.ID)
						st, hasState := a.lanRemoteStates[p.ID]
						peerIcon := m3.IconComputer
						if p.Platform == "android" {
							peerIcon = m3.IconSmartphone
						}
						card := ui.Column(c.Key("lan-peer-" + p.ID)).Gap(10).Padding(12).Radius(m3.Medium).Background(sc.SurfaceContainer)
						if isLive || isPaired {
							card.Border(1, sc.Primary.Alpha(0.5))
						}
						card.Children(func() {
							ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
								iconColor := sc.OnSurfaceVariant
								if isLive || isPaired {
									iconColor = sc.Primary
								}
								ui.Icon(c, peerIcon).FontSize(22).TextColor(iconColor).Shrink(0)
								ui.Column(c).Grow(1).Gap(2).Children(func() {
									title := p.Name
									if isPaired && hasState {
										title = st.DeviceName + " · Connected"
									} else if isPaired {
										title += " · Card saved"
									}
									if isLive {
										title += " · Active"
									}
									m3.Text(c, m3.BodyMedium, title).TextColor(sc.OnSurface).FontWeight(500)
									sub := "Nearby device"
									if isPaired && !hasState {
										sub = "Waiting for a secure connection."
									}
									if hasState && st.Current != nil && st.Current.Title != "" {
										sub = st.Current.Title + " — " + st.Current.Artist
									}
									m3.Text(c, m3.BodySmall, sub).TextColor(sc.OnSurfaceVariant).SingleLine()
								})
							})
							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								if isPaired && hasState {
									syncLabel := "Force Sync"
									if a.lanSync.busy() {
										syncLabel = "Syncing..."
									}
									if m3.Button(c, m3.ButtonSpec{Label: syncLabel, Kind: m3.Tonal, Disabled: a.lanSync.busy(), Key: "lan-sync-" + p.ID}).Clicked() {
										a.forceSyncWithPeer(p)
									}
									if isLive {
										if m3.Button(c, m3.ButtonSpec{Label: "Move here", Kind: m3.Tonal, Key: "lan-pull-" + p.ID}).Clicked() {
											a.pullHandoffFromPeer(p)
										}
									} else {
										if a.current.VideoID != "" {
											if m3.Button(c, m3.ButtonSpec{Label: "Play on " + p.Name, Kind: m3.Outlined, Key: "lan-send-" + p.ID}).Clicked() {
												a.sendHandoffToPeer(p)
											}
										} else {
											if m3.Button(c, m3.ButtonSpec{Label: "Control", Kind: m3.Outlined, Key: "lan-ctrl-" + p.ID}).Clicked() {
												a.attachLANController(p)
											}
										}
										if hasState && st.Current != nil && st.Current.Title != "" {
											if m3.Button(c, m3.ButtonSpec{Label: "Move here", Kind: m3.Outlined, Key: "lan-pull-" + p.ID}).Clicked() {
												a.pullHandoffFromPeer(p)
											}
										}
									}
								}
								if isPaired && isLive && m3.Button(c, m3.ButtonSpec{Label: "Disconnect", Kind: m3.Outlined, Key: "lan-disc-" + p.ID}).Clicked() {
									a.disconnectLANController()
								}
							})
						})
					}
				})
			}
			if !a.lanLastSyncAt.IsZero() || len(a.lanSyncLogs) > 0 {
				ui.Column(c.Key("lan-sync-history")).Gap(4).Padding(10).Radius(m3.Medium).Background(sc.SurfaceContainerLow).Children(func() {
					header := "Sync Activity"
					if !a.lanLastSyncAt.IsZero() {
						header += " · Last: " + a.lanLastSyncAt.Format("15:04:05")
					}
					m3.Text(c, m3.LabelMedium, header).TextColor(sc.OnSurface).FontWeight(500)
					for i, entry := range a.lanSyncLogs {
						if i >= 6 {
							break
						}
						m3.Text(c.Key(fmt.Sprintf("sync-log-%d", i)), m3.BodySmall, entry).TextColor(sc.OnSurfaceVariant)
					}
				})
			}
		}
	})
}
