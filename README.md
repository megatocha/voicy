<h1 align="center">Voicy</h1>

<p align="center"><strong>Send a voice or a video circle. Get the text.</strong><br/>A small Go Telegram bot that transcribes with Deepgram.</p>

<p align="center">
  <a href="https://github.com/asterfield-dev/voicy/releases"><img src="https://img.shields.io/github/v/release/asterfield-dev/voicy?include_prereleases&sort=semver&style=for-the-badge&label=latest&labelColor=0f172a&color=4c8c4a" alt="latest version"></a>
  <a href="docs/versioning.md"><img src="https://img.shields.io/badge/version-v0.1.0-4c8c4a?style=for-the-badge&labelColor=0f172a" alt="current version"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/asterfield-dev/voicy?style=for-the-badge&logo=go&logoColor=white&label=go&labelColor=0f172a&color=00ADD8" alt="go version"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-334155?style=for-the-badge&labelColor=0f172a" alt="license"></a>
  <a href="https://t.me/voicyin_bot"><img src="https://img.shields.io/badge/telegram-%40voicyin__bot-26A5E4?style=for-the-badge&logo=telegram&logoColor=white&labelColor=0f172a" alt="telegram bot"></a>
</p>

<p align="center">
  <a href="#quick-start">Quick Start</a> ·
  <a href="#using-voicy">Using Voicy</a> ·
  <a href="#how-it-works">How It Works</a> ·
  <a href="#configuration">Configuration</a> ·
  <a href="#security">Security</a> ·
  <a href="#docs">Docs</a>
</p>

---

## The Problem

Voice notes and video circles are fast to send and slow to read later. Pasting
them into a separate transcriber breaks the chat, and a bot that talks on every
group voice becomes noise.

Voicy is deliberately narrow:

| Need | Voicy approach |
|:--|:--|
| One action | Send a voice or circle, get the text back |
| Quiet groups | Transcribes only on `/v` or `/vp` as a reply |
| Private ask | `/vp` is ephemeral and visible only to the requester |
| Cheap repeats | Caches by Telegram `file_id`; audio stays on Telegram |
| Bounded cost | One hour of new audio per person in any 24 hours |
| Familiar stack | Go, first-party Bot API HTTP, shared Asterfield `core` |

> **Result:** one small service that turns speech already in Telegram into
> readable text without becoming a group chatterbot.

---

## Status

| Channel | Version | Meaning |
|:--|:--|:--|
| Stable | `v0.1.0` | A daily audio allowance per person, built with Go 1.26.9 |
| Next | `Unreleased` | Compatible fixes and improvements land on `dev` |

