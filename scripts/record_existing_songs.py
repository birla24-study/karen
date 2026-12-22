#!/usr/bin/env python3
"""
Backfill existing songs into Karen's SQLite database (bot/state/karen.db).

Supports three sources (any combination, idempotent):
  1. Legacy JSON cache:  --cache bot/state/telegram-cache.json
  2. Local downloads:    --downloads bot/downloads
  3. Telegram Desktop JSON export: --tg-export result.json --chat-id <id>
"""

import argparse
import datetime
import json
import os
import sqlite3
import subprocess
import time
from pathlib import Path

SCHEMA = """
CREATE TABLE IF NOT EXISTS songs (
	track_id      TEXT NOT NULL,
	format        TEXT NOT NULL,
	quality_tier  TEXT NOT NULL DEFAULT '',
	compressed    INTEGER NOT NULL DEFAULT 0,
	isrc          TEXT NOT NULL DEFAULT '',
	album_id      TEXT NOT NULL DEFAULT '',
	chat_id       INTEGER NOT NULL DEFAULT 0,
	message_id    INTEGER NOT NULL DEFAULT 0,
	bot_file_id   TEXT NOT NULL DEFAULT '',
	tg_doc_id     INTEGER NOT NULL DEFAULT 0,
	file_size     INTEGER NOT NULL DEFAULT 0,
	size_bytes    INTEGER NOT NULL DEFAULT 0,
	bitrate_kbps  REAL NOT NULL DEFAULT 0,
	duration_ms   INTEGER NOT NULL DEFAULT 0,
	title         TEXT NOT NULL DEFAULT '',
	performer     TEXT NOT NULL DEFAULT '',
	album_name    TEXT NOT NULL DEFAULT '',
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (track_id, format, quality_tier, compressed)
);
CREATE INDEX IF NOT EXISTS idx_songs_track_id ON songs(track_id);
CREATE INDEX IF NOT EXISTS idx_songs_isrc ON songs(isrc) WHERE isrc <> '';
CREATE INDEX IF NOT EXISTS idx_songs_album_id ON songs(album_id) WHERE album_id <> '';
CREATE INDEX IF NOT EXISTS idx_songs_chat_msg ON songs(chat_id, message_id) WHERE chat_id <> 0 AND message_id <> 0;

CREATE TABLE IF NOT EXISTS documents (
	doc_key    TEXT PRIMARY KEY,
	file_id    TEXT NOT NULL,
	file_size  INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
);
"""

AUDIO_EXTS = {".m4a", ".mp4", ".flac", ".mp3", ".opus", ".wav"}


def parse_unix_ts(val) -> int:
    if not val:
        return int(time.time())
    if isinstance(val, (int, float)):
        return int(val)
    if isinstance(val, str):
        try:
            s = val.rstrip("Z")
            dt = datetime.datetime.fromisoformat(s)
            return int(dt.timestamp())
        except ValueError:
            pass
    return int(time.time())


def normalize_format(fmt: str) -> str:
    f = (fmt or "").strip().lower()
    if f in ("alac", "flac", "aac", "atmos"):
        return f
    if "atmos" in f or "eac3" in f or "ec-3" in f or "ac3" in f:
        return "atmos"
    if "aac" in f:
        return "aac"
    if "alac" in f:
        return "alac"
    return "flac"


def normalize_tier(fmt: str, tier: str) -> str:
    t = (tier or "").strip().lower()
    if fmt in ("alac", "flac") and t in ("redbook", "hires"):
        return t
    return ""


