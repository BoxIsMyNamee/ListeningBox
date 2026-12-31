#!/usr/bin/env python3
"""
ListeningBox Discord Rich Presence Bridge (Linux / macOS)

Watches a ListenBrainz user's `playing-now` endpoint and updates the local
Discord desktop client over its IPC Unix socket (`discord-ipc-0`).

Why this exists:
  - Never drops off Discord on tracks with `No MBID` or MusicBrainz 503 errors
    (never queries musicbrainz.org at all).
  - Resolves high-res album artwork with a multi-source fallback chain:
      1. Cover Art Archive via `release_mbid` (verified with HEAD, skips 404s)
      2. ListenBrainz `/1/metadata/recording/?inc=release` -> `caa_release_mbid`
      3. iTunes Search API (song search, then album search, 600x600 artwork)
      4. Deezer Search API (500x500 artwork)
      5. ListenBrainz logo fallback (activity still renders cleanly)
  - Zero third-party Python dependencies (standard library only).
"""

import argparse
import json
import os
import re
import signal
import socket
import struct
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

LB_BASE = "https://api.listenbrainz.org"
CAA_BASE = "https://coverartarchive.org"
ITUNES_SEARCH = "https://itunes.apple.com/search"
DEEZER_SEARCH = "https://api.deezer.com/search"

# Same public Discord Application ID used by Vencord's MusicRichPresence
DEFAULT_CLIENT_ID = "1108588077900898414"
FALLBACK_ART_URL = "https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/linux-companion/placeholder.jpg"
CUSTOM_ART_URL = "https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/linux-companion/custom_art.json"
CUSTOM_ART_REFRESH_SECS = 600.0

USER_AGENT = "ListeningBox-DiscordRPC/1.0 (https://github.com/BoxIsMyNamee/ListeningBox)"
CACHE_DIR = Path.home() / ".config" / "listeningbox-rpc"
ART_CACHE_PATH = CACHE_DIR / "art_cache_v2.json"
LOCAL_CUSTOM_ART_PATH = CACHE_DIR / "custom_art.json"
MAX_ART_CACHE = 1000

RUNNING = True


def log(msg: str) -> None:
    ts = time.strftime("%Y-%m-%d %H:%M:%S")
    print(f"[{ts}] {msg}", flush=True)


def handle_signal(signum: int, _frame: Any) -> None:
    global RUNNING
    log(f"Received signal {signum}, shutting down...")
    RUNNING = False


def clean_query_text(text: str) -> str:
    """Strip bracketed/parenthesized suffixes and Apple Music '- Single'/'- EP' for art search only."""
    s = re.sub(r"\s*\[[^\]]*\]", "", text)
    s = re.sub(r"\s*\([^\)]*\)", "", s)
    s = re.sub(r"\s*-\s*(Single|EP)\s*$", "", s, flags=re.IGNORECASE)
    s = re.sub(r"\s+", " ", s).strip()
    return s or text.strip()


def http_get_json(url: str, headers: Optional[Dict[str, str]] = None, timeout: float = 8.0) -> Tuple[int, Any]:
    hdrs = {"User-Agent": USER_AGENT, "Accept": "application/json"}
    if headers:
        hdrs.update(headers)
    req = urllib.request.Request(url, headers=hdrs, method="GET")
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            return resp.status, json.loads(raw) if raw else None
    except urllib.error.HTTPError as e:
        return e.code, None
    except Exception:
        return 0, None


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


_NO_REDIRECT_OPENER = urllib.request.build_opener(_NoRedirect)


def url_exists(url: str, timeout: float = 5.0) -> bool:
    """Return True if a HEAD request returns 2xx or 3xx (Cover Art Archive returns 307 to archive.org)."""
    req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT}, method="HEAD")
    try:
        with _NO_REDIRECT_OPENER.open(req, timeout=timeout) as resp:
            return 200 <= resp.status < 400
    except urllib.error.HTTPError as e:
        return 300 <= e.code < 400
    except Exception:
        return False


