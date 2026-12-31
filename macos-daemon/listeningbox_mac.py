#!/usr/bin/env python3
"""
ListeningBox macOS Background Daemon
Watches Apple Music (Music.app) on macOS without ever launching it if closed,
pushes live `playing_now` and scrobbles to ListenBrainz with MusicBrainz cover-art
linking (preserving raw metadata untouched), persists an offline queue, and cleanly
clears `playing_now` on pause/quit so companion scrobblers (like live_scrobbler.py)
can take over.

Zero third-party dependencies — uses only the Python 3 standard library.
"""
import json
import os
import re
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

CONFIG_DIR = Path.home() / ".config" / "listeningbox"
CONFIG_PATH = CONFIG_DIR / "config.json"
CACHE_PATH = CONFIG_DIR / "mbid_cache_v2.json"
QUEUE_PATH = CONFIG_DIR / "pending_listens.json"

LB_BASE = "https://api.listenbrainz.org"
MB_BASE = "https://musicbrainz.org"
CLIENT_NAME = "ListeningBox"
CLIENT_VERSION = "1.0.0"
USER_AGENT = f"{CLIENT_NAME}-macOS/{CLIENT_VERSION} (https://github.com/BoxIsMyNamee/ListeningBox)"

POLL_SECONDS = 2.0
PLAYING_NOW_DELAY = 5.0
PAUSE_CLEAR_DELAY = 15.0
MAX_CACHE_ENTRIES = 500
RUNNING = True

APPLESCRIPT_NOW_PLAYING = r'''
tell application "Music"
    if player state is stopped then
        return "STOPPED"
    end if
    set pState to (player state as string)
    set pPos to (player position as string)
    set curTrack to current track
    set tName to (name of curTrack as string)
    set tArtist to (artist of curTrack as string)
    set tAlbum to (album of curTrack as string)
    set tDur to (duration of curTrack as string)
    set tNum to (track number of curTrack as string)
    set tId to (persistent ID of curTrack as string)
    return pState & tab & pPos & tab & tDur & tab & tNum & tab & tId & tab & tArtist & tab & tName & tab & tAlbum
end tell
'''


def log(msg: str) -> None:
    ts = time.strftime("%Y-%m-%d %H:%M:%S")
    print(f"[{ts}] {msg}", flush=True)


def handle_signal(signum, _frame):
    global RUNNING
    log(f"Received signal {signum}, shutting down...")
    RUNNING = False


def load_config() -> Dict[str, Any]:
    if not CONFIG_PATH.exists():
        raise FileNotFoundError(f"Missing config file at {CONFIG_PATH}. Run install.sh first.")
    return json.loads(CONFIG_PATH.read_text(encoding="utf-8"))


