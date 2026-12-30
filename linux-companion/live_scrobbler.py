#!/usr/bin/env python3
"""
Live Last.fm scrobbler for Manjaro/Linux using SongRec + Last.fm + MusicBrainz.

Kid version: this is your tiny music robot. It listens with your mic, guesses
the song, tells Last.fm what's playing, and shows a little web page you can
open on your phone.

Big features:
- Song recognition from your mic with SongRec.
- Rich Last.fm now-playing metadata for album art.
- Now-playing grace window to smooth album track transitions.
- Scrobble timing that follows Last.fm's rule: half the song or 4 minutes,
  whichever comes first, and only for tracks over 30 seconds.
- In-memory cache + disk cache so metadata survives restarts.
- Tiny web UI on your computer and phone that updates live without reloading.
- Safe retry behavior for mic/recognition hiccups.
"""
import argparse
import array
import json
import os
import socket
import sqlite3
import subprocess
import sys
import threading
import time
import wave
from html import escape as html_escape
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Optional, Dict, Any, Tuple
from urllib.parse import urlparse, parse_qs

import pylast
import requests

CONFIG_DIR = os.path.expanduser("~/.config/live_scrobbler")
CONFIG_PATH = os.path.join(CONFIG_DIR, "config.json")
CACHE_PATH = os.path.join(CONFIG_DIR, "metadata_cache.json")
HISTORY_DB_PATH = os.path.join(CONFIG_DIR, "history.db")
TMP_WAV = "/tmp/live_snippet.wav"
DEFAULT_DURATION = 180
CACHE_TTL = 60 * 60 * 24 * 14
NOW_PLAYING_GRACE = 20
MAX_HOLD_SECONDS = 180
SILENCE_THRESHOLD = 300.0
MAX_RECORD_FAILURES = 5
QUEUE_PATH = os.path.join(CONFIG_DIR, "pending_scrobbles.json")
QUEUE_MAX_AGE = 60 * 60 * 12
NET_CHECK_SECONDS = 10
NET_FAIL_THRESHOLD = 2
SCROBBLE_RETRIES = 5
SCROBBLE_RETRY_WAIT = 60
MB_HEADERS = {"User-Agent": "LiveScrobbler/5.0 (personal use script)"}
LB_SUBMIT_URL = "https://api.listenbrainz.org/1/submit-listens"
LB_DELETE_NOW_PLAYING_URL = "https://api.listenbrainz.org/1/playing-now/delete"
LB_VALIDATE_TOKEN_URL = "https://api.listenbrainz.org/1/validate-token"
LB_PLAYING_NOW_URL_TMPL = "https://api.listenbrainz.org/1/user/{username}/playing-now"
LB_CLIENT_NAME = "LiveScrobbler"
LB_CLIENT_VERSION = "5.2"
LB_DEFAULT_USER_AGENT = f"{LB_CLIENT_NAME}/{LB_CLIENT_VERSION} ( https://listenbrainz.org )"
YIELD_CLIENTS = {"listeningbox"}

ONLINE = threading.Event()
ONLINE.set()
RESTART_REQUESTED = threading.Event()
PAUSED_BY_USER = threading.Event()
QUEUE_LOCK = threading.Lock()
PENDING_SCROBBLES = []

METADATA_CACHE: Dict[Tuple[str, str], Tuple[float, Dict[str, Any]]] = {}
STATE_LOCK = threading.Lock()
_mb_lock = threading.Lock()
_last_mb_request = 0.0

STATE: Dict[str, Any] = {
    "running_since": int(time.time()),
    "phase_started_at": int(time.time()),
    "last_cycle": None,
    "last_error": None,
    "last_match": None,
    "last_now_playing": None,
    "last_scrobble": None,
    "status": "starting",
    "device": None,
    "interval": None,
    "record_seconds": None,
    "grace_seconds": None,
    "keepalive_seconds": None,
    "max_hold_seconds": None,
    "silence_threshold": None,
    "web_port": None,
    "host_ip": None,
    "cache_entries": 0,
    "scan_cycle_seconds": None,
    "phase": "booting",
    "paused": False,
    "yielded_track": None,
}


def set_state(**kwargs):
    with STATE_LOCK:
        STATE.update(kwargs)


def get_state() -> Dict[str, Any]:
    with STATE_LOCK:
        return dict(STATE)


def ensure_config_dir():
    os.makedirs(CONFIG_DIR, exist_ok=True)


def load_config() -> Dict[str, str]:
    with open(CONFIG_PATH, "r", encoding="utf-8") as f:
        return json.load(f)


def get_network(cfg: Dict[str, str]) -> pylast.LastFMNetwork:
    return pylast.LastFMNetwork(
        api_key=cfg["api_key"],
        api_secret=cfg["api_secret"],
        username=cfg["username"],
        password_hash=pylast.md5(cfg["password"]),
    )


def safe_int(value) -> Optional[int]:
    try:
        if value is None or value == "":
            return None
        return int(value)
    except Exception:
        return None


def normalize(text: Optional[str]) -> str:
    return (text or "").strip()


def cache_key(artist: str, title: str) -> Tuple[str, str]:
    return (normalize(artist).lower(), normalize(title).lower())


def load_disk_cache():
    ensure_config_dir()
    if not os.path.exists(CACHE_PATH):
        return
    try:
        with open(CACHE_PATH, "r", encoding="utf-8") as f:
            raw = json.load(f)
        now = time.time()
        for item in raw:
            artist = item.get("artist")
            title = item.get("title")
            expires_at = item.get("expires_at")
            value = item.get("value")
            if not artist or not title or not expires_at or not isinstance(value, dict):
                continue
            if expires_at > now:
                METADATA_CACHE[cache_key(artist, title)] = (expires_at, value)
    except Exception:
        pass
    set_state(cache_entries=len(METADATA_CACHE))


def save_disk_cache():
    ensure_config_dir()
    rows = []
    for (artist, title), (expires_at, value) in METADATA_CACHE.items():
        rows.append({
            "artist": artist,
            "title": title,
            "expires_at": expires_at,
            "value": value,
        })
    try:
        with open(CACHE_PATH, "w", encoding="utf-8") as f:
            json.dump(rows, f, ensure_ascii=False, indent=2)
    except Exception:
        pass
    set_state(cache_entries=len(METADATA_CACHE))


def cache_get(artist: str, title: str) -> Optional[Dict[str, Any]]:
    key = cache_key(artist, title)
    item = METADATA_CACHE.get(key)
    if not item:
        return None
    expires_at, value = item
    if time.time() >= expires_at:
        METADATA_CACHE.pop(key, None)
        return None
    return dict(value)


def cache_set(artist: str, title: str, value: Dict[str, Any], ttl: int = CACHE_TTL):
    METADATA_CACHE[cache_key(artist, title)] = (time.time() + ttl, dict(value))
    set_state(cache_entries=len(METADATA_CACHE))
    save_disk_cache()


def prune_cache(max_items: int = 800):
    if len(METADATA_CACHE) <= max_items:
        return
    now = time.time()
    expired = [k for k, (exp, _) in METADATA_CACHE.items() if exp <= now]
    for k in expired:
        METADATA_CACHE.pop(k, None)
    if len(METADATA_CACHE) <= max_items:
        save_disk_cache()
        return
    oldest = sorted(METADATA_CACHE.items(), key=lambda item: item[1][0])
    for k, _ in oldest[: len(METADATA_CACHE) - max_items]:
        METADATA_CACHE.pop(k, None)
    save_disk_cache()


def throttle_musicbrainz():
    global _last_mb_request
    with _mb_lock:
        now = time.time()
        wait = 1.05 - (now - _last_mb_request)
        if wait > 0:
            time.sleep(wait)
        _last_mb_request = time.time()


def ensure_history_db():
    ensure_config_dir()
    conn = sqlite3.connect(HISTORY_DB_PATH)
    try:
        conn.execute(
            """
            CREATE TABLE IF NOT EXISTS scrobbles (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                artist TEXT NOT NULL,
                title TEXT NOT NULL,
                album TEXT,
                art_url TEXT,
                duration INTEGER,
                scrobbled_at INTEGER NOT NULL
            )
            """
        )
        conn.execute("CREATE INDEX IF NOT EXISTS idx_scrobbles_at ON scrobbles(scrobbled_at)")
        conn.commit()
    finally:
        conn.close()