class ArtResolver:
    def __init__(self, lb_token: Optional[str] = None) -> None:
        self.lb_token = lb_token
        self.cache: Dict[str, Dict[str, Optional[str]]] = self._load_cache()
        self.custom_albums: Dict[str, str] = {}
        self.custom_artist_albums: Dict[str, str] = {}
        self._custom_art_loaded_at: float = 0.0
        self._refresh_custom_art(force=True)

    def _refresh_custom_art(self, force: bool = False) -> None:
        now = time.time()
        if not force and (now - self._custom_art_loaded_at) < CUSTOM_ART_REFRESH_SECS:
            return
        self._custom_art_loaded_at = now
        albums: Dict[str, str] = {}
        artist_albums: Dict[str, str] = {}

        # 1. Remote manifest from BoxIsMyNamee/ListeningBox (auto-picks up newly added covers)
        code, remote = http_get_json(CUSTOM_ART_URL, timeout=6.0)
        if 200 <= code < 300 and isinstance(remote, dict):
            for k, v in (remote.get("albums") or {}).items():
                if isinstance(k, str) and isinstance(v, str) and v:
                    albums[k.strip().lower()] = v.strip()
            for k, v in (remote.get("artist_albums") or {}).items():
                if isinstance(k, str) and isinstance(v, str) and v:
                    artist_albums[k.strip().lower()] = v.strip()

        # 2. Optional local overrides (~/.config/listeningbox-rpc/custom_art.json) take precedence
        try:
            if LOCAL_CUSTOM_ART_PATH.exists():
                local = json.loads(LOCAL_CUSTOM_ART_PATH.read_text(encoding="utf-8"))
                if isinstance(local, dict):
                    for k, v in (local.get("albums") or {}).items():
                        if isinstance(k, str) and isinstance(v, str) and v:
                            albums[k.strip().lower()] = v.strip()
                    for k, v in (local.get("artist_albums") or {}).items():
                        if isinstance(k, str) and isinstance(v, str) and v:
                            artist_albums[k.strip().lower()] = v.strip()
        except Exception:
            pass

        if albums or artist_albums:
            self.custom_albums = albums
            self.custom_artist_albums = artist_albums

    def _match_custom_art(self, artist: str, album: Optional[str]) -> Optional[str]:
        if not album:
            return None
        self._refresh_custom_art()
        alb_l = album.strip().lower()
        art_l = artist.strip().lower()
        if f"{art_l}|{alb_l}" in self.custom_artist_albums:
            return self.custom_artist_albums[f"{art_l}|{alb_l}"]
        if alb_l in self.custom_albums:
            return self.custom_albums[alb_l]
        return None

    def _load_cache(self) -> Dict[str, Dict[str, Optional[str]]]:
        try:
            if ART_CACHE_PATH.exists():
                data = json.loads(ART_CACHE_PATH.read_text(encoding="utf-8"))
                if isinstance(data, dict):
                    return data
        except Exception:
            pass
        return {}

    def _save_cache(self) -> None:
        try:
            CACHE_DIR.mkdir(parents=True, exist_ok=True)
            tmp = ART_CACHE_PATH.with_suffix(".tmp")
            tmp.write_text(json.dumps(self.cache), encoding="utf-8")
            tmp.replace(ART_CACHE_PATH)
        except Exception:
            pass

    def _store(self, key: str, art_url: Optional[str], song_link: Optional[str]) -> None:
        if len(self.cache) >= MAX_ART_CACHE:
            oldest = next(iter(self.cache))
            self.cache.pop(oldest, None)
        self.cache[key] = {"art": art_url, "song_link": song_link}
        self._save_cache()

    def resolve(
        self,
        artist: str,
        track: str,
        album: Optional[str],
        release_mbid: Optional[str],
        recording_mbid: Optional[str],
    ) -> Tuple[str, Optional[str]]:
        custom_url = self._match_custom_art(artist, album)
        key = f"{artist.lower()}|{track.lower()}|{(album or '').lower()}|{release_mbid or ''}"
        cached = self.cache.get(key)
        if isinstance(cached, dict):
            return (custom_url or cached.get("art") or FALLBACK_ART_URL), cached.get("song_link")

        art_url: Optional[str] = custom_url
        art_source: Optional[str] = "custom_art" if custom_url else None
        song_link: Optional[str] = None

        # 1. Cover Art Archive via release_mbid
        if not art_url and release_mbid:
            caa_url = f"{CAA_BASE}/release/{release_mbid}/front-500"
            if url_exists(caa_url):
                art_url = caa_url
                art_source = "CAA release_mbid"

        # 2. ListenBrainz /1/metadata/recording/?inc=release -> caa_release_mbid
        if not art_url and recording_mbid:
            caa_mbid = self._lookup_lb_caa_release(recording_mbid)
            if caa_mbid and caa_mbid != release_mbid:
                caa_url = f"{CAA_BASE}/release/{caa_mbid}/front-500"
                if url_exists(caa_url):
                    art_url = caa_url
                    art_source = "LB caa_release_mbid"

        # 3. iTunes Search API (gives 600x600 art + direct song.link/i/<trackId>)
        it_art, it_link = self._lookup_itunes(artist, track, album)
        if it_link:
            song_link = it_link
        if not art_url and it_art:
            art_url = it_art
            art_source = "iTunes"

        # 4. Deezer Search API (fallback for art and/or song.link/d/<trackId>)
        if not art_url or not song_link:
            dz_art, dz_link = self._lookup_deezer(artist, track, album)
            if not song_link and dz_link:
                song_link = dz_link
            if not art_url and dz_art:
                art_url = dz_art
                art_source = "Deezer"

        if art_source:
            log(f"Art hit [{art_source}]: {artist} - {track}" + (f" | {song_link}" if song_link else ""))
        else:
            log(f"Art miss (using fallback): {artist} - {track}" + (f" | {song_link}" if song_link else ""))

        self._store(key, art_url, song_link)
        return (art_url or FALLBACK_ART_URL), song_link

    def _lookup_lb_caa_release(self, recording_mbid: str) -> Optional[str]:
        url = (
            f"{LB_BASE}/1/metadata/recording/?"
            + urllib.parse.urlencode({"recording_mbids": recording_mbid, "inc": "release"})
        )
        headers = {"Authorization": f"Token {self.lb_token}"} if self.lb_token else None
        code, data = http_get_json(url, headers=headers)
        if not (200 <= code < 300) or not isinstance(data, dict):
            return None
        entry = data.get(recording_mbid)
        if isinstance(entry, dict):
            rel = entry.get("release")
            if isinstance(rel, dict):
                caa = rel.get("caa_release_mbid")
                if isinstance(caa, str) and caa:
                    return caa
        return None

    def _lookup_itunes(
        self, artist: str, track: str, album: Optional[str]
    ) -> Tuple[Optional[str], Optional[str]]:
        clean_track = clean_query_text(track)
        clean_album = clean_query_text(album) if album else ""
        artist_l = artist.lower()
        primary_artist = re.split(r"\s*(?:&|,|feat\.?|ft\.?|x)\s*", artist_l, maxsplit=1)[0].strip()

        # Search song first so we get an exact song.link/i/<trackId> URL; fall back to album
        queries: List[Tuple[str, str]] = [
            (f"{artist} {clean_track}", "song"),
        ]
        if primary_artist and primary_artist != artist_l:
            queries.append((f"{primary_artist} {clean_track}", "song"))
        if clean_album:
            queries.append((f"{artist} {clean_album}", "album"))
            if primary_artist and primary_artist != artist_l:
                queries.append((f"{primary_artist} {clean_album}", "album"))

        for term, entity in queries:
            url = f"{ITUNES_SEARCH}?{urllib.parse.urlencode({'term': term, 'entity': entity, 'limit': 5})}"
            code, data = http_get_json(url, timeout=6.0)
            if not (200 <= code < 300) or not isinstance(data, dict):
                continue
            results = data.get("results") or []
            for item in results:
                art = item.get("artworkUrl100")
                res_artist = (item.get("artistName") or "").lower()
                res_album = (item.get("collectionName") or "").lower()
                res_track = (item.get("trackName") or "").lower()

                artist_ok = (
                    artist_l in res_artist
                    or res_artist in artist_l
                    or (primary_artist and primary_artist in res_artist)
                )
                if not artist_ok:
                    continue
                if entity == "song":
                    if (
                        clean_track.lower() in res_track
                        or res_track in clean_track.lower()
                        or (clean_album and clean_album.lower() in res_album)
                    ):
                        art_hi = art.replace("100x100bb", "600x600bb") if art else None
                        tid = item.get("trackId")
                        link = f"https://song.link/i/{tid}" if tid else None
                        if art_hi or link:
                            return art_hi, link
                elif entity == "album" and clean_album:
                    if clean_album.lower() in res_album or res_album in clean_album.lower():
                        art_hi = art.replace("100x100bb", "600x600bb") if art else None
                        cid = item.get("collectionId")
                        link = f"https://album.link/i/{cid}" if cid else None
                        if art_hi or link:
                            return art_hi, link
        return None, None

    def _lookup_deezer(
        self, artist: str, track: str, album: Optional[str]
    ) -> Tuple[Optional[str], Optional[str]]:
        clean_track = clean_query_text(track)
        clean_album = clean_query_text(album) if album else ""
        artist_l = artist.lower()
        primary_artist = re.split(r"\s*(?:&|,|feat\.?|ft\.?|x)\s*", artist_l, maxsplit=1)[0].strip()

        q = f'artist:"{primary_artist or artist}" track:"{clean_track}"'
        url = f"{DEEZER_SEARCH}?{urllib.parse.urlencode({'q': q, 'limit': 5})}"
        code, data = http_get_json(url, timeout=6.0)
        if not (200 <= code < 300) or not isinstance(data, dict):
            return None, None
        items = data.get("data") or []
        best = None
        if clean_album:
            for item in items:
                res_alb = ((item.get("album") or {}).get("title") or "").lower()
                if clean_album.lower() in res_alb or res_alb in clean_album.lower():
                    best = item
                    break
        if best is None and items:
            best = items[0]
        if not best:
            return None, None
        alb = best.get("album") or {}
        cover = alb.get("cover_big") or alb.get("cover_medium")
        tid = best.get("id")
        link = f"https://song.link/d/{tid}" if tid else None
        return cover, link


