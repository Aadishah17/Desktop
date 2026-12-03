# Echo Connect — LAN Continuity, Pairing & Sync Guide

**Echo Connect** connects **Echo Music Desktop** and **Echo Music (Android)** directly over your local Wi-Fi network — with zero cloud servers, zero accounts required for sync infrastructure, and full cross-device continuity.

---

## Requirements

- **Echo Music Desktop** and **Echo Music (Android)** updated to versions with secure pairing. Pair again after updating from a release that used 6-digit codes.
- Connect both devices to the same Wi-Fi network with multicast discovery enabled (`_echoconnect._tcp.`), or use USB with ADB forwarding as described below.

---

## 1. Pairing Your Devices

1. Open **Settings → Echo Connect** on each device.
2. Copy the pairing card shown on Desktop, transfer it using a channel you trust, and paste it into the peer card field on Android. Select **Pair**.
3. Repeat in the opposite direction with the card shown on Android. Confirm each full card came from the device you intend to connect.
4. Once both cards are saved, try **Force Sync** or choose the other device in the audio output picker.

Select **Unpair** on either device to revoke access from that device. Clear the pairing on both devices to remove both saved cards.

---

## 2. Automatic Sync (Every 5 Minutes & Force Sync)

Echo Connect syncs automatically every **5 minutes** in the background and supports on-demand **Force Sync** from **Settings → Echo Connect** on either device:

- **Local Playlists**: Bidirectional merge between Android's Room DB and Desktop's `Library → Synced Local Playlists` (`echo_connect_playlists.json`), deduplicated by `syncId`, title, and `videoId`.
- **Spotify Playlists**: Syncs your connected Spotify playlists from Android to Desktop under **Library → Spotify Playlists**. Clicking any synced Spotify track automatically resolves and plays it via YouTube Music.
- **Podcast Episode Progress**: Merges episode playback positions (`PositionMs`) and completion flags across both devices.

Both **Settings → Echo Connect** views display **Sync Activity / Sync Details** with exact timestamps and a log of what synced.

Update both devices to sync libraries larger than 4 MiB. Updated peers transfer each library snapshot in pages and support up to 32 MiB of library data per device. Pairing with an older secure client still supports small libraries through the original sync endpoint.

Sign in to YouTube Music separately on each device.

---

## 3. Playback Handoff & Remote Control

- **Playerbar & Now Playing Device Picker**: Click the **Echo Connect** icon in the bottom playerbar or the audio output pill in **Now Playing** to switch playback between **This Mac** (local speakers/headphones) and your paired phone. Active devices show a checkmark on the right.
- **Bidirectional Remote Control**:
  - When playing on your phone, Desktop's playerbar, scrubber, transport controls, volume slider, shuffle, repeat, and track clicks control your phone live.
  - When playing on Desktop, your phone's Full Player and MiniPlayer mirror Desktop's track, artwork, and live position — seeking, pausing, skipping, or picking a new song on your phone updates Desktop immediately.
- **Move Playback (`Move here` / `Play on <Device>`)**: Transfers the full Up Next queue and exact millisecond position to the target device and switches the other device into remote controller mode.
- **Continue here on Desktop Home** shows the paired Android phone's current track and position while it is playing. Select it to move the queue to Desktop once the phone confirms playback has paused.

---

## 4. Architecture & Endpoints (Developer Reference)

- **Discovery** uses mDNS `_echoconnect._tcp.`. Discovery shows addresses and names. Trust comes from the pairing card you saved.
- **Playback and sync** use HTTPS with mutual TLS. Each side verifies the other device's pinned certificate and requires it for every application request.
- **Paged library sync** uses `POST /v1/sync/page`. The initiator uploads its snapshot in order and downloads the peer's snapshot by page number. Each Base64 page carries up to 2 MiB of UTF-8 JSON within the 4 MiB HTTP message limit. Each client validates the full snapshot before merging. Incomplete transfers expire, and unpairing discards staged data.
- **USB** uses the same HTTPS protocol and certificate checks over ADB forwarding. Automatic USB discovery uses ports `45870` and `45871`. Free them before starting Echo Connect if another process is using them. To set up the default tunnels manually, run `adb forward tcp:45870 tcp:45870` and `adb reverse tcp:45871 tcp:45871` on Desktop.
