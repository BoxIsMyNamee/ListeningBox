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
  - **Album art fallback chain:** Custom album art overrides (`linux-companion/custom_art.json`, auto-refreshed from GitHub every 10 min + local `~/.config/listeningbox-rpc/custom_art.json`, e.g., `Elevator Music - underscores (DJ Set)`) → Cover Art Archive (`release_mbid` `front-500`) → ListenBrainz `caa_release_mbid` (`front-500`) → iTunes Search API (`600x600bb`) → Deezer Search API (`500x500`) → hosted dark grey music note placeholder (`linux-companion/placeholder.jpg`).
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

---

## 4. Windows 11 Desktop Widget (`listeningbox-widget.exe`)
- **Binary:** Single self-contained 64-bit Windows GUI `.exe` (`~7.6 MB`, Go 1.24 + native Win32 + embedded WebView2 via `github.com/jchv/go-webview2`, `CGO_ENABLED=0`), zero admin/UAC required.
- **Download (archived in repo):** `https://github.com/BoxIsMyNamee/ListeningBox/raw/main/windows-widget/listeningbox-widget.zip` (`windows-widget/listeningbox-widget.zip`)
- **Source dir:** `windows-widget/src/` (inside `BoxIsMyNamee/ListeningBox`)
  - `main.go` — STA COM init, single-instance mutex (`Local\LastFmDesktopWidgetMutex`), Per-Monitor DPI v2.
  - `listenbrainz.go` — Keyless public ListenBrainz client: polls `/1/user/<username>/playing-now` (default `5s`), falls back to `/1/user/<username>/listens?count=1` when idle; extracts `caa_release_mbid` / `release_mbid`; preserves submitted `track_name`, `artist_name`, `release_name` verbatim for display.
  - `customart.go` — Fetches and auto-refreshes `linux-companion/custom_art.json` from GitHub every 10 minutes; checked FIRST before Apple Music / iTunes / CAA (`artist|album`, then `album`).
  - `applemusic.go` — Keyless Apple Music / iTunes lookup (`500`-entry in-memory cache keyed by track + `artist|album`):
    - Pass 1: `Artist + Title` (`entity=song`, strictly requires both artist/soundtrack `CollectionName` + title match so wrong albums never leak).
    - Pass 2: `Artist + Album` (`entity=song`, catches albums whose singles lack animated art).
    - Pass 3: Deep loose static art digging (`Artist + Title` → `Artist` → `Title`) for mistagged OSTs / game soundtracks.
    - Extracts 1:1 square `.m3u8` animated cover (`motionDetailSquare` / `<amp-ambient-video>` / `mvod.itunes.apple.com`) + `600x600bb` static art.
  - `webui.go` + `widget.html` — Local loopback server (`127.0.0.1:0`) serving embedded `widget.html` + `hls.light.min.js` (no external CDN), plus `/proxy?u=...` allowlisted to Apple/MZStatic/Fastly/Akamai/Cover Art Archive/`raw.githubusercontent.com` hosts. Rewrites `.m3u8` & `#EXT-X-MAP` URIs and strips HEVC (`hvc1`/`hev1`) variants when H.264 (`avc1`) is present for native Windows 11 WebView2 playback.
  - `widget.go` + `win32.go` + `render.go` — Frameless square Win32 window (`WS_POPUP | WS_EX_TOOLWINDOW | WS_EX_LAYERED`, Windows 11 `DWMWCP_ROUND` corners), system tray icon, right-click context menu, `WM_WINDOWPOSCHANGED` + 1s topmost watchdog (prevents UWP/Photos close from demoting Z-order), `HKCU\...\Run` user-level startup toggle, GDI fallback if WebView2 is unavailable.
  - `config.go` + `settings.go` — Native Win32 Settings dialog; config persisted at `%APPDATA%\LastFmWidget\config.json` (or portable `config.json` next to `.exe`), WebView2 cache at `%APPDATA%\LastFmWidget\WebView2`, non-sensitive logs at `%APPDATA%\LastFmWidget\debug.log`.
- **Art Fallback Chain:** Custom album art overrides (`custom_art.json`, auto-refreshed every 10 min) → Apple Music 1:1 animated cover (`.m3u8`, crossfaded over static) → iTunes `600x600bb` → Cover Art Archive `500px` (`caa_release_mbid` / `release_mbid`) → dark vinyl fallback.
- **UI & Controls:**
  - Full-width track title & artist (marquee auto-scroll if overflowing), no corner branding logo.
  - **Hover-only top controls:** tight top-left `LIVE` pill (pulsing emerald dot), top-right **Pause/Resume Animation** button (when animated art is active), and top-right **Pin/Lock** button.
  - **Pin/Unpin behavior:** Pinning locks drag/wheel-resize, enables `AlwaysOnTop`, and saves `(X, Y)` + `Locked` state across restarts; unpinning unlocks drag/resize and releases `AlwaysOnTop`.
  - **Debounce:** Holds current live track across transient non-live blips (3 consecutive non-live polls for a different track / 2 for same track); `(offline)` only after 3 consecutive failed polls (never contradicting `LIVE`).
  - **Active Schedule / Quiet Hours:** Configurable in Settings (days of week + start/end in local timezone, 12h or 24h). Outside active schedule, makes zero network calls and displays a clean `Quiet Hours` standby state.
- **Build & Test:**
  ```bash
  go test -v ./...
  GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./...
  GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="-H=windowsgui -s -w" -o listeningbox-widget.exe .
  ```