def import_cache_json(conn: sqlite3.Connection, cache_path: Path) -> tuple[int, int]:
    if not cache_path.is_file():
        print(f"[cache] {cache_path} not found, skipping.")
        return 0, 0

    data = json.loads(cache_path.read_text(encoding="utf-8"))
    items = data.get("items") or {}
    docs = data.get("documents") or {}
    now = int(time.time())
    song_count = 0
    doc_count = 0

    for key, entry in items.items():
        parts = key.split("|")
        track_id = parts[0].strip() if parts else ""
        file_id = (entry.get("file_id") or "").strip()
        chat_id = int(entry.get("chat_id") or 0)
        message_id = int(entry.get("message_id") or 0)
        if not track_id or (not file_id and (chat_id == 0 or message_id <= 0)):
            continue

        fmt = normalize_format(entry.get("format") or (parts[1] if len(parts) > 1 else ""))
        tier = normalize_tier(fmt, entry.get("quality_tier") or "")
        compressed = 1 if entry.get("compressed") else 0
        ts = parse_unix_ts(entry.get("updated_at")) or now

        cur = conn.execute(
            """
            INSERT OR IGNORE INTO songs (
                track_id, format, quality_tier, compressed,
                isrc, album_id, chat_id, message_id, bot_file_id, tg_doc_id,
                file_size, size_bytes, bitrate_kbps, duration_ms,
                title, performer, album_name, created_at, updated_at
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            """,
            (
                track_id,
                fmt,
                tier,
                compressed,
                entry.get("isrc") or "",
                entry.get("album_id") or "",
                chat_id,
                message_id,
                file_id,
                int(entry.get("doc_id") or 0),
                int(entry.get("file_size") or 0),
                int(entry.get("size_bytes") or 0),
                float(entry.get("bitrate_kbps") or 0.0),
                int(entry.get("duration_millis") or 0),
                entry.get("title") or "",
                entry.get("performer") or "",
                entry.get("album_name") or "",
                ts,
                ts,
            ),
        )
        song_count += cur.rowcount

    for doc_key, entry in docs.items():
        file_id = (entry.get("file_id") or "").strip()
        if not doc_key or not file_id:
            continue
        ts = parse_unix_ts(entry.get("updated_at")) or now
        cur = conn.execute(
            """
            INSERT OR IGNORE INTO documents (doc_key, file_id, file_size, updated_at)
            VALUES (?, ?, ?, ?)
            """,
            (doc_key, file_id, int(entry.get("file_size") or 0), ts),
        )
        doc_count += cur.rowcount

    conn.commit()
    print(f"[cache] Imported {song_count} song(s) and {doc_count} document(s) from {cache_path}.")
    return song_count, doc_count


def probe_audio(path: Path) -> dict:
    try:
        out = subprocess.check_output(
            [
                "ffprobe",
                "-v",
                "quiet",
                "-print_format",
                "json",
                "-show_format",
                "-show_streams",
                str(path),
            ],
            stderr=subprocess.DEVNULL,
            text=True,
        )
        info = json.loads(out)
        fmt_info = info.get("format") or {}
        tags = {k.lower(): v for k, v in (fmt_info.get("tags") or {}).items()}
        codec = ""
        for st in info.get("streams") or []:
            if st.get("codec_type") == "audio":
                codec = (st.get("codec_name") or "").lower()
                break
        dur_s = float(fmt_info.get("duration") or 0)
        return {
            "codec": codec,
            "duration_ms": int(dur_s * 1000),
            "title": tags.get("title") or path.stem,
            "performer": tags.get("artist") or tags.get("album_artist") or "",
            "album_name": tags.get("album") or path.parent.name,
            "isrc": tags.get("isrc") or "",
        }
    except Exception:
        return {
            "codec": "",
            "duration_ms": 0,
            "title": path.stem,
            "performer": path.parent.parent.name if path.parent.parent else "",
            "album_name": path.parent.name,
            "isrc": "",
        }