class DiscordIPC:
    """Zero-dependency Discord local Unix socket IPC client."""

    def __init__(self, client_id: str) -> None:
        self.client_id = client_id
        self.sock: Optional[socket.socket] = None

    def _candidate_sockets(self) -> List[str]:
        uid = os.getuid()
        bases: List[str] = []
        for env in ("XDG_RUNTIME_DIR", "TMPDIR", "TMP", "TEMP"):
            val = os.environ.get(env)
            if val and val not in bases:
                bases.append(val)
        default_run = f"/run/user/{uid}"
        if default_run not in bases:
            bases.append(default_run)
        if "/tmp" not in bases:
            bases.append("/tmp")

        paths: List[str] = []
        for base in bases:
            for sub in ("", "app/com.discordapp.Discord", "snap.discord", ".flatpak/com.discordapp.Discord/xdg-run"):
                for i in range(10):
                    p = os.path.join(base, sub, f"discord-ipc-{i}") if sub else os.path.join(base, f"discord-ipc-{i}")
                    if p not in paths:
                        paths.append(p)
        return paths

    def _send(self, opcode: int, payload: Dict[str, Any]) -> None:
        assert self.sock is not None
        raw = json.dumps(payload).encode("utf-8")
        header = struct.pack("<II", opcode, len(raw))
        self.sock.sendall(header + raw)

    def _recv(self) -> Tuple[int, Dict[str, Any]]:
        assert self.sock is not None
        header = self._recv_exact(8)
        opcode, length = struct.unpack("<II", header)
        body = self._recv_exact(length)
        return opcode, json.loads(body.decode("utf-8", errors="replace"))

    def _recv_exact(self, n: int) -> bytes:
        assert self.sock is not None
        chunks = bytearray()
        while len(chunks) < n:
            part = self.sock.recv(n - len(chunks))
            if not part:
                raise ConnectionError("Discord IPC socket closed")
            chunks.extend(part)
        return bytes(chunks)

    def connect(self) -> bool:
        if self.sock is not None:
            return True
        for path in self._candidate_sockets():
            if not os.path.exists(path):
                continue
            try:
                s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
                s.settimeout(5.0)
                s.connect(path)
                self.sock = s
                self._send(0, {"v": 1, "client_id": self.client_id})
                _op, resp = self._recv()
                if resp.get("evt") == "READY":
                    log(f"Connected to Discord IPC at {path}")
                    return True
                self.close()
            except Exception:
                self.close()
        return False

    def close(self) -> None:
        if self.sock is not None:
            try:
                self.sock.close()
            except Exception:
                pass
            self.sock = None

    def set_activity(self, activity: Optional[Dict[str, Any]]) -> bool:
        if not self.connect():
            return False
        try:
            payload: Dict[str, Any] = {
                "cmd": "SET_ACTIVITY",
                "args": {"pid": os.getpid()},
                "nonce": str(uuid.uuid4()),
            }
            if activity is not None:
                payload["args"]["activity"] = activity
            self._send(1, payload)
            _op, resp = self._recv()
            if resp.get("evt") == "ERROR":
                log(f"Discord IPC error: {resp.get('data')}")
                return False
            return True
        except Exception as e:
            log(f"Discord IPC disconnected ({e}); will reconnect")
            self.close()
            return False


