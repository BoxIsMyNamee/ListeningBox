# ListeningBox Ecosystem Handoff (2026-12-31)

## Overview
**ListeningBox** (`BoxIsMyNamee/ListeningBox`, public GitHub repo) is Harper's personal Apple Music / Marvis Pro → **ListenBrainz** (`HarperSeemsCool`) scrobbling and live Discord Rich Presence ecosystem across 3 devices — replacing Last.fm Pro and Vencord's `MusicRichPresence`.

**Core design rules (DO NOT BREAK):**
1. **Never strip or alter submitted track metadata** (`track_name`, `artist_name`, `release_name`). Any cleaning (`- Single`, `- EP`, `[...]`, `(...)`) is strictly **search-query-only** for MBID / art resolution.
2. **Never touch `MPNowPlayingInfoCenter` or `MPRemoteCommandCenter`** on iOS (keeps lock screen / Dynamic Island completely clean).
3. **Never commit secrets or ListenBrainz tokens** to `BoxIsMyNamee/ListeningBox`.
4. **Always guard `POST /1/playing-now/delete`** by checking `GET /1/user/<username>/playing-now` first and only clearing if the active `submission_client` AND `(artist_name, track_name)` still match what this device sent.

---

## 1. iOS App (`ListeningBox`, currently `v1.0.15`)
- **Device:** iPhone 17 (latest iOS), sideloaded via **Feather** (also SideStore-compatible).
- **Feather / SideStore Repo URL:**
  `https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/app-repo.json`
- **Source:** `ListeningBox/` (`ListeningBoxApp.swift`, `Models/TrackInfo.swift`, `Services/ScrobbleManager.swift`, `Services/ListenBrainzClient.swift`, `Services/SilentAudioKeepAlive.swift`, `Services/KeychainHelper.swift`, `Intents/ListeningBoxIntents.swift`, `Views/ContentView.swift`, `Views/SettingsView.swift`).
- **How it stays alive:** Silent `.mixWithOthers` `AVAudioPlayer` keep-alive (`UIBackgroundModes: [audio]`), auto-sleeps when paused/idle, wakes cleanly via App Intents (`WakeListeningBoxIntent`, `openAppWhenRun = false`) hooked to iOS Shortcuts automations when opening Marvis Pro / Apple Music.
- **MBID & Cover Art resolution:**
  1. Authenticated `GET /1/metadata/lookup/` (`Authorization: Token ...`) with release, then without release, then with `[...]`/`(...)` stripped from search query only.
  2. Gentle single-shot MusicBrainz fallback (never negative-cached on transient `503`/`429`).
  3. Enriches matched `recording_mbid` via ListenBrainz `GET /1/metadata/recording/?inc=release` to prefer `caa_release_mbid` (fixes 404 Cover Art Archive pressings).
  4. Persistent 500-entry disk cache (`mbid_cache_v2.json`).
- **Pause-clear guard:** `clearPlayingNow` verifies ListenBrainz still shows this device's `(artist, title)` before calling `/1/playing-now/delete` so pausing iPhone never wipes Mac playback.
- **CI / Builds:** `.github/workflows/build-ipa.yml` runs on `macos-15-intel` (bypasses arm64 runner capacity timeouts), generates project via XcodeGen (`project.yml` does **not** overwrite `Info.plist`), verifies `Info.plist` keys, publishes a GitHub Release (`v1.0.<run_number>`), and updates `app-repo.json`.
- **Feather update tip:** If Feather stalls at "Sending Payload", swipe ListeningBox closed from the app switcher first (active background audio session blocks `installd`) and retry.

---

## 2. macOS Background Daemon (`macos-daemon/listeningbox_mac.py`)
- **Device:** MacBook Air M4 (`harbor@BEAN`).
- **Installed paths:**
  - Script: `~/.local/bin/listeningbox_mac.py`
  - Config: `~/.config/listeningbox/config.json` (`chmod 600`)
  - MBID cache: `~/.config/listeningbox/mbid_cache_v2.json`
  - Offline queue: `~/.config/listeningbox/pending_listens.json`
  - LaunchAgent: `~/Library/LaunchAgents/com.boxismynamee.listeningbox.plist` (auto-starts at login)
  - Logs: `~/Library/Logs/listeningbox.log` / `listeningbox.err.log`