def import_downloads(conn: sqlite3.Connection, downloads_dir: Path) -> int:
    if not downloads_dir.is_dir():
        print(f"[downloads] {downloads_dir} not found, skipping.")
        return 0

    count = 0
    for p in sorted(downloads_dir.rglob("*")):
        if not p.is_file() or p.suffix.lower() not in AUDIO_EXTS:
            continue
        rel = p.relative_to(downloads_dir).as_posix()
        meta = probe_audio(p)
        fmt = normalize_format(meta["codec"] or (downloads_dir.name if p.suffix == ".m4a" else p.suffix.lstrip(".")))
        if fmt == "flac" and p.suffix.lower() == ".m4a":
            if "atmos" in rel.lower():
                fmt = "atmos"
            elif "aac" in rel.lower():
                fmt = "aac"
            else:
                fmt = "alac"

        stat = p.stat()
        ts = int(stat.st_mtime)
        cur = conn.execute(
            """
            INSERT OR IGNORE INTO songs (
                track_id, format, quality_tier, compressed,
                isrc, album_id, chat_id, message_id, bot_file_id, tg_doc_id,
                file_size, size_bytes, bitrate_kbps, duration_ms,
                title, performer, album_name, created_at, updated_at
            ) VALUES (?, ?, '', 0, ?, '', 0, 0, '', 0, ?, ?, 0, ?, ?, ?, ?, ?, ?)
            """,
            (
                f"local:{rel}",
                fmt,
                meta["isrc"],
                stat.st_size,
                stat.st_size,
                meta["duration_ms"],
                meta["title"],
                meta["performer"],
                meta["album_name"],
                ts,
                ts,
            ),
        )
        count += cur.rowcount

    conn.commit()
    print(f"[downloads] Recorded {count} local audio file(s) from {downloads_dir}.")
    return count


def import_tg_export(conn: sqlite3.Connection, export_path: Path, chat_id: int) -> int:
    if not export_path.is_file():
        print(f"[tg-export] {export_path} not found, skipping.")
        return 0
    if chat_id == 0:
        raise ValueError("--chat-id is required when using --tg-export")

    data = json.loads(export_path.read_text(encoding="utf-8"))
    messages = data.get("messages") or []
    count = 0

    for msg in messages:
        if msg.get("media_type") != "audio_file":
            continue
        msg_id = int(msg.get("id") or 0)
        if msg_id <= 0:
            continue

        title = (msg.get("title") or msg.get("file_name") or "").strip()
        performer = (msg.get("performer") or "").strip()
        duration_ms = int(msg.get("duration_seconds") or 0) * 1000
        size_bytes = int(msg.get("file_size") or 0)
        mime = (msg.get("mime_type") or "").lower()
        fmt = "flac" if "flac" in mime else "alac"
        ts = parse_unix_ts(msg.get("date_unixtime") or msg.get("date"))

        cur = conn.execute(
            """
            INSERT OR IGNORE INTO songs (
                track_id, format, quality_tier, compressed,
                isrc, album_id, chat_id, message_id, bot_file_id, tg_doc_id,
                file_size, size_bytes, bitrate_kbps, duration_ms,
                title, performer, album_name, created_at, updated_at
            ) VALUES (?, ?, '', 0, '', '', ?, ?, '', 0, ?, ?, 0, ?, ?, ?, '', ?, ?)
            """,
            (
                f"tg:{chat_id}:{msg_id}",
                fmt,
                chat_id,
                msg_id,
                size_bytes,
                size_bytes,
                duration_ms,
                title,
                performer,
                ts,
                ts,
            ),
        )
        count += cur.rowcount

    conn.commit()
    print(f"[tg-export] Recorded {count} audio message(s) from {export_path}.")
    return count


def main() -> None:
    parser = argparse.ArgumentParser(description="Record existing songs into Karen's SQLite DB.")
    parser.add_argument("--db", default="bot/state/karen.db", help="Path to SQLite DB (default: bot/state/karen.db)")
    parser.add_argument("--cache", default="bot/state/telegram-cache.json", help="Path to legacy telegram-cache.json")
    parser.add_argument("--downloads", default="", help="Optional path to local downloads folder (e.g. bot/downloads)")
    parser.add_argument("--tg-export", default="", help="Optional Telegram Desktop result.json export")
    parser.add_argument("--chat-id", type=int, default=0, help="Telegram chat_id for --tg-export")
    args = parser.parse_args()

    db_path = Path(args.db)
    db_path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(db_path))
    conn.execute("PRAGMA journal_mode=WAL;")
    conn.executescript(SCHEMA)

    if args.cache:
        import_cache_json(conn, Path(args.cache))
    if args.downloads:
        import_downloads(conn, Path(args.downloads))
    if args.tg_export:
        import_tg_export(conn, Path(args.tg_export), args.chat_id)

    total = conn.execute("SELECT COUNT(*) FROM songs").fetchone()[0]
    print(f"[done] Total songs in {db_path}: {total}")
    conn.close()


if __name__ == "__main__":
    main()