def log_scrobble(meta: Dict[str, Any], scrobbled_at: int):
    try:
        conn = sqlite3.connect(HISTORY_DB_PATH)
        try:
            conn.execute(
                "INSERT INTO scrobbles (artist, title, album, art_url, duration, scrobbled_at) VALUES (?, ?, ?, ?, ?, ?)",
                (
                    meta.get("artist"),
                    meta.get("title"),
                    meta.get("album"),
                    meta.get("art_url"),
                    meta.get("duration"),
                    scrobbled_at,
                ),
            )
            conn.commit()
        finally:
            conn.close()
    except Exception as e:
        print(f"Failed to log scrobble to local history: {e}")


def fetch_recent_scrobbles(limit: int = 50):
    try:
        conn = sqlite3.connect(HISTORY_DB_PATH)
        conn.row_factory = sqlite3.Row
        try:
            rows = conn.execute(
                "SELECT artist, title, album, art_url, duration, scrobbled_at "
                "FROM scrobbles ORDER BY scrobbled_at DESC LIMIT ?",
                (limit,),
            ).fetchall()
            return [dict(r) for r in rows]
        finally:
            conn.close()
    except Exception as e:
        print(f"Failed to read local history: {e}")
        return []


def count_scrobbles() -> int:
    try:
        conn = sqlite3.connect(HISTORY_DB_PATH)
        try:
            (n,) = conn.execute("SELECT COUNT(*) FROM scrobbles").fetchone()
            return n
        finally:
            conn.close()
    except Exception:
        return 0


def snippet_rms(path: str) -> float:
    """
    Root-mean-square amplitude of a 16-bit PCM wav, used to skip recognition
    on near-silence. Returns -1 if the file can't be read cleanly, which
    callers should treat as "not silence" (never skip on an unknown read).
    """
    try:
        with wave.open(path, "rb") as wf:
            if wf.getsampwidth() != 2:
                return -1.0
            raw = wf.readframes(wf.getnframes())
        if not raw:
            return -1.0
        samples = array.array("h")
        samples.frombytes(raw)
        if not samples:
            return -1.0
        total = sum(s * s for s in samples)
        return (total / len(samples)) ** 0.5
    except Exception:
        return -1.0


def get_host_ip() -> str:
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    try:
        s.connect(("8.8.8.8", 80))
        return s.getsockname()[0]
    except Exception:
        return "127.0.0.1"
    finally:
        s.close()


def record_snippet(device: str, seconds: int) -> bool:
    try:
        subprocess.run(
            ["arecord", "-D", device, "-f", "cd", "-d", str(seconds), TMP_WAV],
            check=True,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            timeout=seconds + 10,
        )
        return True
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as e:
        msg = f"Recording failed this cycle ({e.__class__.__name__}), skipping..."
        print(msg)
        set_state(last_error=msg, status="recording error", phase="error", phase_started_at=int(time.time()))
        return False


def parse_songrec_track(track: Dict[str, Any]) -> Dict[str, Any]:
    out = {
        "artist": normalize(track.get("subtitle")),
        "title": normalize(track.get("title")),
        "album": None,
        "album_artist": None,
        "track_number": None,
        "duration": None,
        "isrc": None,
        "mbid": None,
    }
    sections = track.get("sections", []) or []
    for section in sections:
        for meta in section.get("metadata", []) or []:
            key = normalize(meta.get("title")).lower()
            text = normalize(meta.get("text"))
            if not text:
                continue
            if key == "album" and not out["album"]:
                out["album"] = text
            elif key == "album artist" and not out["album_artist"]:
                out["album_artist"] = text
            elif key == "track" and not out["track_number"]:
                out["track_number"] = safe_int(text)
            elif key == "duration" and not out["duration"]:
                out["duration"] = safe_int(text)
            elif key == "isrc" and not out["isrc"]:
                out["isrc"] = text
    return out


def record_and_recognize(device: str, record_seconds: int = 10, silence_threshold: float = 0) -> Tuple[Optional[Dict[str, Any]], str]:
    """
    Returns (track_or_None, reason). reason is one of:
      "ok"            - recognized a track
      "no_match"      - recorded fine, SongRec ran fine, but found nothing
      "silence"       - recorded fine, but it was near-silent; recognition skipped
      "record_fail"   - arecord itself failed (possible mic/device problem)
      "songrec_fail"  - SongRec itself timed out/errored (not "no song found")
    """
    if not record_snippet(device, record_seconds):
        return None, "record_fail"
    if silence_threshold > 0:
        rms = snippet_rms(TMP_WAV)
        if rms >= 0 and rms < silence_threshold:
            return None, "silence"
    try:
        result = subprocess.run(
            ["songrec", "audio-file-to-recognized-song", TMP_WAV],
            capture_output=True,
            text=True,
            timeout=20,
        )
    except subprocess.TimeoutExpired:
        msg = "SongRec timed out this cycle, skipping..."
        print(msg)
        set_state(last_error=msg, status="songrec timeout", phase="error", phase_started_at=int(time.time()))
        return None, "songrec_fail"
    if result.returncode != 0:
        msg = f"SongRec exited with an error this cycle (code {result.returncode}), skipping..."
        print(msg)
        set_state(last_error=msg, status="songrec error", phase="error", phase_started_at=int(time.time()))
        return None, "songrec_fail"
    if not result.stdout.strip():
        return None, "no_match"
    try:
        data = json.loads(result.stdout)
    except json.JSONDecodeError:
        return None, "no_match"
    track = data.get("track", {}) or {}
    parsed = parse_songrec_track(track)
    if parsed["artist"] and parsed["title"]:
        return parsed, "ok"
    return None, "no_match"


def musicbrainz_lookup(artist: str, title: str) -> Dict[str, Any]:
    try:
        throttle_musicbrainz()
        query = f'artist:"{artist}" AND recording:"{title}"'
        resp = requests.get(
            "https://musicbrainz.org/ws/2/recording/",
            params={
                "query": query,
                "fmt": "json",
                "limit": 1,
                "inc": "releases+artist-credits+isrcs",
            },
            headers=MB_HEADERS,
            timeout=8,
        )
        resp.raise_for_status()
        data = resp.json()
        recordings = data.get("recordings", []) or []
        if not recordings:
            return {}
        rec = recordings[0]
        release = (rec.get("releases") or [{}])[0] or {}
        artist_credits = release.get("artist-credit") or rec.get("artist-credit") or []
        album_artist = None
        if artist_credits:
            names = [c.get("name") for c in artist_credits if isinstance(c, dict) and c.get("name")]
            album_artist = ", ".join(names) if names else None
        return {
            "mbid": rec.get("id"),
            "duration": safe_int(rec.get("length")) // 1000 if safe_int(rec.get("length")) else None,
            "album": normalize(release.get("title")) or None,
            "album_artist": normalize(album_artist) or None,
            "track_number": None,
        }
    except Exception:
        return {}


def lastfm_track_lookup(network: pylast.LastFMNetwork, artist: str, title: str) -> Dict[str, Any]:
    out = {}
    try:
        track = network.get_track(artist, title)
        dur_ms = track.get_duration()
        if dur_ms:
            out["duration"] = int(dur_ms) // 1000
    except Exception:
        pass
    return out


def lastfm_art_lookup(network: pylast.LastFMNetwork, artist: str, title: str, album: Optional[str]) -> Optional[str]:
    if album:
        try:
            alb = network.get_album(artist, album)
            get_cover = getattr(alb, "get_cover_image", None)
            if get_cover:
                url = get_cover()
                if url:
                    return url
        except Exception:
            pass
    try:
        track = network.get_track(artist, title)
        get_cover = getattr(track, "get_cover_image", None)
        if get_cover:
            url = get_cover()
            if url:
                return url
    except Exception:
        pass
    return None


def enrich_metadata(network: pylast.LastFMNetwork, raw: Dict[str, Any]) -> Dict[str, Any]:
    artist = raw["artist"]
    title = raw["title"]
    cached = cache_get(artist, title)
    if cached:
        meta = dict(raw)
        for key in ["album", "album_artist", "track_number", "duration", "mbid", "art_url"]:
            if not meta.get(key) and cached.get(key):
                meta[key] = cached[key]
        if not meta.get("duration"):
            meta["duration"] = DEFAULT_DURATION
        if not meta.get("art_url"):
            # Art wasn't found last time this was cached (or wasn't looked up
            # yet). Don't let that lock in for the whole cache TTL - the art
            # lookup is cheap, so just retry it and persist it if it works now.
            art_url = lastfm_art_lookup(network, artist, title, meta.get("album"))
            if art_url:
                meta["art_url"] = art_url
                merged = dict(cached)
                merged["art_url"] = art_url
                cache_set(artist, title, merged)
        return meta
    meta = dict(raw)
    mb = musicbrainz_lookup(artist, title)
    for key in ["album", "album_artist", "track_number", "duration", "mbid"]:
        if not meta.get(key) and mb.get(key):
            meta[key] = mb[key]
    lf = lastfm_track_lookup(network, artist, title)
    if not meta.get("duration") and lf.get("duration"):
        meta["duration"] = lf["duration"]
    if not meta.get("duration"):
        meta["duration"] = DEFAULT_DURATION
    meta["art_url"] = lastfm_art_lookup(network, artist, title, meta.get("album"))
    cache_set(
        artist,
        title,
        {
            "album": meta.get("album"),
            "album_artist": meta.get("album_artist"),
            "track_number": meta.get("track_number"),
            "duration": meta.get("duration"),
            "mbid": meta.get("mbid"),
            "art_url": meta.get("art_url"),
        },
    )
    prune_cache()
    return meta


