# Last.fm Desktop Widget (Windows 11)

A tiny, self-contained, native Win32 `.exe` written in pure Go (zero external dependencies, zero admin/UAC required) that displays your live Last.fm **Now Playing** status and album art as a sleek always-on-top square widget.

## Features
- **Single `.exe`, no installer, no admin/UAC** — runs completely in user space.
- **Native Windows 11 look** — frameless rounded corners (`DWMWA_WINDOW_CORNER_PREFERENCE`), Per-Monitor DPI v2 crispness, ClearType Segoe UI text, and minimal RAM footprint (~10–15 MB).
- **Live album art + vinyl fallback** — full-bleed center-cropped album art with bilinear scaling and a smooth dark gradient scrim; falls back to a dark vinyl disc when Last.fm has no artwork.
- **Live indicator & marquee scroll** — pulsing green `LIVE` pill while actively scrobbling, plus smooth horizontal scrolling for long track/artist names.
- **System tray integration** — stays out of your taskbar/Alt-Tab clutter and lives cleanly in the tray.
- **Portable or `%APPDATA%` config** — saves settings to `%APPDATA%\LastFmWidget\config.json` (or a `config.json` placed next to the `.exe` for portable mode).

## Controls
- **Left-click & drag**: Move the widget anywhere (position is saved automatically).
- **Mouse wheel**: Resize the square smoothly (`120×120` to `500×500`).
- **Right-click** (on widget or tray icon): Context menu for Always on Top, Size presets, Opacity, Hover-only text mode, Refresh Now, Settings, Start with Windows, and Quit.
- **Double-click**: Open the currently playing track on Last.fm (or Settings if not yet configured).

## First-Time Setup
1. Run `lastfm-widget.exe`.
2. The Settings dialog opens automatically on first launch.
3. Enter your **Last.fm Username** and leave **API Key** blank to use free keyless mode (reads your public Last.fm profile page every 15s — make sure "Hide recent listening information" is off in your Last.fm privacy settings). If you have a Last.fm Pro API key, you can optionally paste it in to use the official JSON API.
4. Click **Save**.

## Building from Source
Requires Go 1.22+ (works from Windows, Linux, or macOS with zero CGo):

```bash
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="-H=windowsgui -s -w" -o lastfm-widget.exe .
```