def fetch_playing_now(username: str, token: Optional[str] = None) -> Tuple[bool, Optional[Dict[str, Any]]]:
    """Returns (ok, track_metadata_or_None)."""
    url = f"{LB_BASE}/1/user/{urllib.parse.quote(username)}/playing-now"
    headers = {"Authorization": f"Token {token}"} if token else None
    code, data = http_get_json(url, headers=headers, timeout=10.0)
    if not (200 <= code < 300) or not isinstance(data, dict):
        return False, None
    listens = (data.get("payload") or {}).get("listens") or []
    if not listens:
        return True, None
    tm = listens[0].get("track_metadata")
    if not isinstance(tm, dict):
        return True, None
    return True, tm


def detect_default_config() -> Tuple[Optional[str], Optional[str]]:
    """Reuse username/token from ~/.config/live_scrobbler/config.json or ~/.config/listeningbox/config.json if present."""
    candidates = [
        Path.home() / ".config" / "live_scrobbler" / "config.json",
        Path.home() / ".config" / "listeningbox" / "config.json",
    ]
    for path in candidates:
        try:
            if not path.exists():
                continue
            cfg = json.loads(path.read_text(encoding="utf-8"))
            user = cfg.get("listenbrainz_username") or cfg.get("lb_username") or cfg.get("username")
            token = cfg.get("listenbrainz_token") or cfg.get("lb_token") or cfg.get("token")
            if user or token:
                return user, token
        except Exception:
            pass
    return None, None


