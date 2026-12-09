# Local CLI Usage (Without Telegram)

Karen can run directly as a local CLI downloader without configuring Telegram, Gofile, or a database. Downloads are saved in a structured folder hierarchy under `./bot/downloads/` on your host and are never auto-deleted.

## 1. Setup

1. Copy `.env.example` to `.env`:
   ```bash
   cp .env.example .env
   ```
2. Edit `.env` and fill in your Apple Music account(s) (`APPLE_ID_1`, `APPLE_PASS_1`, etc.). Leave `TELEGRAM_BOT_TOKEN`, `TELEGRAM_API_ID`, `TELEGRAM_API_HASH`, `ADMIN_IDS`, `GOFILE_TOKEN`, and `DATABASE_URL` empty/`0`.
3. Run the bootstrap script:
   ```bash
   ./setup.sh
   ```
   This generates `bot/config.yaml`, starts `karen-wrapper-manager`, logs in your Apple accounts (prompting for 2FA if needed), mints `bot/state/media-user-token`, and builds the `bot` image for CLI use without starting the Telegram bot daemon.

> **Tip:** Create a shell alias for convenience:
> ```bash
> alias karen='docker compose --env-file /dev/null run --rm bot'
> ```
> The examples below use the full `docker compose` command; replace it with `karen` if you set the alias.

---

## 2. Output Directory Structure

Files are written to `./bot/downloads/` on your host (mounted to `/downloads` inside the container) using the templates in `generate.sh`:

```text
bot/downloads/
├── ALAC/
│   ├── <Artist>/
│   │   ├── <Album>/
│   │   │   ├── 01. <Track>.m4a      # or .flac with --flac
│   │   │   ├── 02. <Track>.m4a
│   │   │   └── cover.jpg
│   │   └── <Music Video> (<ID>).mp4 # when downloaded via an artist URL
│   └── Apple Music/
│       └── <Playlist>/
│           ├── 01. <Track>.m4a
│           └── cover.jpg
├── Atmos/
│   └── <Artist>/<Album>/...
└── AAC/
    └── <Artist>/<Album>/...
```

---

## 3. Downloading Content

### Single Song

Pass a `/song/` URL, or an `/album/...?i=<trackId>` share link with `--song`:

```bash
# Direct song URL
docker compose --env-file /dev/null run --rm bot \
  "https://music.apple.com/us/song/everything-in-its-right-place/1097861389"

# Album URL with ?i= track parameter (downloads only that track)
docker compose --env-file /dev/null run --rm bot --song \
  "https://music.apple.com/us/album/kid-a/1097861387?i=1097861389"
```

### Album

Pass an `/album/` URL. By default, Karen downloads lossless ALAC (`.m4a`) with embedded cover art and lyrics:

```bash
# Default ALAC
docker compose --env-file /dev/null run --rm bot \
  "https://music.apple.com/us/album/in-rainbows/1109714933"

# Convert to FLAC (replaces the .m4a with .flac)
docker compose --env-file /dev/null run --rm bot --flac \
  "https://music.apple.com/us/album/in-rainbows/1109714933"

# Dolby Atmos (saved under ./bot/downloads/Atmos/)
docker compose --env-file /dev/null run --rm bot --atmos \
  "https://music.apple.com/us/album/in-rainbows/1109714933"

# AAC-LC (saved under ./bot/downloads/AAC/)
docker compose --env-file /dev/null run --rm bot --aac \
  "https://music.apple.com/us/album/in-rainbows/1109714933"

# Interactively pick specific tracks from the album
docker compose --env-file /dev/null run --rm bot --select \
  "https://music.apple.com/us/album/in-rainbows/1109714933"
```

### Entire Discography (Artist)

Pass an `/artist/` URL. By default, Karen lists all albums and music videos and prompts you to select which ones to download (e.g., `1,3-5` or `all`). Add `--all-album` to download the entire discography without prompting:

```bash
# Interactive selection of an artist's releases
docker compose --env-file /dev/null run --rm bot \
  "https://music.apple.com/us/artist/radiohead/657515"

# Download entire discography (all albums + music videos) unattended
docker compose --env-file /dev/null run --rm bot --all-album \
  "https://music.apple.com/us/artist/radiohead/657515"

# Entire discography converted to FLAC
docker compose --env-file /dev/null run --rm bot --all-album --flac \
  "https://music.apple.com/us/artist/radiohead/657515"
```

### Playlists, Stations & Multiple URLs

You can pass `/playlist/`, `/station/`, `/music-video/`, or multiple URLs in a single command:

```bash
docker compose --env-file /dev/null run --rm bot \
  "https://music.apple.com/us/playlist/..." \
  "https://music.apple.com/us/album/..."
```

---

## 4. Interactive Search

Search Apple Music directly from the terminal and download your pick:

```bash
# Search type can be: album | song | artist
docker compose --env-file /dev/null run --rm bot --search album "in rainbows"
docker compose --env-file /dev/null run --rm bot --search song "weird fishes"
docker compose --env-file /dev/null run --rm bot --search artist "radiohead"
```

---

## 5. Useful Flags Reference

| Flag | Description |
| --- | --- |
| `--flac` | Convert downloaded tracks to FLAC (removes intermediate `.m4a`) |
| `--atmos` | Download Dolby Atmos instead of ALAC |
| `--aac` | Download AAC instead of ALAC |
| `--song` | Download only the single song (`?i=` track) from an album URL |
| `--select` | Interactively choose which tracks to download from an album/playlist |
| `--all-album` | Download all releases & music videos for an `/artist/` URL without prompting |
| `--no-cache` | Re-download and overwrite tracks that already exist locally |
| `--debug` | Print available audio quality/variants without downloading |
| `--alac-max <rate>` | Max ALAC sample rate (`192000`, `96000`, `48000`, `44100`) |
| `--atmos-max <kbps>` | Max Atmos bitrate (`2768`, `2448`) |
| `--aac-type <type>` | AAC variant (`aac-lc`, `aac`, `aac-binaural`, `aac-downmix`) |
| `--mv-max <height>` | Max music video resolution (e.g., `1080`, `2160`) |