The bot is public as [@voicyin_bot](https://t.me/voicyin_bot). Until `v1.0.0`
the operator contract (environment, schema, `/v` and `/vp` semantics) may still
change between minor versions; see [`docs/versioning.md`](docs/versioning.md).

---

## Quick Start

You need Docker, a Telegram bot token from
[BotFather](https://t.me/BotFather), and a Deepgram API key.

```sh
# 1. Copy local configuration
cp .env.example .env

# 2. Fill TELEGRAM_BOT_TOKEN and DEEPGRAM_API_KEY
$EDITOR .env

# 3. Start Voicy and PostgreSQL
docker compose up --build
```

Voicy runs startup migrations from `migrations/` and records completed versions
in `schema_migrations`. Keep `AUTO_MIGRATE=true` for local development.

The bundled `docker compose` is for local development only. It runs a local
PostgreSQL and seeds a minimal shared `core` schema (`deploy/core-init.sql`) so
migrations that reference `core.person` / `core.chat` boot cleanly. In the
shared production deployment Voicy instead connects to the existing
`core-postgres`; use the production notes in
[`docs/releases.md`](docs/releases.md).

---

## Using Voicy

1. Open [@voicyin_bot](https://t.me/voicyin_bot) and send `/start`.
2. In a private chat, send a voice message or a video circle.
3. Wait for the transcript.
4. In a group, reply to a voice or circle with `/v` (everyone) or `/vp`
   (only you).

`/start` in a group is an ephemeral Bot API 10.2 command. Its prompt is visible
only to the user who invoked it. Bare voices in a group are ignored.

A file that Voicy has already transcribed is served from cache. The audio file
stays on Telegram; Voicy stores the `file_id` and the text. Long transcripts
use Bot API rich messages of up to 32,768 characters each and split into
multiple readable messages when needed. Voicy never sends transcript files.

Each person can have up to one hour of new audio transcribed in any 24 hours.
A file that does not fit is refused with the time until it would; a file
already in the cache is served regardless.

---

## How It Works

Voicy is one Go service with PostgreSQL as its only durable store. Domain tables
— transcript cache, jobs, user stats, poll offset — live in a `voicy`
schema. Telegram identity and presence are delegated to a shared `core` schema
(`core.person`, `core.chat`), which Voicy upserts via `core.touch` before any
dependent write. In production that schema lives in the shared `core-postgres`
database; local `docker compose` seeds a minimal `core` schema so development
boots the same way.

```text
telegram poller  -> worker pool -> decide -> cache or Deepgram
http server      -> /healthz
```

One batch of updates is fanned out across `MAX_CONCURRENT_JOBS` workers, so a
long recording no longer holds up everyone else. Updates from the same person
stay on one worker, in order.

Transcription path:

```text
getFile -> bounded download
  -> Deepgram prerecorded POST /v1/listen
  -> persist file_id + text
  -> send rich HTML message
```

---

## MVP Scope

| Included | Excluded |
|:--|:--|
| Voice notes, circles, audio files, video | Files with no sound track |
| Deepgram `nova-3` prerecorded Listen | Whisper or another STT |
| DM implicit for speech; `/v` for files and video | Auto-transcribe every group voice |
| `file_id` cache | Stored audio bytes |
| `/healthz` and `/metrics` inside the Docker network | Any port published to the internet |

---

## Configuration

| Variable | Required | Default | Description |
|:--|:--:|:--|:--|
| `TELEGRAM_BOT_TOKEN` | yes | — | Bot token from BotFather |
| `TELEGRAM_API_BASE` | no | `https://api.telegram.org` | Bot API server; a self-hosted one lifts the 20 MB media ceiling |
| `BOT_API_FILES_DIR` | with a self-hosted server | — | That server's media directory as Voicy sees it (its `--files-dir`, or its `--dir` on a server without one). It runs with `--local`, so it hands over files by absolute path and serves none over HTTP; mount only `<dir>/<token>`, and create that directory owned by uid 101 first |
| `TELEGRAM_READY_WAIT` | no | `30s` | How long startup waits for a self-hosted server that is still booting |
| `DEEPGRAM_API_KEY` | yes | — | Deepgram project API key |
| `DATABASE_URL` | yes | — | PostgreSQL URL for `voicy_core`; the service enforces `search_path=voicy` |
| `HTTP_ADDR` | no | `:8080` | HTTP listen address |
| `MIGRATIONS_DIR` | no | `./migrations` | Migration directory |
| `AUTO_MIGRATE` | no | `true` | Run migrations on startup |
| `LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, or `error` |
| `TRANSCRIPT_RETENTION` | no | `2160h` | Retain terminal jobs and cached transcripts since last use |
| `MAX_MEDIA_BYTES` | no | `20971520` | Maximum Telegram media download size |
| `MAX_MEDIA_DURATION` | no | `1h` | Maximum voice or video-circle duration |
| `USER_DAILY_AUDIO_LIMIT` | no | `1h` | Audio one person may have transcribed in any 24 hours; `0` turns it off, otherwise at least `MAX_MEDIA_DURATION` |
| `JOB_STALE_AFTER` | no | `30m` | Age at which an unfinished job is failed and reported as stuck |
| `FFMPEG_PATH` | no | `ffmpeg` | Audio extraction binary; empty disables extraction |
| `DENOISE_FILTER` | no | unset (off) | denoiser for re-transcribing recordings whose first transcription was empty or unsure: `dpdfnet` (neural, shipped in the image) or `afftdn` (ffmpeg filter); see [Denoising](docs/denoising.md) |
| `DENOISE_MODEL` | no | `/app/models/dpdfnet-baseline.onnx` | DPDFNet ONNX model used by `DENOISE_FILTER=dpdfnet` |
| `EXTRACT_ABOVE_BYTES` | no | `20971520` | Extract an audio track from non-video media above this size |
| `MEDIA_TMP_DIR` | no | system temp | Where media is staged while it is transcribed |
| `MAX_CONCURRENT_JOBS` | no | `4` | Updates handled at once; one user is always served in order |
| `STATS_CACHE_TTL` | no | `5m` | How long a statistics snapshot is served before refreshing |
| `STATS_TIMEZONE` | no | `Europe/Kyiv` | Zone the peak-hour statistic is bucketed in |

---

## Security

- Telegram is called over HTTPS with a first-party client. Transport errors
  redact the bot token.
- Deepgram requests use `Authorization: Token …` and `mip_opt_out=true`.
  Telegram file URLs are never sent to Deepgram.
- Empty and failed transcriptions are logged with `file_id` and `update_id`,
  not audio bytes or full transcripts.
- Logs avoid bot tokens, Deepgram keys, and full Bot API URLs.

---

## Deployment

Local Compose is not the production source. Production runs from
`/opt/stacks/voicy` on the shared `core_net` and the `voicy_core`
role. See [`docs/releases.md`](docs/releases.md).

`/healthz` reports database status, Telegram initialization, polling freshness,
stuck jobs, job counts, and build metadata without exposing secrets. `/metrics`
serves process counters in Prometheus text format: polling failures, cache hits
and misses, Deepgram retries, delivery errors, daily-limit refusals, and job
failures by stage.

---

## Testing

```sh
docker run --rm -v "$PWD":/src -w /src golang:1.26.9-alpine go test ./...
docker run --rm -v "$PWD":/src -w /src golang:1.26.9-alpine go vet ./...
cp .env.example .env
docker compose config
```

---

## Docs

| Document | Purpose |
|:--|:--|
| [Architecture](docs/architecture.md) | Service structure and core decisions |
| [Telegram behavior](docs/telegram.md) | Commands, privacy, rich messages, cache |
| [Versioning](docs/versioning.md) | Pre-release and stable version line |
| [Release process](docs/releases.md) | Changelog and GitHub Release rules |
| [Denoising](docs/denoising.md) | Optional retry on cleaned audio when a transcription is empty or unsure |

---

<p align="center">
  <a href="https://github.com/asterfield-dev/voicy/releases">Releases</a> ·
  <a href="CHANGELOG.md">Changelog</a> ·
  <a href="LICENSE">Apache-2.0</a> ·
  <a href="NOTICE">NOTICE</a>
</p>

<p align="center">
  Voicy is open source software by Asterfield.<br/>
  Copyright 2026 Asterfield.
</p>