- **Behavior:** Zero-dependency Python 3 + AppleScript polling `Music.app` every 2s (never launches Music.app if closed). Uses `submission_client: "ListeningBox"` so Manjaro's `live_scrobbler.py` yields automatically. Same `caa_release_mbid` enrichment, bracket/paren search fallback, and track-ownership pause-clear guard (`91cccfc`).
- **Update / restart command (run on Mac `harbor@BEAN`):**
  ```bash
  curl -fsSL https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/macos-daemon/listeningbox_mac.py -o ~/.local/bin/listeningbox_mac.py && \
  launchctl kickstart -k "gui/$(id -u)/com.boxismynamee.listeningbox"
  ```

---

## 3. Manjaro Always-On Server (`harbor@BEANED`, `192.168.4.28` / `BEANED.local`)
- **SSH access:** `sshd.service` enabled permanently at boot. From Mac: `ssh beaned` (configured in Mac `~/.ssh/config`).
- **Discord Desktop:** Running **stock Flatpak Discord** (Vencord removed; no client mods required). IPC socket at `/run/user/1000/app/com.discordapp.Discord/discord-ipc-0`.

### 3a. Discord Rich Presence Bridge (`linux-companion/discord_rpc_bridge.py`)
- **Installed paths:**
  - Script: `~/.local/bin/listeningbox_discord_rpc.py`
  - Art + `song.link` cache: `~/.config/listeningbox-rpc/art_cache_v2.json`
  - Systemd user unit: `~/.config/systemd/user/listeningbox-discord-rpc.service` (enabled at boot)
- **Behavior:** Zero-dependency Python 3 daemon polling `GET https://api.listenbrainz.org/1/user/HarperSeemsCool/playing-now` every 5s and pushing native Discord IPC `SET_ACTIVITY` (`type: 2`, `status_display_type: 0`):
  - **Member list & header:** `Track - Artist` (e.g. `Take My Breath - The Weeknd`, with Discord's native green `🎵` icon)
  - **Profile card body:** `Track` (bold) / `Artist` / `Album` + live progress bar
  - **Clickable album art & track title:** opens `https://song.link/i/<itunes_track_id>` or `https://song.link/d/<deezer_track_id>`
  - **Never queries `musicbrainz.org`** (100% immune to MusicBrainz 503s / `No MBID` drops).
  - **Album art fallback chain:** Cover Art Archive (`release_mbid` `front-500`) → ListenBrainz `caa_release_mbid` (`front-500`) → iTunes Search API (`600x600bb`) → Deezer Search API (`500x500`) → ListenBrainz logo fallback.
- **Update / logs (run on Manjaro `harbor@BEANED`):**
  ```bash
  curl -fsSL https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/linux-companion/discord_rpc_bridge.py -o ~/.local/bin/listeningbox_discord_rpc.py && \
  systemctl --user restart listeningbox-discord-rpc
  journalctl --user -u listeningbox-discord-rpc -f
  ```

### 3b. Room Mic Scrobbler (`linux-companion/live_scrobbler.py`)
- **Installed paths:**
  - Script: `~/multi-scrobbler/hscrobbleh/live_scrobbler.py`
  - Config: `~/.config/live_scrobbler/config.json` (`chmod 600`)
  - Unit: `~/.config/systemd/user/live_scrobbler.service`
  - Web dashboard: `http://192.168.4.28:8765`
- **Coordination:** Automatically yields to `YIELD_CLIENTS = {"listeningbox"}` (both iPhone and Mac) whenever ListenBrainz `playing-now` is active from ListeningBox, plus includes a 1-tap **Pause Mic / Resume Mic** button on `:8765`.
