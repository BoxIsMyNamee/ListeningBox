# ListeningBox

A personal iOS keep-alive Apple Music / Marvis Pro scrobbler for **ListenBrainz** (built for sideloading via **Feather** or **SideStore**).

## Feather / SideStore Source Repo (Auto-Updating)
Add this repository URL directly in **Feather** (Sources → `+`) or **SideStore** (Sources → `+`):

```text
https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/app-repo.json
```

Every build automatically bumps the version, publishes a GitHub Release with `ListeningBox.ipa`, and updates `app-repo.json` so Feather detects new versions and lets you update in one tap.

## Features
- **Live `playing_now` status** pushed to ListenBrainz (configurable 0–15s debounce, default 5s).
- **Automatic Cover Art linking**: Looks up MusicBrainz IDs (`recording_mbid`, `release_mbid`, `artist_mbids`) via ListenBrainz + MusicBrainz fallback so ListenBrainz displays album art from Cover Art Archive—without modifying or stripping your track/artist/album names.
- **Invisible background keep-alive**: Uses an in-memory silent `AVAudioPlayer` with `.mixWithOthers` and never touches `MPNowPlayingInfoCenter` / `MPRemoteCommandCenter`, so it stays off your Lock Screen and won't pause Marvis Pro or YouTube.
- **Auto-sleep**: Automatically shuts off the silent keep-alive after 10 minutes (configurable) of paused/stopped playback so it doesn't drain battery overnight.
- **Offline queue**: Persists missed listens locally and syncs them automatically when back online.
- **Shortcuts Automation support**: Includes **Wake / Restart ListeningBox** (`openAppWhenRun = false`) so reopening Marvis Pro (even after force-closing it) silently restarts ListeningBox in the background.

## Auto-Restart When Opening Marvis Pro
1. Open Apple **Shortcuts** → **Automation** → **+**.
2. Choose **App** → select **Marvis** → **Is Opened** → **Run Immediately** (turn **Notify When Run** OFF).
3. Tap **Next** → **New Blank Automation** → **Add Action** → search **Wake / Restart ListeningBox**.