def keepalive_seconds(args) -> int:
    """
    How long to tell Last.fm the track will keep playing for, purely to stop
    its now-playing indicator from expiring before our next check-in. This is
    intentionally NOT tied to the track's real/metadata duration - that value
    is often a little off from actual playback (different masters, radio
    edits, streaming padding), and relying on it is what let the indicator
    expire mid-song even while we kept correctly recognizing the same track.
    The scrobble threshold logic elsewhere still uses the real duration.
    """
    return args.interval + args.record_seconds + args.grace_seconds


def now_playing_kwargs(meta: Dict[str, Any], duration_seconds: int) -> Dict[str, Any]:
    kwargs = {
        "artist": meta["artist"],
        "title": meta["title"],
        "duration": duration_seconds,
    }
    if meta.get("album"):
        kwargs["album"] = meta["album"]
    if meta.get("album_artist"):
        kwargs["album_artist"] = meta["album_artist"]
    if meta.get("track_number"):
        kwargs["track_number"] = str(meta["track_number"])
    if meta.get("mbid"):
        kwargs["mbid"] = meta["mbid"]
    return kwargs


def get_listenbrainz_config(cfg: Dict[str, Any]) -> Optional[Dict[str, str]]:
    token = normalize(cfg.get("listenbrainz_token"))
    if not token:
        return None
    user_agent = normalize(cfg.get("listenbrainz_user_agent")) or LB_DEFAULT_USER_AGENT
    username = normalize(cfg.get("listenbrainz_username"))
    if not username:
        try:
            resp = requests.get(
                LB_VALIDATE_TOKEN_URL,
                headers={"Authorization": f"Token {token}", "User-Agent": user_agent},
                timeout=8,
            )
            if resp.status_code == 200:
                data = resp.json()
                if data.get("valid") and data.get("user_name"):
                    username = normalize(data["user_name"])
        except Exception as e:
            print(f"ListenBrainz username lookup failed (yield check will retry later): {e}")
    return {"token": token, "user_agent": user_agent, "username": username}


def _lb_headers(lb_cfg: Dict[str, str]) -> Dict[str, str]:
    return {
        "Authorization": f"Token {lb_cfg['token']}",
        "User-Agent": lb_cfg["user_agent"],
        "Content-Type": "application/json",
    }


def check_listeningbox_active(lb_cfg: Optional[Dict[str, str]]) -> Optional[str]:
    """
    Checks ListenBrainz's live `playing-now` endpoint. If ListeningBox (iOS) is
    currently owning `playing_now`, returns `"Artist - Track"` so LiveScrobbler
    can yield without touching the mic, overwriting status, or double-scrobbling.
    """
    if not lb_cfg:
        return None
    username = normalize(lb_cfg.get("username"))
    if not username:
        return None
    try:
        url = LB_PLAYING_NOW_URL_TMPL.format(username=username)
        resp = requests.get(url, headers=_lb_headers(lb_cfg), timeout=5)
        if resp.status_code != 200:
            return None
        payload = (resp.json() or {}).get("payload") or {}
        listens = payload.get("listens") or []
        if not listens:
            return None
        tm = listens[0].get("track_metadata") or {}
        info = tm.get("additional_info") or {}
        client = normalize(info.get("submission_client")).lower()
        if client in YIELD_CLIENTS:
            artist = normalize(tm.get("artist_name")) or "?"
            track = normalize(tm.get("track_name")) or "?"
            return f"{artist} - {track}"
    except Exception:
        return None
    return None


def update_listenbrainz_now_playing(lb_cfg: Optional[Dict[str, str]], meta: Dict[str, Any]) -> None:
    if not lb_cfg:
        return
    if check_listeningbox_active(lb_cfg):
        return
    additional_info: Dict[str, Any] = {
        "submission_client": LB_CLIENT_NAME,
        "submission_client_version": LB_CLIENT_VERSION,
    }
    if meta.get("mbid"):
        additional_info["recording_mbid"] = meta["mbid"]
    duration = safe_int(meta.get("duration"))
    if duration and duration > 0:
        additional_info["duration"] = duration
    track_metadata: Dict[str, Any] = {
        "artist_name": meta["artist"],
        "track_name": meta["title"],
        "additional_info": additional_info,
    }
    if meta.get("album"):
        track_metadata["release_name"] = meta["album"]
    payload = {
        "listen_type": "playing_now",
        "payload": [{"track_metadata": track_metadata}],
    }
    try:
        resp = requests.post(
            LB_SUBMIT_URL,
            headers=_lb_headers(lb_cfg),
            json=payload,
            timeout=8,
        )
        if resp.status_code >= 400:
            print(f"ListenBrainz playing_now failed ({resp.status_code}): {resp.text[:200]}")
    except Exception as e:
        print(f"ListenBrainz playing_now failed: {e}")


def clear_listenbrainz_now_playing(lb_cfg: Optional[Dict[str, str]]) -> None:
    if not lb_cfg:
        return
    if check_listeningbox_active(lb_cfg):
        return
    try:
        resp = requests.post(
            LB_DELETE_NOW_PLAYING_URL,
            headers=_lb_headers(lb_cfg),
            json={"submission_client": LB_CLIENT_NAME},
            timeout=8,
        )
        if resp.status_code not in (200, 404):
            print(f"ListenBrainz playing_now delete failed ({resp.status_code}): {resp.text[:200]}")
    except Exception as e:
        print(f"ListenBrainz playing_now delete failed: {e}")


def should_scrobble(meta: Dict[str, Any]) -> bool:
    duration = safe_int(meta.get("duration")) or 0
    return duration > 30