def http_json(
    method: str,
    url: str,
    headers: Optional[Dict[str, str]] = None,
    body: Optional[Dict[str, Any]] = None,
    timeout: float = 12.0,
) -> Tuple[int, Optional[Dict[str, Any]], str]:
    req_headers = {"User-Agent": USER_AGENT}
    if headers:
        req_headers.update(headers)
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        req_headers["Content-Type"] = "application/json"

    req = urllib.request.Request(url, data=data, headers=req_headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            parsed = json.loads(raw) if raw.strip() else None
            return resp.status, parsed, raw
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", errors="replace")
        try:
            parsed = json.loads(raw) if raw.strip() else None
        except Exception:
            parsed = None
        return e.code, parsed, raw
    except Exception as e:
        return 0, None, str(e)


class MBIDResolver:
    def __init__(self) -> None:
        self.cache: Dict[str, Dict[str, Any]] = self._load_cache()
        self.negative_cache: set = set()

    def _load_cache(self) -> Dict[str, Dict[str, Any]]:
        try:
            if CACHE_PATH.exists():
                return json.loads(CACHE_PATH.read_text(encoding="utf-8"))
        except Exception:
            pass
        return {}

    def _save_cache(self) -> None:
        try:
            CONFIG_DIR.mkdir(parents=True, exist_ok=True)
            tmp = CACHE_PATH.with_suffix(".tmp")
            tmp.write_text(json.dumps(self.cache, indent=2), encoding="utf-8")
            os.replace(tmp, CACHE_PATH)
        except Exception:
            pass

    @staticmethod
    def _clean_release_for_query(album: Optional[str]) -> Optional[str]:
        if not album:
            return None
        for suffix in (" - Single", " - EP"):
            if album.endswith(suffix) and len(album) > len(suffix):
                return album[: -len(suffix)].strip()
        return album

    @staticmethod
    def _clean_title_for_query(title: str) -> str:
        cleaned = re.sub(r"\s*\[[^\]]*\]", "", title)
        cleaned = re.sub(r"\s*\([^\)]*\)", "", cleaned)
        cleaned = re.sub(r"\s+", " ", cleaned).strip()
        return cleaned

    def lookup(self, artist: str, title: str, album: Optional[str], token: str) -> Optional[Dict[str, Any]]:
        key = f"{artist.lower()}|{title.lower()}|{(album or '').lower()}"
        if key in self.cache:
            return self.cache[key]
        if key in self.negative_cache:
            return None

        had_transient = False
        partial_match: Optional[Dict[str, Any]] = None

        # 1a/1b. Authenticated ListenBrainz lookup (with release, then without release)
        for include_release in ([True, False] if album else [False]):
            status, match = self._lookup_lb(artist, title, album if include_release else None, token)
            if status == "transient":
                had_transient = True
            elif match:
                if match.get("release_mbid"):
                    match = self._enrich_with_caa_release(match, token)
                    self._store(key, match)
                    return match
                if partial_match is None:
                    partial_match = match

        # 1c. Retry ListenBrainz with bracketed/parenthesized suffixes stripped from title (search query only)
        cleaned_title = self._clean_title_for_query(title)
        if cleaned_title and cleaned_title.lower() != title.lower():
            status, match = self._lookup_lb(artist, cleaned_title, None, token)
            if status == "transient":
                had_transient = True
            elif match:
                if match.get("release_mbid"):
                    match = self._enrich_with_caa_release(match, token)
                    self._store(key, match)
                    return match
                if partial_match is None:
                    partial_match = match

        # 2. Gentle single-shot MusicBrainz fallback (search query only; raw metadata untouched)
        search_title = cleaned_title or title
        status, mb_match = self._lookup_mb(artist, search_title, self._clean_release_for_query(album))
        if status == "transient":
            had_transient = True
        elif mb_match:
            mb_match = self._enrich_with_caa_release(mb_match, token)
            self._store(key, mb_match)
            return mb_match

        if partial_match:
            partial_match = self._enrich_with_caa_release(partial_match, token)
            self._store(key, partial_match)
            return partial_match

        if not had_transient:
            self.negative_cache.add(key)
        return None

    def _enrich_with_caa_release(self, match: Dict[str, Any], token: str) -> Dict[str, Any]:
        rec_mbid = match.get("recording_mbid")
        if not rec_mbid:
            return match
        caa_mbid = self._resolve_caa_release_mbid(rec_mbid, token)
        if caa_mbid:
            updated = dict(match)
            updated["release_mbid"] = caa_mbid
            return updated
        return match

    def _resolve_caa_release_mbid(self, recording_mbid: str, token: str) -> Optional[str]:
        url = (
            f"{LB_BASE}/1/metadata/recording/?"
            + urllib.parse.urlencode({"recording_mbids": recording_mbid, "inc": "release"})
        )
        code, data, _ = http_json("GET", url, headers={"Authorization": f"Token {token}"}, timeout=8.0)
        if not (200 <= code < 300) or not isinstance(data, dict):
            return None
        entry = data.get(recording_mbid)
        if not isinstance(entry, dict):
            return None
        rel = entry.get("release")
        if isinstance(rel, dict):
            caa = rel.get("caa_release_mbid")
            if isinstance(caa, str) and caa:
                return caa
        return None

    def _store(self, key: str, match: Dict[str, Any]) -> None:
        if len(self.cache) >= MAX_CACHE_ENTRIES:
            oldest = next(iter(self.cache))
            self.cache.pop(oldest, None)
        self.cache[key] = match
        self._save_cache()

    def _lookup_lb(
        self, artist: str, title: str, album: Optional[str], token: str
    ) -> Tuple[str, Optional[Dict[str, Any]]]:
        params = {"artist_name": artist, "recording_name": title}
        if album:
            params["release_name"] = album
        url = f"{LB_BASE}/1/metadata/lookup/?{urllib.parse.urlencode(params)}"
        code, data, _ = http_json("GET", url, headers={"Authorization": f"Token {token}"})
        if code == 0 or code >= 500 or code == 429:
            return "transient", None
        if not (200 <= code < 300) or not isinstance(data, dict):
            return "not_found", None
        match = {
            "recording_mbid": data.get("recording_mbid"),
            "release_mbid": data.get("release_mbid"),
            "artist_mbids": data.get("artist_mbids") or [],
        }
        if match["recording_mbid"] or match["release_mbid"] or match["artist_mbids"]:
            return "found", match
        return "not_found", None

    def _lookup_mb(
        self, artist: str, title: str, album: Optional[str]
    ) -> Tuple[str, Optional[Dict[str, Any]]]:
        esc = lambda s: s.replace("\\", "\\\\").replace('"', '\\"')
        q = f'recording:"{esc(title)}" AND artist:"{esc(artist)}"'
        if album:
            q += f' AND release:"{esc(album)}"'
        url = f"{MB_BASE}/ws/2/recording/?{urllib.parse.urlencode({'query': q, 'fmt': 'json', 'limit': '5'})}"
        code, data, _ = http_json("GET", url, headers={"Accept": "application/json"}, timeout=8.0)
        if code == 0 or code >= 500 or code == 429:
            return "transient", None
        if not (200 <= code < 300) or not isinstance(data, dict):
            return "not_found", None
        recordings = [r for r in (data.get("recordings") or []) if (r.get("score") or 0) >= 80]
        if not recordings:
            return "not_found", None
        best = recordings[0]
        artist_mbids = [
            c["artist"]["id"]
            for c in (best.get("artist-credit") or [])
            if isinstance(c, dict) and isinstance(c.get("artist"), dict) and c["artist"].get("id")
        ]
        releases = best.get("releases") or []
        chosen = None
        if album:
            al = album.lower()
            chosen = next((r for r in releases if (r.get("title") or "").lower() == al), None)
        if not chosen:
            chosen = next((r for r in releases if (r.get("status") or "").lower() == "official"), None)
        if not chosen and releases:
            chosen = releases[0]
        return "found", {
            "recording_mbid": best.get("id"),
            "release_mbid": chosen.get("id") if chosen else None,
            "artist_mbids": artist_mbids,
        }


class ListenBrainzClient:
    def __init__(self, token: str, username: str) -> None:
        self.token = token
        self.username = username

    def _auth_headers(self) -> Dict[str, str]:
        return {"Authorization": f"Token {self.token}"}

    def current_playing_now(self) -> Optional[Tuple[str, str, str]]:
        """Returns (submission_client, artist_name, track_name) for active ListenBrainz playing-now, or None."""
        if not self.username:
            return None
        url = f"{LB_BASE}/1/user/{urllib.parse.quote(self.username)}/playing-now"
        code, data, _ = http_json("GET", url, headers=self._auth_headers(), timeout=5.0)
        if code != 200 or not isinstance(data, dict):
            return None
        listens = (data.get("payload") or {}).get("listens") or []
        if not listens:
            return None
        tm = listens[0].get("track_metadata") or {}
        info = tm.get("additional_info") or {}
        return (
            (info.get("submission_client") or "").strip(),
            (tm.get("artist_name") or "").strip(),
            (tm.get("track_name") or "").strip(),
        )

    def build_track_metadata(self, track: Dict[str, Any], mbids: Optional[Dict[str, Any]]) -> Dict[str, Any]:
        additional: Dict[str, Any] = {
            "media_player": "Apple Music",
            "submission_client": CLIENT_NAME,
            "submission_client_version": CLIENT_VERSION,
            "music_service": "music.apple.com",
        }
        if track.get("duration") and track["duration"] > 0:
            additional["duration_ms"] = int(round(track["duration"] * 1000))
        if track.get("track_number") and track["track_number"] > 0:
            additional["tracknumber"] = int(track["track_number"])
        if mbids:
            if mbids.get("recording_mbid"):
                additional["recording_mbid"] = mbids["recording_mbid"]
            if mbids.get("release_mbid"):
                additional["release_mbid"] = mbids["release_mbid"]
            if mbids.get("artist_mbids"):
                additional["artist_mbids"] = mbids["artist_mbids"]

        meta: Dict[str, Any] = {
            "artist_name": track["artist"],
            "track_name": track["title"],
            "additional_info": additional,
        }
        if track.get("album"):
            meta["release_name"] = track["album"]
        return meta

    def submit_playing_now(self, track: Dict[str, Any], mbids: Optional[Dict[str, Any]]) -> Tuple[bool, str]:
        body = {
            "listen_type": "playing_now",
            "payload": [{"track_metadata": self.build_track_metadata(track, mbids)}],
        }
        code, _, raw = http_json("POST", f"{LB_BASE}/1/submit-listens", headers=self._auth_headers(), body=body)
        return (200 <= code < 300), f"HTTP {code}: {raw[:160]}"

    def clear_playing_now(self, expected_artist: Optional[str] = None, expected_title: Optional[str] = None) -> bool:
        """Delete playing-now ONLY if it still belongs to this client and the track we sent."""
        active = self.current_playing_now()
        if active is None:
            return False
        owner, active_artist, active_title = active
        if owner and owner.lower() != CLIENT_NAME.lower():
            log(f"Skipped clearing Playing Now (owned by {owner})")
            return False
        if expected_artist and expected_title:
            if (active_artist.lower(), active_title.lower()) != (expected_artist.lower(), expected_title.lower()):
                log(f"Skipped clearing Playing Now (another device took over: {active_artist} - {active_title})")
                return False
        http_json(
            "POST",
            f"{LB_BASE}/1/playing-now/delete",
            headers=self._auth_headers(),
            body={"submission_client": CLIENT_NAME},
            timeout=6.0,
        )
        return True

    def submit_single(
        self, track: Dict[str, Any], listened_at: int, mbids: Optional[Dict[str, Any]]
    ) -> Tuple[int, str]:
        body = {
            "listen_type": "single",
            "payload": [
                {
                    "listened_at": listened_at,
                    "track_metadata": self.build_track_metadata(track, mbids),
                }
            ],
        }
        code, _, raw = http_json("POST", f"{LB_BASE}/1/submit-listens", headers=self._auth_headers(), body=body)
        return code, raw[:160]

    def submit_import(self, items: List[Dict[str, Any]]) -> Tuple[int, str]:
        payload = [
            {
                "listened_at": item["listened_at"],
                "track_metadata": self.build_track_metadata(item["track"], item.get("mbids")),
            }
            for item in items
        ]
        body = {"listen_type": "import", "payload": payload}
        code, _, raw = http_json("POST", f"{LB_BASE}/1/submit-listens", headers=self._auth_headers(), body=body)
        return code, raw[:160]


def is_music_app_running() -> bool:
    try:
        res = subprocess.run(["pgrep", "-x", "Music"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        return res.returncode == 0
    except Exception:
        return False


_LAST_POLL_ERROR: Optional[str] = None


def _safe_float(val: str) -> float:
    try:
        return float(val)
    except Exception:
        return 0.0


def _safe_int(val: str) -> int:
    try:
        return int(float(val))
    except Exception:
        return 0


def poll_apple_music() -> Tuple[bool, Optional[Dict[str, Any]], float]:
    """Returns (is_playing, track_dict_or_None, player_position)."""
    global _LAST_POLL_ERROR
    if not is_music_app_running():
        return False, None, 0.0
    try:
        res = subprocess.run(
            ["osascript", "-e", APPLESCRIPT_NOW_PLAYING],
            capture_output=True,
            text=True,
            timeout=5,
        )
        if res.returncode != 0:
            err = (res.stderr or f"osascript exit {res.returncode}").strip()
            if err != _LAST_POLL_ERROR:
                _LAST_POLL_ERROR = err
                log(f"AppleScript error: {err}")
            return False, None, 0.0
        _LAST_POLL_ERROR = None
        out = res.stdout.strip()
        if not out or out == "STOPPED":
            return False, None, 0.0
        parts = out.split("\t")
        if len(parts) < 7:
            return False, None, 0.0
        state = parts[0].strip().lower()
        pos = _safe_float(parts[1])
        dur = _safe_float(parts[2])
        tnum = _safe_int(parts[3])
        pid = parts[4].strip()
        artist = parts[5].strip()
        title = parts[6].strip()
        album = parts[7].strip() if len(parts) > 7 else ""
        if album == "missing value":
            album = ""
        if not artist or artist == "missing value" or not title or title == "missing value":
            return False, None, 0.0
        track = {
            "id": pid,
            "artist": artist,
            "title": title,
            "album": album or None,
            "duration": dur,
            "track_number": tnum if tnum > 0 else None,
            "key": f"{pid}|{artist}|{title}|{album}",
        }
        return (state == "playing"), track, pos
    except Exception as e:
        err = str(e)
        if err != _LAST_POLL_ERROR:
            _LAST_POLL_ERROR = err
            log(f"Poll error: {err}")
        return False, None, 0.0


def load_queue() -> List[Dict[str, Any]]:
    try:
        if QUEUE_PATH.exists():
            return json.loads(QUEUE_PATH.read_text(encoding="utf-8"))
    except Exception:
        pass
    return []


def save_queue(queue: List[Dict[str, Any]]) -> None:
    try:
        CONFIG_DIR.mkdir(parents=True, exist_ok=True)
        tmp = QUEUE_PATH.with_suffix(".tmp")
        tmp.write_text(json.dumps(queue, indent=2), encoding="utf-8")
        os.replace(tmp, QUEUE_PATH)
    except Exception:
        pass


def flush_queue(client: ListenBrainzClient, queue: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    if not queue:
        return queue
    remaining: List[Dict[str, Any]] = []
    synced = 0
    for i in range(0, len(queue), 50):
        chunk = queue[i : i + 50]
        code, raw = client.submit_import(chunk)
        if 200 <= code < 300:
            synced += len(chunk)
        elif code == 400:
            for item in chunk:
                icode, iraw = client.submit_single(item["track"], item["listened_at"], item.get("mbids"))
                if 200 <= icode < 300:
                    synced += 1
                elif icode == 400:
                    log(f"Dropped invalid queued listen {item['track']['artist']} - {item['track']['title']}: {iraw}")
                else:
                    remaining.append(item)
        else:
            remaining.extend(queue[i:])
            log(f"Queue sync paused (HTTP {code}): {raw}")
            break
    if synced > 0:
        log(f"Synced {synced} queued listen(s) to ListenBrainz")
    save_queue(remaining)
    return remaining


def compute_threshold(duration: float) -> float:
    if not duration or duration <= 0:
        return 30.0
    if duration < 30.0:
        return 0.0
    return min(duration * 0.5, 240.0)


def main() -> None:
    signal.signal(signal.SIGTERM, handle_signal)
    signal.signal(signal.SIGINT, handle_signal)

    cfg = load_config()
    token = (cfg.get("listenbrainz_token") or "").strip()
    if not token:
        log("No listenbrainz_token in config.json; exiting.")
        sys.exit(1)

    username = (cfg.get("username") or "").strip()
    if not username:
        code, data, _ = http_json(
            "GET", f"{LB_BASE}/1/validate-token", headers={"Authorization": f"Token {token}"}
        )
        if code == 200 and isinstance(data, dict) and data.get("valid"):
            username = data.get("user_name") or ""

    client = ListenBrainzClient(token=token, username=username)
    resolver = MBIDResolver()
    queue = load_queue()
    if queue:
        queue = flush_queue(client, queue)

    log(f"ListeningBox macOS daemon started (user: {username or 'unknown'}, client: {CLIENT_NAME})")

    current_track: Optional[Dict[str, Any]] = None
    current_mbids: Optional[Dict[str, Any]] = None
    track_started_at: float = 0.0
    accumulated: float = 0.0
    threshold: float = 0.0
    has_scrobbled: bool = False
    has_sent_playing_now: bool = False
    last_playing_now_track: Optional[Tuple[str, str]] = None
    playing_now_due_at: Optional[float] = None
    paused_since: Optional[float] = None
    last_tick: Optional[float] = None
    last_pos: float = 0.0

    def finalize_outgoing() -> None:
        nonlocal queue, has_scrobbled, accumulated
        if not current_track or has_scrobbled or threshold <= 0:
            return
        if last_tick is not None:
            accumulated += min(max(0.0, time.time() - last_tick), 30.0)
        if accumulated >= threshold:
            has_scrobbled = True
            code, raw = client.submit_single(current_track, int(track_started_at), current_mbids)
            if 200 <= code < 300:
                art = " [art linked]" if (current_mbids and current_mbids.get("release_mbid")) else ""
                log(f"Scrobbled: {current_track['artist']} - {current_track['title']}{art}")
                queue = flush_queue(client, queue)
            else:
                queue.append({"track": current_track, "listened_at": int(track_started_at), "mbids": current_mbids})
                save_queue(queue)
                log(f"Queued scrobble (HTTP {code}): {current_track['artist']} - {current_track['title']} ({raw})")

    try:
        while RUNNING:
            now = time.time()
            is_playing, track, pos = poll_apple_music()

            if track is None:
                if current_track is not None:
                    finalize_outgoing()
                    current_track = None
                    current_mbids = None
                    accumulated = 0.0
                    threshold = 0.0
                    has_scrobbled = False
                    playing_now_due_at = None
                    last_tick = None
                    if paused_since is None:
                        paused_since = now
                if has_sent_playing_now and paused_since is not None and (now - paused_since) >= PAUSE_CLEAR_DELAY:
                    exp_a, exp_t = last_playing_now_track or (None, None)
                    if client.clear_playing_now(exp_a, exp_t):
                        log("Cleared Playing Now (Music.app stopped)")
                    has_sent_playing_now = False
                    last_playing_now_track = None
                time.sleep(POLL_SECONDS)
                continue

            # Track changed
            if current_track is None or track["key"] != current_track["key"]:
                finalize_outgoing()
                current_track = track
                current_mbids = resolver.lookup(track["artist"], track["title"], track.get("album"), token)
                track_started_at = now
                accumulated = 0.0
                threshold = compute_threshold(track.get("duration") or 0.0)
                has_scrobbled = False
                has_sent_playing_now = False
                playing_now_due_at = (now + PLAYING_NOW_DELAY) if is_playing else None
                paused_since = None if is_playing else now
                last_tick = now if is_playing else None
                last_pos = pos
            elif is_playing:
                # Resumed from pause
                if paused_since is not None:
                    was_long_pause = (now - paused_since) >= 30.0
                    paused_since = None
                    if was_long_pause or not has_sent_playing_now:
                        has_sent_playing_now = False
                        playing_now_due_at = now + PLAYING_NOW_DELAY

                # Loop / repeat detection
                if has_scrobbled and last_pos > 20.0 and pos < 10.0:
                    track_started_at = now
                    accumulated = 0.0
                    has_scrobbled = False
                    has_sent_playing_now = False
                    playing_now_due_at = now + PLAYING_NOW_DELAY

                if last_tick is not None:
                    accumulated += min(max(0.0, now - last_tick), 30.0)
                last_tick = now
                last_pos = pos
            else:
                # Paused on same track
                last_tick = None
                playing_now_due_at = None
                if paused_since is None:
                    paused_since = now
                if has_sent_playing_now and (now - paused_since) >= PAUSE_CLEAR_DELAY:
                    exp_a, exp_t = last_playing_now_track or (None, None)
                    if client.clear_playing_now(exp_a, exp_t):
                        log("Cleared Playing Now (paused)")
                    has_sent_playing_now = False
                    last_playing_now_track = None

            # Send Playing Now once debounce elapses
            if is_playing and current_track and not has_sent_playing_now and playing_now_due_at and now >= playing_now_due_at:
                ok, info = client.submit_playing_now(current_track, current_mbids)
                if ok:
                    has_sent_playing_now = True
                    last_playing_now_track = (current_track["artist"], current_track["title"])
                    playing_now_due_at = None
                    art = " [art linked]" if (current_mbids and current_mbids.get("release_mbid")) else ""
                    log(f"Playing Now: {current_track['artist']} - {current_track['title']}{art}")
                else:
                    log(f"Playing Now failed: {info}")
                    playing_now_due_at = now + 15.0

            # Scrobble when threshold reached
            if is_playing and current_track and not has_scrobbled and threshold > 0 and accumulated >= threshold:
                has_scrobbled = True
                code, raw = client.submit_single(current_track, int(track_started_at), current_mbids)
                if 200 <= code < 300:
                    art = " [art linked]" if (current_mbids and current_mbids.get("release_mbid")) else ""
                    log(f"Scrobbled: {current_track['artist']} - {current_track['title']}{art}")
                    queue = flush_queue(client, queue)
                else:
                    queue.append({"track": current_track, "listened_at": int(track_started_at), "mbids": current_mbids})
                    save_queue(queue)
                    log(f"Queued scrobble (HTTP {code}): {current_track['artist']} - {current_track['title']} ({raw})")

            time.sleep(POLL_SECONDS)
    finally:
        if has_sent_playing_now:
            exp_a, exp_t = last_playing_now_track or (None, None)
            client.clear_playing_now(exp_a, exp_t)
        log("ListeningBox macOS daemon stopped.")


if __name__ == "__main__":
    main()