def clip(text: str, limit: int = 128) -> str:
    text = text.strip()
    if len(text) < 2:
        text = text + " "
    return text[:limit]


def main() -> int:
    signal.signal(signal.SIGTERM, handle_signal)
    signal.signal(signal.SIGINT, handle_signal)

    cfg_user, cfg_token = detect_default_config()

    parser = argparse.ArgumentParser(description="ListeningBox ListenBrainz -> Discord Rich Presence Bridge")
    parser.add_argument("--username", default=cfg_user or "HarperSeemsCool", help="ListenBrainz username")
    parser.add_argument("--token", default=cfg_token, help="Optional ListenBrainz token for authenticated metadata calls")
    parser.add_argument("--client-id", default=DEFAULT_CLIENT_ID, help="Discord Application ID")
    parser.add_argument("--interval", type=float, default=5.0, help="Poll interval in seconds (default: 5)")
    args = parser.parse_args()

    log(f"Starting ListeningBox Discord RPC bridge for ListenBrainz user '{args.username}'")
    resolver = ArtResolver(lb_token=args.token)
    ipc = DiscordIPC(client_id=args.client_id)

    current_key: Optional[str] = None
    current_start: Optional[int] = None
    last_activity: Optional[Dict[str, Any]] = None
    discord_was_connected = False

    while RUNNING:
        ok, tm = fetch_playing_now(args.username, args.token)
        if not ok:
            time.sleep(args.interval)
            continue

        if tm is None:
            if current_key is not None:
                log("Playback cleared on ListenBrainz -> clearing Discord presence")
                ipc.set_activity(None)
                current_key = None
                current_start = None
                last_activity = None
            time.sleep(args.interval)
            continue

        artist = (tm.get("artist_name") or "").strip()
        track = (tm.get("track_name") or "").strip()
        album = (tm.get("release_name") or "").strip()
        add = tm.get("additional_info") or {}
        release_mbid = add.get("release_mbid")
        recording_mbid = add.get("recording_mbid")
        duration_ms = add.get("duration_ms")

        if not artist or not track:
            time.sleep(args.interval)
            continue

        track_key = f"{artist}|{track}|{album}"
        reconnected = False

        if ipc.sock is None:
            if ipc.connect():
                reconnected = True
                discord_was_connected = True
            else:
                if discord_was_connected:
                    log("Waiting for Discord desktop client...")
                    discord_was_connected = False
                time.sleep(args.interval)
                continue

        if track_key != current_key or reconnected:
            if track_key != current_key:
                current_key = track_key
                current_start = int(time.time())
                art_url, song_link = resolver.resolve(artist, track, album or None, release_mbid, recording_mbid)

                assets: Dict[str, Any] = {"large_image": art_url}
                if album:
                    assets["large_text"] = clip(album)
                if song_link:
                    assets["large_url"] = song_link

                timestamps: Dict[str, int] = {"start": current_start}
                if isinstance(duration_ms, (int, float)) and duration_ms > 0:
                    timestamps["end"] = current_start + int(duration_ms / 1000)

                last_activity = {
                    "type": 2,  # Listening
                    "name": clip(f"{track} - {artist}"),
                    "status_display_type": 0,  # Show name ("Track - Artist") in member list preview & header
                    "details": clip(track),
                    "state": clip(artist),
                    "assets": assets,
                    "timestamps": timestamps,
                }
                if song_link:
                    last_activity["details_url"] = song_link
                log(f"Now Playing: {artist} - {track}" + (f" ({album})" if album else ""))

            if last_activity is not None:
                ipc.set_activity(last_activity)

        time.sleep(args.interval)

    if current_key is not None:
        ipc.set_activity(None)
    ipc.close()
    log("Stopped cleanly.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