def scrobble_delay_seconds(meta: Dict[str, Any]) -> int:
    duration = safe_int(meta.get("duration")) or DEFAULT_DURATION
    return min(max(duration // 2, 1), 240)


def _save_queue_locked():
    tmp = QUEUE_PATH + ".tmp"
    try:
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(PENDING_SCROBBLES, f)
        os.replace(tmp, QUEUE_PATH)
    except Exception as e:
        print(f"Failed to save pending scrobble queue: {e}")


def queue_add(entry: Dict[str, Any]):
    with QUEUE_LOCK:
        PENDING_SCROBBLES.append(entry)
        _save_queue_locked()


def queue_remove(entry: Dict[str, Any]):
    with QUEUE_LOCK:
        if entry in PENDING_SCROBBLES:
            PENDING_SCROBBLES.remove(entry)
        _save_queue_locked()


def load_queue() -> list:
    """Load scrobbles that were still waiting (or failed) when we last stopped."""
    try:
        with open(QUEUE_PATH, "r", encoding="utf-8") as f:
            data = json.load(f)
    except Exception:
        return []
    now = time.time()
    fresh = [
        e for e in data
        if isinstance(e, dict) and e.get("meta") and now - e.get("due_at", 0) < QUEUE_MAX_AGE
    ]
    with QUEUE_LOCK:
        PENDING_SCROBBLES[:] = fresh
        _save_queue_locked()
    return list(fresh)


def check_online(timeout: float = 3.0) -> bool:
    try:
        with socket.create_connection(("ws.audioscrobbler.com", 443), timeout=timeout):
            return True
    except OSError:
        return False


def net_monitor(check_seconds: int):
    """Watches connectivity. When it drops and then comes back, asks the main loop to restart."""
    fails = 0
    offline_since = None
    while True:
        if check_online():
            fails = 0
            if offline_since is not None:
                dur = int(time.time() - offline_since)
                print(f"Wifi/internet is back after {dur}s - requesting restart.")
                set_state(status="network restored - restarting", last_error=None)
                offline_since = None
                ONLINE.set()
                RESTART_REQUESTED.set()
        else:
            fails += 1
            if fails >= NET_FAIL_THRESHOLD and offline_since is None:
                offline_since = time.time() - (fails - 1) * check_seconds
                ONLINE.clear()
                print("Wifi/internet appears to be down. Waiting for it to come back...")
                set_state(status="offline - waiting for wifi", phase="offline", phase_started_at=int(time.time()))
        time.sleep(check_seconds)


def restart_self():
    """Re-launch this same process in place (same PID, so systemd never sees a crash/restart)."""
    print("Restarting process now.")
    try:
        sys.stdout.flush()
        sys.stderr.flush()
    except Exception:
        pass
    time.sleep(1)
    try:
        os.execv(sys.executable, [sys.executable] + sys.argv)
    except Exception as e:
        print(f"In-place restart failed ({e}); exiting so systemd restarts us.")
        sys.exit(1)


def delayed_scrobble(
    network: pylast.LastFMNetwork,
    meta: Dict[str, Any],
    start_ts: int,
    due_at: Optional[int] = None,
    entry: Optional[Dict[str, Any]] = None,
):
    if not should_scrobble(meta):
        print(f"Skipping scrobble for short track: {meta['artist']} - {meta['title']}")
        return
    delay = scrobble_delay_seconds(meta)
    if due_at is None:
        due_at = int(time.time()) + delay
    if entry is None:
        entry = {"meta": meta, "start_ts": start_ts, "due_at": due_at}
        queue_add(entry)
    wait = due_at - time.time()
    if wait > 0:
        time.sleep(wait)
    kwargs = {
        "artist": meta["artist"],
        "title": meta["title"],
        "timestamp": start_ts,
    }
    if meta.get("album"):
        kwargs["album"] = meta["album"]
    if meta.get("album_artist"):
        kwargs["album_artist"] = meta["album_artist"]
    if meta.get("track_number"):
        kwargs["track_number"] = str(meta["track_number"])
    if meta.get("duration"):
        kwargs["duration"] = str(meta["duration"])
    if meta.get("mbid"):
        kwargs["mbid"] = meta["mbid"]
    for attempt in range(1, SCROBBLE_RETRIES + 1):
        try:
            network.scrobble(**kwargs)
            msg = f"Scrobbled after {delay}s: {meta['artist']} - {meta['title']}"
            print(msg)
            queue_remove(entry)
            log_scrobble(meta, start_ts)
            set_state(last_scrobble={
                "artist": meta["artist"],
                "title": meta["title"],
                "album": meta.get("album"),
                "art_url": meta.get("art_url"),
                "at": int(time.time()),
                "delay": delay,
            })
            return
        except Exception as e:
            msg = f"Scrobble failed (attempt {attempt}/{SCROBBLE_RETRIES}, will retry): {e}"
            print(msg)
            set_state(last_error=msg)
            if attempt < SCROBBLE_RETRIES:
                time.sleep(SCROBBLE_RETRY_WAIT)
    # Still failed - it stays in the saved queue and gets retried on the next start/restart.


def fingerprint(meta: Dict[str, Any]) -> Tuple[str, str]:
    # Deliberately artist+title ONLY, not album. SongRec/Shazam's own album
    # attribution for a track isn't stable between recognitions of the exact
    # same audio (e.g. matches a "Greatest Hits" compilation one time and the
    # original studio album the next) - including it here would make two
    # consecutive recognitions of the identical song look like different
    # songs, breaking both same-song detection and the confirm-count logic.
    return (
        normalize(meta.get("artist")).lower(),
        normalize(meta.get("title")).lower(),
    )


PHASE_MAP = {
    "waiting": {"label": "Waiting to scan", "hint": "The robot is resting until the next listen window.", "kind": "idle"},
    "recording": {"label": "Scanning for song", "hint": "Recording room audio now.", "kind": "active"},
    "matching": {"label": "Checking the song", "hint": "Asking SongRec what the audio might be.", "kind": "active"},
    "metadata": {"label": "Filling in details", "hint": "Looking up album, duration, and IDs.", "kind": "active"},
    "sending": {"label": "Sending to Last.fm", "hint": "Updating now playing and preparing the scrobble.", "kind": "active"},
    "same-song": {"label": "Same song still playing", "hint": "No change needed yet.", "kind": "ok"},
    "no-match": {"label": "No song found this round", "hint": "The robot will try again soon.", "kind": "warn"},
    "silence": {"label": "Quiet room", "hint": "Near-silence detected, skipped recognition this round to save effort.", "kind": "idle"},
    "confirming": {"label": "Confirming possible new track", "hint": "Heard something different once - waiting for a second match before switching, so a stray TikTok or ad doesn't get scrobbled.", "kind": "warn"},
    "offline": {"label": "Wifi is out", "hint": "No connection to Last.fm. The robot restarts itself the moment it's back.", "kind": "warn"},
    "holding": {"label": "Holding last song", "hint": "No confident new match yet, so the last song is being kept live to avoid a gap.", "kind": "ok"},
    "yielded": {"label": "Yielded to ListeningBox", "hint": "Your iPhone (ListeningBox) is currently live on ListenBrainz, so the room mic is standing by.", "kind": "ok"},
    "paused": {"label": "Mic paused", "hint": "Room mic scrobbling is paused from the dashboard.", "kind": "idle"},
    "error": {"label": "Something needs attention", "hint": "There was a hiccup.", "kind": "bad"},
    "booting": {"label": "Starting up", "hint": "Getting the robot ready.", "kind": "idle"},
}

PHASE_TOTAL_KEYS = {
    "waiting": "interval",
    "recording": "record_seconds",
    "matching": 20,
    "metadata": 8,
    "sending": 4,
    "same-song": "interval",
    "no-match": "interval",
    "silence": "interval",
    "confirming": "interval",
    "offline": "interval",
    "holding": "interval",
    "yielded": "interval",
    "paused": "interval",
    "error": "interval",
    "booting": 5,
}


def hold_or_release(
    network: pylast.LastFMNetwork,
    args,
    last_meta: Optional[Dict[str, Any]],
    last_confirmed_at: Optional[float],
    label: str,
    phase: str,
    clear_error: bool = True,
    lb_cfg: Optional[Dict[str, str]] = None,
) -> Tuple[Optional[Dict[str, Any]], bool]:
    """
    Re-ping now-playing for the last CONFIRMED track to bridge any kind of gap
    (no match, silence, a pending/unconfirmed candidate track, or a recording/
    SongRec hiccup), up to --max-hold-seconds since it was last actually
    confirmed.

    Returns (last_meta, released):
      last_meta - the possibly-cleared meta (None once the hold ceiling is reached)
      released  - True only when a held track's ceiling was JUST reached this
                  call (as opposed to there being nothing to hold at all). The
                  caller should treat this as "that song session is over" and
                  reset its own last_fp too, so if the same song resumes later
                  it's treated as a fresh play (and gets scrobbled again)
                  rather than silently merged into the expired one.

    clear_error=False preserves whatever error message is already in state
    (e.g. a mic failure) instead of silently wiping it.
    """
    hold_elapsed = (time.time() - last_confirmed_at) if last_confirmed_at is not None else None
    if last_meta is not None and hold_elapsed is not None and hold_elapsed <= args.max_hold_seconds:
        try:
            network.update_now_playing(**now_playing_kwargs(last_meta, keepalive_seconds(args)))
            print(f"Holding now-playing through gap ({int(hold_elapsed)}s/{args.max_hold_seconds}s) [{label}]: {last_meta['artist']} - {last_meta['title']}")
            extra = {"last_error": None} if clear_error else {}
            set_state(
                status=f"{label} (holding last song)",
                phase="holding",
                phase_started_at=int(time.time()),
                **extra,
            )
        except Exception as e:
            msg = f"update_now_playing (holding) failed: {e}"
            print(msg)
            set_state(last_error=msg, status="lastfm error", phase="error", phase_started_at=int(time.time()))
        update_listenbrainz_now_playing(lb_cfg, last_meta)
        return last_meta, False
    else:
        released = last_meta is not None and hold_elapsed is not None
        if released:
            print(f"Hold ceiling reached ({int(hold_elapsed)}s > {args.max_hold_seconds}s), letting now-playing expire. If this track resumes later it'll be treated as a fresh play.")
            clear_listenbrainz_now_playing(lb_cfg)
        extra = {"last_error": None} if clear_error else {}
        set_state(status=label, phase=phase, phase_started_at=int(time.time()), **extra)
        return None, released


def fmt_time(ts):
    if not ts:
        return None
    return time.strftime("%H:%M:%S", time.localtime(int(ts)))


def fmt_track_html(track):
    if not track:
        return '<div class="empty">Nothing here yet.</div>'
    art = track.get("art_url")
    if art and (art.startswith("http://") or art.startswith("https://")):
        art_html = f'<img class="track-art" src="{html_escape(art)}" alt="" loading="lazy">'
    else:
        art_html = '<div class="track-art track-art-empty" aria-hidden="true">&#9834;</div>'
    bits = [f'<div class="track-row">{art_html}<div class="track-info">']
    artist = html_escape(str(track.get("artist") or "?"))
    title = html_escape(str(track.get("title") or "?"))
    bits.append(f'<div class="track-title">{artist} - {title}</div>')
    if track.get("album"):
        bits.append(f'<div class="track-sub">{html_escape(str(track["album"]))}</div>')
    if track.get("at"):
        pretty = fmt_time(track["at"])
        bits.append(f'<div class="track-sub">Updated {html_escape(str(pretty or track["at"]))}</div>')
    bits.append('</div></div>')
    return "".join(bits)


def build_state_payload() -> Dict[str, Any]:
    """Everything the browser needs to live-update the dashboard, as plain JSON."""
    state = get_state()
    now = int(time.time())
    phase = state.get("phase") or "booting"
    phase_started = int(state.get("phase_started_at") or now)
    interval = int(state.get("interval") or 30)
    record_seconds = int(state.get("record_seconds") or 10)
    elapsed = max(0, now - phase_started)

    phase_info = dict(PHASE_MAP.get(phase, PHASE_MAP["booting"]))
    if phase == "error" and state.get("last_error"):
        phase_info["hint"] = state["last_error"]
    elif phase == "yielded" and state.get("yielded_track"):
        phase_info["hint"] = f"ListeningBox is live ({state['yielded_track']}). Room mic is standing by."

    total_key = PHASE_TOTAL_KEYS.get(phase, "interval")
    if total_key == "interval":
        total = max(1, interval)
    elif total_key == "record_seconds":
        total = max(1, record_seconds)
    else:
        total = max(1, int(total_key))

    progress = min(100, max(0, round((elapsed / total) * 100)))

    return {
        "phase": phase,
        "phase_label": phase_info["label"],
        "phase_hint": phase_info["hint"],
        "phase_kind": phase_info["kind"],
        "progress": progress,
        "elapsed": elapsed,
        "total": total,
        "status": state.get("status"),
        "paused": bool(state.get("paused")),
        "yielded_track": state.get("yielded_track"),
        "device": state.get("device"),
        "interval": interval,
        "record_seconds": record_seconds,
        "grace_seconds": state.get("grace_seconds"),
        "keepalive_seconds": state.get("keepalive_seconds"),
        "max_hold_seconds": state.get("max_hold_seconds"),
        "silence_threshold": state.get("silence_threshold"),
        "web_port": state.get("web_port"),
        "host_ip": state.get("host_ip"),
        "cache_entries": state.get("cache_entries"),
        "running_since": state.get("running_since"),
        "running_since_fmt": fmt_time(state.get("running_since")),
        "uptime_seconds": max(0, now - int(state.get("running_since") or now)),
        "last_error": state.get("last_error"),
        "last_cycle_fmt": fmt_time(state.get("last_cycle")),
        "last_match": state.get("last_match"),
        "last_match_html": fmt_track_html(state.get("last_match")),
        "last_match_fmt": fmt_time((state.get("last_match") or {}).get("at")),
        "last_now_playing": state.get("last_now_playing"),
        "last_now_playing_html": fmt_track_html(state.get("last_now_playing")),
        "last_scrobble": state.get("last_scrobble"),
        "last_scrobble_html": fmt_track_html(state.get("last_scrobble")),
        "last_scrobble_fmt": fmt_time((state.get("last_scrobble") or {}).get("at")),
    }


def render_shell_html() -> bytes:
    """
    The page is now rendered ONCE. A background script polls /api/state every
    second and patches specific elements by id, so there is no full-page
    reload / flash / scroll-jump anymore.
    """
    html = """<!doctype html>
<html data-theme="dark">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>scrobbler monitor</title>
<style>
:root{--bg:#111315;--surface:#171a1d;--surface-2:#1d2125;--surface-3:#23282d;--border:rgba(255,255,255,.10);--text:#f3f5f7;--muted:#98a2ad;--faint:#6f7780;--accent:#78c2cf;--accent-soft:rgba(120,194,207,.14);--success:#8fd6a6;--warn:#e2bf76;--bad:#ea8f97;--radius:20px;--shadow:0 10px 30px rgba(0,0,0,.28);box-sizing:border-box}
html,body{margin:0;min-height:100%;background:var(--bg);color:var(--text);font-family:Inter,ui-sans-serif,system-ui,-apple-system,sans-serif}
body{padding:20px}
a{color:inherit;text-decoration:none}
.wrap{max-width:1100px;margin:0 auto}
.topbar{display:flex;justify-content:space-between;gap:16px;align-items:flex-start;margin-bottom:20px}
.brand{display:flex;gap:14px;align-items:center}
.logo{width:44px;height:44px;border-radius:14px;background:linear-gradient(180deg,#21272b 0,#171a1d 100%);border:1px solid var(--border);display:grid;place-items:center;box-shadow:var(--shadow)}
.logo svg{width:24px;height:24px;color:var(--accent)}
.eyebrow{color:var(--muted);font-size:12px;letter-spacing:.14em;text-transform:uppercase}
.headline{font-size:clamp(1.5rem,1.2rem + 1vw,2.2rem);font-weight:700;letter-spacing:-.03em;margin-top:2px}
.sub{color:var(--muted);margin-top:4px}
.meta{color:var(--muted);font-size:13px;display:flex;gap:14px;flex-wrap:wrap}
.card{background:linear-gradient(180deg,var(--surface) 0,var(--surface-2) 100%);border:1px solid var(--border);border-radius:var(--radius);padding:18px;box-shadow:var(--shadow)}
.hero{padding:20px;margin-bottom:18px}
.status-row{display:flex;align-items:center;justify-content:space-between;gap:12px;flex-wrap:wrap;margin-bottom:18px}
.badge{display:inline-flex;align-items:center;gap:8px;min-height:42px;padding:0 14px;border-radius:999px;font-size:14px;font-weight:600;border:1px solid var(--border);background:var(--surface-3)}
.dot{width:10px;height:10px;border-radius:50%}
.badge.idle .dot{background:var(--muted)}
.badge.active .dot{background:var(--accent);box-shadow:0 0 0 6px rgba(120,194,207,.12)}
.badge.ok .dot{background:var(--success)}
.badge.warn .dot{background:var(--warn)}
.badge.bad .dot{background:var(--bad)}
.progress-wrap{margin-top:16px}
.progress-top{display:flex;justify-content:space-between;gap:12px;align-items:flex-end;margin-bottom:10px}
.progress-label{font-size:28px;line-height:1.05;font-weight:700;letter-spacing:-.04em}
.progress-hint{color:var(--muted);margin-top:6px;max-width:48ch}
.progress-count{color:var(--text);font-variant-numeric:tabular-nums;font-size:15px}
.bar{height:12px;width:100%;background:#0f1113;border-radius:999px;overflow:hidden;border:1px solid rgba(255,255,255,.06)}
.fill{height:100%;border-radius:999px;background:linear-gradient(90deg,#5eaeba 0,#8fd6a6 100%);width:0%;transition:width .35s ease}
.tabs{display:flex;gap:8px;margin:18px 0 20px;flex-wrap:wrap}
.tab{min-height:42px;padding:0 14px;border-radius:999px;border:1px solid var(--border);background:#14171a;color:var(--muted);display:inline-flex;align-items:center;cursor:pointer}
.tab.active{color:var(--text);background:var(--accent-soft);border-color:rgba(120,194,207,.25)}
.grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:18px}
.section-title{font-size:13px;letter-spacing:.12em;text-transform:uppercase;color:var(--muted);margin-bottom:12px}
.track-title{font-size:20px;font-weight:700;line-height:1.2;letter-spacing:-.02em}
.track-sub{color:var(--muted);margin-top:6px}
.track-row{display:flex;gap:14px;align-items:center}
.track-art{width:72px;height:72px;border-radius:12px;object-fit:cover;flex-shrink:0;background:var(--surface-3);border:1px solid var(--border)}
.track-art-empty{display:flex;align-items:center;justify-content:center;color:var(--faint);font-size:26px}
.track-info{min-width:0}
.history-list{display:flex;flex-direction:column;gap:10px}
.history-row{display:flex;gap:12px;align-items:center;padding:8px 0;border-bottom:1px solid var(--border)}
.history-row:last-child{border-bottom:none}
.history-art{width:44px;height:44px;border-radius:8px;object-fit:cover;flex-shrink:0;background:var(--surface-3);border:1px solid var(--border)}
.history-art-empty{display:flex;align-items:center;justify-content:center;color:var(--faint);font-size:18px}
.history-info{min-width:0;flex:1}
.history-title{font-weight:600;font-size:14px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.history-sub{color:var(--muted);font-size:12px;margin-top:2px}
.history-time{color:var(--faint);font-size:12px;flex-shrink:0}
.kv{display:grid;gap:12px}
.row{display:flex;justify-content:space-between;gap:12px;padding:10px 0;border-top:1px solid rgba(255,255,255,.06)}
.row:first-child{border-top:none;padding-top:0}
.k{color:var(--muted)}
.v{text-align:right;font-variant-numeric:tabular-nums}
.error{color:var(--bad)}
.empty{color:var(--faint)}
.hidden{display:none}
.feature-card{min-height:180px}
.stale{opacity:.55}
@media (max-width:860px){body{padding:14px}.grid,.single-mobile{grid-template-columns:1fr}.progress-label{font-size:24px}}
</style>
</head>
<body>
<div class="wrap">
<header class="topbar">
  <div class="brand">
    <div class="logo" aria-hidden="true">
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
        <path d="M6 16.5a6 6 0 0 1 0-9"></path><path d="M18 7.5a6 6 0 0 1 0 9"></path>
        <path d="M9 14a3 3 0 0 1 0-4"></path><path d="M15 10a3 3 0 0 1 0 4"></path>
        <circle cx="12" cy="12" r="1.2" fill="currentColor" stroke="none"></circle>
      </svg>
    </div>
    <div>
      <div class="eyebrow">Live monitor</div>
      <div class="headline">Scrobbler status</div>
      <div class="sub">A clean glance at what the listener is doing right now.</div>
    </div>
  </div>
  <div class="meta">
    <span id="meta-web">web ...</span>
    <span id="meta-uptime">uptime ...</span>
  </div>
</header>

<nav class="tabs" role="tablist" aria-label="status tabs">
  <a class="tab active" data-tab="robot">Robot</a>
  <a class="tab" data-tab="now">Now</a>
  <a class="tab" data-tab="history">History</a>
  <button class="tab" id="btn-pause" type="button" style="margin-left:auto;font:inherit">Pause Mic</button>
</nav>

<section class="panel" id="panel-robot">
  <article class="card hero">
    <div class="status-row">
      <div class="badge idle" id="phase-badge"><span class="dot"></span><span id="phase-label-badge">...</span></div>
      <div class="meta">
        <span>device <span id="meta-device">...</span></span>
        <span>cycle <span id="meta-interval">...</span>s</span>
        <span>listen <span id="meta-record">...</span>s</span>
        <span>grace <span id="meta-grace">...</span>s</span>
        <span>keepalive <span id="meta-keepalive">...</span>s</span>
        <span>max hold <span id="meta-maxhold">...</span>s</span>
        <span>silence &lt; <span id="meta-silence">...</span></span>
      </div>
    </div>
    <div class="progress-wrap">
      <div class="progress-top">
        <div>
          <div class="progress-label" id="progress-label">...</div>
          <div class="progress-hint" id="progress-hint">...</div>
        </div>
        <div class="progress-count"><span id="progress-elapsed">0</span>s / <span id="progress-total">0</span>s</div>
      </div>
      <div class="bar" aria-label="scan progress"><div class="fill" id="progress-fill"></div></div>
    </div>
  </article>

  <div class="grid">
    <article class="card">
      <div class="section-title">System</div>
      <div class="kv">
        <div class="row"><div class="k">State</div><div class="v" id="state-status">...</div></div>
        <div class="row"><div class="k">Phase</div><div class="v" id="state-phase">...</div></div>
        <div class="row"><div class="k">Cache</div><div class="v" id="state-cache">... songs</div></div>
        <div class="row"><div class="k">Port</div><div class="v" id="state-port">...</div></div>
      </div>
    </article>
    <article class="card">
      <div class="section-title">Errors</div>
      <div id="state-error" class="empty">No recent errors.</div>
    </article>
  </div>
</section>

<section class="panel hidden" id="panel-now">
  <div class="grid single-mobile">
    <article class="card feature-card">
      <div class="section-title">Now playing</div>
      <div id="now-nowplaying">Nothing here yet.</div>
    </article>
    <article class="card feature-card">
      <div class="section-title">Last match</div>
      <div id="now-lastmatch">Nothing here yet.</div>
    </article>
  </div>
</section>

<section class="panel hidden" id="panel-history">
  <div class="grid single-mobile">
    <article class="card">
      <div class="section-title">Scrobble log <span id="history-total" class="sub" style="font-weight:400"></span></div>
      <div id="history-list" class="history-list">Nothing here yet.</div>
    </article>
    <article class="card">
      <div class="section-title">Session</div>
      <div class="kv">
        <div class="row"><div class="k">Running since</div><div class="v" id="history-running">...</div></div>
        <div class="row"><div class="k">Last cycle</div><div class="v" id="history-lastcycle">...</div></div>
        <div class="row"><div class="k">Last match</div><div class="v" id="history-lastmatchtime">...</div></div>
        <div class="row"><div class="k">Last scrobble</div><div class="v" id="history-lastscrobbletime">...</div></div>
      </div>
    </article>
  </div>
</section>

</div>

<script>
(function () {
  const tabs = document.querySelectorAll('.tab');
  const panels = {
    robot: document.getElementById('panel-robot'),
    now: document.getElementById('panel-now'),
    history: document.getElementById('panel-history'),
  };
  function setTab(name) {
    tabs.forEach(t => t.classList.toggle('active', t.dataset.tab === name));
    Object.entries(panels).forEach(([key, el]) => el.classList.toggle('hidden', key !== name));
  }
  tabs.forEach(t => t.addEventListener('click', () => {
    setTab(t.dataset.tab);
    if (t.dataset.tab === 'history') refreshHistory();
  }));

  function fmtSeconds(s) {
    s = Math.max(0, Math.floor(s || 0));
    const h = Math.floor(s / 3600);
    const m = Math.floor((s % 3600) / 60);
    const sec = s % 60;
    if (h) return `${h}h ${m}m`;
    if (m) return `${m}m ${sec}s`;
    return `${sec}s`;
  }

  async function refresh() {
    let data;
    try {
      const res = await fetch('/api/state', { cache: 'no-store' });
      if (!res.ok) throw new Error('bad status');
      data = await res.json();
    } catch (e) {
      document.body.classList.add('stale');
      return;
    }
    document.body.classList.remove('stale');

    const badge = document.getElementById('phase-badge');
    badge.className = 'badge ' + (data.phase_kind || 'idle');
    document.getElementById('phase-label-badge').textContent = data.phase_label || '';

    document.getElementById('meta-device').textContent = data.device || '-';
    document.getElementById('meta-interval').textContent = data.interval ?? '-';
    document.getElementById('meta-record').textContent = data.record_seconds ?? '-';
    document.getElementById('meta-grace').textContent = data.grace_seconds ?? '-';
    document.getElementById('meta-keepalive').textContent = data.keepalive_seconds ?? '-';
    document.getElementById('meta-maxhold').textContent = data.max_hold_seconds ?? '-';
    document.getElementById('meta-silence').textContent = data.silence_threshold ?? '-';
    document.getElementById('meta-web').textContent = `web http://${data.host_ip || '?'}:${data.web_port || '?'}`;
    document.getElementById('meta-uptime').textContent = `uptime ${fmtSeconds(data.uptime_seconds)}`;

    document.getElementById('progress-label').textContent = data.phase_label || '';
    document.getElementById('progress-hint').textContent = data.phase_hint || '';
    document.getElementById('progress-elapsed').textContent = data.elapsed ?? 0;
    document.getElementById('progress-total').textContent = data.total ?? 0;
    document.getElementById('progress-fill').style.width = (data.progress || 0) + '%';

    document.getElementById('state-status').textContent = data.status || '-';
    document.getElementById('state-phase').textContent = data.phase || '-';
    document.getElementById('state-cache').textContent = `${data.cache_entries ?? 0} songs`;
    document.getElementById('state-port').textContent = data.web_port ?? '-';

    const errEl = document.getElementById('state-error');
    if (data.last_error) {
      errEl.textContent = data.last_error;
      errEl.className = 'error';
    } else {
      errEl.textContent = 'No recent errors.';
      errEl.className = 'empty';
    }

    const pauseBtn = document.getElementById('btn-pause');
    if (pauseBtn) {
      pauseBtn.textContent = data.paused ? 'Resume Mic' : 'Pause Mic';
      pauseBtn.classList.toggle('active', !!data.paused);
    }

    document.getElementById('now-nowplaying').innerHTML = data.last_now_playing_html || 'Nothing here yet.';
    document.getElementById('now-lastmatch').innerHTML = data.last_match_html || 'Nothing here yet.';

    document.getElementById('history-running').textContent = data.running_since_fmt || '-';
    document.getElementById('history-lastcycle').textContent = data.last_cycle_fmt || '-';
    document.getElementById('history-lastmatchtime').textContent = data.last_match_fmt || '-';
    document.getElementById('history-lastscrobbletime').textContent = data.last_scrobble_fmt || '-';
  }

  function escapeHtml(s) {
    return String(s ?? '').replace(/[&<>"']/g, (c) => ({
      '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
    }[c]));
  }

  async function refreshHistory() {
    let data;
    try {
      const res = await fetch('/api/history?limit=50', { cache: 'no-store' });
      if (!res.ok) throw new Error('bad status');
      data = await res.json();
    } catch (e) {
      return;
    }
    const totalEl = document.getElementById('history-total');
    if (totalEl) totalEl.textContent = data.total ? `(${data.total} total)` : '';

    const listEl = document.getElementById('history-list');
    if (!listEl) return;
    const rows = data.scrobbles || [];
    if (!rows.length) {
      listEl.innerHTML = 'Nothing here yet.';
      return;
    }
    listEl.innerHTML = rows.map((row) => {
      const art = row.art_url
        ? `<img class="history-art" src="${escapeHtml(row.art_url)}" alt="" loading="lazy">`
        : `<div class="history-art history-art-empty" aria-hidden="true">&#9834;</div>`;
      const sub = row.album ? escapeHtml(row.album) : '';
      return `<div class="history-row">${art}<div class="history-info">` +
        `<div class="history-title">${escapeHtml(row.artist)} - ${escapeHtml(row.title)}</div>` +
        (sub ? `<div class="history-sub">${sub}</div>` : '') +
        `</div><div class="history-time">${escapeHtml(row.scrobbled_at_fmt || '')}</div></div>`;
    }).join('');
  }

  const pauseBtnEl = document.getElementById('btn-pause');
  if (pauseBtnEl) {
    pauseBtnEl.addEventListener('click', async () => {
      try {
        await fetch('/api/pause-toggle', { method: 'POST' });
        refresh();
      } catch (e) {}
    });
  }

  refresh();
  refreshHistory();
  setInterval(refresh, 1000);
  setInterval(refreshHistory, 5000);
})();
</script>
</body>
</html>"""
    return html.encode("utf-8")


class DashboardHandler(BaseHTTPRequestHandler):
    def do_POST(self):
        parsed = urlparse(self.path)
        if parsed.path == "/api/pause-toggle":
            if PAUSED_BY_USER.is_set():
                PAUSED_BY_USER.clear()
                set_state(paused=False, status="resuming mic")
            else:
                PAUSED_BY_USER.set()
                set_state(paused=True, status="mic paused", phase="paused", phase_started_at=int(time.time()))
            body = json.dumps({"paused": PAUSED_BY_USER.is_set()}).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        self.send_response(404)
        self.end_headers()

    def do_GET(self):
        parsed = urlparse(self.path)

        if parsed.path == "/api/state":
            body = json.dumps(build_state_payload()).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return

        if parsed.path == "/api/history":
            qs = parse_qs(parsed.query)
            try:
                limit = max(1, min(200, int(qs.get("limit", ["50"])[0])))
            except ValueError:
                limit = 50
            rows = fetch_recent_scrobbles(limit)
            for row in rows:
                row["scrobbled_at_fmt"] = fmt_time(row.get("scrobbled_at"))
            payload = {"scrobbles": rows, "total": count_scrobbles()}
            body = json.dumps(payload).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return

        if parsed.path not in ("/", "/index.html"):
            self.send_response(404)
            self.end_headers()
            self.wfile.write(b"nope")
            return

        body = render_shell_html()
        self.send_response(200)
        self.send_header("Content-Type", "text/html; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, format, *args):
        return


def start_webui(port: int):
    server = ThreadingHTTPServer(("0.0.0.0", port), DashboardHandler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--device", required=True, help="ALSA input device, e.g. sysdefault:CARD=Nano")
    parser.add_argument("--interval", type=int, default=30, help="Seconds between cycle starts")
    parser.add_argument("--record-seconds", type=int, default=10, help="Seconds captured per recognition attempt")
    parser.add_argument("--grace-seconds", type=int, default=NOW_PLAYING_GRACE, help="Extra seconds to keep now-playing alive")
    parser.add_argument("--max-hold-seconds", type=int, default=MAX_HOLD_SECONDS, help="Stop re-extending the last song after this many seconds with no confident match")
    parser.add_argument("--silence-threshold", type=float, default=SILENCE_THRESHOLD, help="Skip recognition when recorded audio RMS is below this (0 disables silence-skip)")
    parser.add_argument("--max-record-failures", type=int, default=MAX_RECORD_FAILURES, help="Exit (for systemd to restart cleanly) after this many consecutive mic recording failures")
    parser.add_argument("--confirm-count", type=int, default=2, help="Consecutive matches of a NEW song required before switching (1 = switch immediately, no confirmation)")
    parser.add_argument("--net-check-seconds", type=int, default=NET_CHECK_SECONDS, help="How often to check wifi/internet; restarts itself when it returns after an outage (0 disables)")
    parser.add_argument("--web-port", type=int, default=8765, help="Tiny web page port")
    args = parser.parse_args()

    ensure_config_dir()
    ensure_history_db()
    load_disk_cache()
    host_ip = get_host_ip()
    start_webui(args.web_port)

    set_state(
        status="starting",
        phase="booting",
        phase_started_at=int(time.time()),
        scan_cycle_seconds=args.interval,
        device=args.device,
        interval=args.interval,
        record_seconds=args.record_seconds,
        grace_seconds=args.grace_seconds,
        keepalive_seconds=keepalive_seconds(args),
        max_hold_seconds=args.max_hold_seconds,
        silence_threshold=args.silence_threshold,
        web_port=args.web_port,
        host_ip=host_ip,
    )
    print(f"Web UI: http://127.0.0.1:{args.web_port} (phone: http://{host_ip}:{args.web_port})")

    network = None
    lb_cfg = None
    while network is None:
        try:
            cfg = load_config()
            network = get_network(cfg)
            lb_cfg = get_listenbrainz_config(cfg)
        except Exception as e:
            msg = f"Config error: {e}. Check {CONFIG_PATH}. Retrying in 10s..."
            print(msg)
            set_state(status="config error", phase="error", last_error=msg, phase_started_at=int(time.time()))
            time.sleep(10)

    if lb_cfg:
        uname = lb_cfg.get("username") or "(unresolved)"
        print(f"ListenBrainz playing_now enabled (user: {uname}, User-Agent: {lb_cfg['user_agent']}).")
    set_state(status="running", phase="waiting", phase_started_at=int(time.time()), last_error=None)

    for saved in load_queue():
        print(f"Resuming saved scrobble: {saved['meta']['artist']} - {saved['meta']['title']}")
        threading.Thread(
            target=delayed_scrobble,
            args=(network, saved["meta"], saved["start_ts"], saved["due_at"], saved),
            daemon=True,
        ).start()

    if args.net_check_seconds > 0:
        threading.Thread(target=net_monitor, args=(args.net_check_seconds,), daemon=True).start()

    print(f"Listening on device {args.device}, cycle every {args.interval}s. Ctrl+C to stop.")

    last_fp = None
    last_meta = None
    last_confirmed_at = None
    pending_fp = None
    pending_meta = None
    pending_count = 0
    consecutive_record_failures = 0
    try:
        while True:
            if RESTART_REQUESTED.is_set():
                restart_self()
            if not ONLINE.is_set():
                if get_state().get("phase") != "offline":
                    set_state(status="offline - waiting for wifi", phase="offline", phase_started_at=int(time.time()))
                RESTART_REQUESTED.wait(2)
                continue
            if PAUSED_BY_USER.is_set():
                if last_meta is not None:
                    clear_listenbrainz_now_playing(lb_cfg)
                    last_fp = None
                    last_meta = None
                    last_confirmed_at = None
                    pending_fp, pending_meta, pending_count = None, None, 0
                if get_state().get("phase") != "paused":
                    set_state(
                        status="mic paused",
                        phase="paused",
                        paused=True,
                        yielded_track=None,
                        phase_started_at=int(time.time()),
                    )
                RESTART_REQUESTED.wait(2)
                continue

            # Yield to ListeningBox (iOS) if it currently owns ListenBrainz playing_now.
            active_lb = check_listeningbox_active(lb_cfg)
            if active_lb:
                if get_state().get("phase") != "yielded" or get_state().get("yielded_track") != active_lb:
                    print(f"Yielding to ListeningBox ({active_lb}) — skipping mic scan this cycle.")
                last_fp = None
                last_meta = None
                last_confirmed_at = None
                pending_fp, pending_meta, pending_count = None, None, 0
                set_state(
                    last_cycle=int(time.time()),
                    status="yielded to ListeningBox",
                    phase="yielded",
                    yielded_track=active_lb,
                    paused=False,
                    last_error=None,
                    phase_started_at=int(time.time()),
                )
                RESTART_REQUESTED.wait(min(args.interval, 15))
                continue

            set_state(yielded_track=None, paused=False)
            cycle_start = time.time()
            set_state(last_cycle=int(cycle_start), status="listening", phase="recording", phase_started_at=int(cycle_start))

            raw = None
            reason = "no_match"
            try:
                raw, reason = record_and_recognize(
                    args.device,
                    record_seconds=args.record_seconds,
                    silence_threshold=args.silence_threshold,
                )
                set_state(phase="matching", phase_started_at=int(time.time()))
            except Exception as e:
                msg = f"Unexpected error this cycle: {e}, continuing..."
                print(msg)
                set_state(last_error=msg, status="cycle error", phase="error", phase_started_at=int(time.time()))
                raw, reason = None, "no_match"

            if reason == "record_fail":
                consecutive_record_failures += 1
                print(f"Mic/recording failure {consecutive_record_failures}/{args.max_record_failures} in a row.")
                if consecutive_record_failures >= args.max_record_failures:
                    msg = (
                        f"Mic dropped out {consecutive_record_failures} times in a row - "
                        "exiting so systemd can restart the process and reinitialize the audio device."
                    )
                    print(msg)
                    set_state(
                        status="mic dropout - restarting",
                        phase="error",
                        phase_started_at=int(time.time()),
                        last_error=msg,
                    )
                    sys.exit(1)
            else:
                consecutive_record_failures = 0

            if raw:
                set_state(phase="metadata", phase_started_at=int(time.time()))
                meta = enrich_metadata(network, raw)
                fp = fingerprint(meta)
                set_state(last_match={
                    "artist": meta["artist"],
                    "title": meta["title"],
                    "album": meta.get("album"),
                    "art_url": meta.get("art_url"),
                    "at": int(time.time()),
                })

                if fp == last_fp:
                    # Confirmed song, still playing. Re-ping now-playing on
                    # every cycle too - not just when a song first starts - so
                    # the indicator never depends on the metadata duration
                    # being exactly right. This is what actually closes the
                    # mid-song/inter-song gap.
                    try:
                        network.update_now_playing(**now_playing_kwargs(meta, keepalive_seconds(args)))
                        set_state(status="same song still playing", phase="same-song", phase_started_at=int(time.time()), last_error=None)
                    except Exception as e:
                        msg = f"update_now_playing (renew) failed: {e}"
                        print(msg)
                        set_state(last_error=msg, status="lastfm error", phase="error", phase_started_at=int(time.time()))
                    update_listenbrainz_now_playing(lb_cfg, meta)
                    last_meta = meta
                    last_confirmed_at = time.time()
                    pending_fp, pending_meta, pending_count = None, None, 0
                elif args.confirm_count <= 1:
                    # Confirmation disabled - behave exactly as before, switch immediately.
                    start_ts = int(time.time())
                    try:
                        set_state(phase="sending", phase_started_at=int(time.time()))
                        network.update_now_playing(**now_playing_kwargs(meta, keepalive_seconds(args)))
                        print(f"Now playing: {meta['artist']} - {meta['title']}")
                        set_state(
                            last_now_playing={
                                "artist": meta["artist"],
                                "title": meta["title"],
                                "album": meta.get("album"),
                                "art_url": meta.get("art_url"),
                                "at": start_ts,
                            },
                            status="now playing",
                            phase="waiting",
                            phase_started_at=int(time.time()),
                            last_error=None,
                        )
                        last_meta = meta
                    except Exception as e:
                        msg = f"update_now_playing failed: {e}"
                        print(msg)
                        set_state(last_error=msg, status="lastfm error", phase="error", phase_started_at=int(time.time()))
                    update_listenbrainz_now_playing(lb_cfg, meta)
                    threading.Thread(target=delayed_scrobble, args=(network, meta, start_ts), daemon=True).start()
                    last_fp = fp
                    last_confirmed_at = time.time()
                    pending_fp, pending_meta, pending_count = None, None, 0
                elif fp == pending_fp:
                    pending_count += 1
                    if pending_count >= args.confirm_count:
                        # Seen the same new track enough times in a row now -
                        # promote it to confirmed and switch for real.
                        start_ts = int(time.time())
                        try:
                            set_state(phase="sending", phase_started_at=int(time.time()))
                            network.update_now_playing(**now_playing_kwargs(pending_meta, keepalive_seconds(args)))
                            print(f"Now playing (confirmed x{pending_count}): {pending_meta['artist']} - {pending_meta['title']}")
                            set_state(
                                last_now_playing={
                                    "artist": pending_meta["artist"],
                                    "title": pending_meta["title"],
                                    "album": pending_meta.get("album"),
                                    "art_url": pending_meta.get("art_url"),
                                    "at": start_ts,
                                },
                                status="now playing",
                                phase="waiting",
                                phase_started_at=int(time.time()),
                                last_error=None,
                            )
                            last_meta = pending_meta
                        except Exception as e:
                            msg = f"update_now_playing failed: {e}"
                            print(msg)
                            set_state(last_error=msg, status="lastfm error", phase="error", phase_started_at=int(time.time()))
                        update_listenbrainz_now_playing(lb_cfg, pending_meta)
                        threading.Thread(target=delayed_scrobble, args=(network, pending_meta, start_ts), daemon=True).start()
                        last_fp = pending_fp
                        last_confirmed_at = time.time()
                        pending_fp, pending_meta, pending_count = None, None, 0
                    else:
                        print(f"Possible new track ({pending_count}/{args.confirm_count}): {meta['artist']} - {meta['title']}")
                        last_meta, released = hold_or_release(
                            network, args, last_meta, last_confirmed_at,
                            label=f"confirming new match ({pending_count}/{args.confirm_count})",
                            phase="confirming",
                            lb_cfg=lb_cfg,
                        )
                        if released:
                            last_fp = None
                else:
                    # A brand new candidate we haven't seen before. Don't
                    # switch yet - a lot of "songs" that only ever get matched
                    # once are TikTok clips, ad jingles, or a stray remix, not
                    # something actually worth scrobbling. Start counting.
                    print(f"Possible new track (1/{args.confirm_count}): {meta['artist']} - {meta['title']}")
                    pending_fp, pending_meta, pending_count = fp, meta, 1
                    last_meta, released = hold_or_release(
                        network, args, last_meta, last_confirmed_at,
                        label=f"confirming new match (1/{args.confirm_count})",
                        phase="confirming",
                        lb_cfg=lb_cfg,
                    )
                    if released:
                        last_fp = None
            else:
                if reason == "record_fail":
                    label, phase_name, clear_error = "mic error", "error", False
                elif reason == "songrec_fail":
                    label, phase_name, clear_error = "songrec error", "error", False
                elif reason == "silence":
                    label, phase_name, clear_error = "silence", "silence", True
                else:
                    label, phase_name, clear_error = "no match", "no-match", True
                print(f"{label.capitalize()} this cycle.")
                # A no-match/silence/error cycle also resets any pending
                # candidate - a real song should keep getting matched cycle
                # after cycle, so a candidate that vanishes before confirming
                # was noise (or we simply couldn't hear this round).
                pending_fp, pending_meta, pending_count = None, None, 0
                last_meta, released = hold_or_release(
                    network, args, last_meta, last_confirmed_at,
                    label=label,
                    phase=phase_name,
                    clear_error=clear_error,
                    lb_cfg=lb_cfg,
                )
                if released:
                    last_fp = None

            elapsed = time.time() - cycle_start
            remaining = max(0, args.interval - elapsed)
            if remaining > 0:
                set_state(phase="waiting", phase_started_at=int(time.time()), scan_cycle_seconds=args.interval)
                RESTART_REQUESTED.wait(remaining)
    except KeyboardInterrupt:
        print("Stopped listening.")
        set_state(status="stopped")


if __name__ == "__main__":
    main()
