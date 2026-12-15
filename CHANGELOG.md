# Changelog

[中文](CHANGELOG.zh-CN.md) · [README](README.md)

All notable changes to comet are listed here, newest first. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

## [0.11.0] - 2026-12-15

No configuration changes are needed. Stream continuation is off until you set `COMET_STREAM_CONTINUE=1`; the gateway-error retry is always on.

### Added

- `COMET_STREAM_CONTINUE` (default off): when Copilot cuts a Gemini stream after
  text went out (an `RST_STREAM` about 10.5 minutes in, or a lost connection),
  comet asks the model to continue from the text already sent and splices the rest
  into the same stream, billed as one uninterrupted request. A stream cut after
  complete function calls ends as a completed turn. On for
  `COMET_STREAM_CONTINUE_MODELS` (by default the Gemini models it was verified
  on), bodies up to `COMET_STREAM_CONTINUE_MAX_BODY` (2 MiB) and
  `COMET_STREAM_CONTINUE_BUDGET` held in all; `cont=` on the access line, `stream_continue` in `/stats`,
  `comet_stream_continue_total` in `/metrics`. See
  [docs/configuration.md](docs/configuration.md#stream-continuation).

### Fixed

- When GitHub's frontend in front of the Copilot API fails, Copilot answers
  502, 503 or 504 with GitHub's HTML error page or a line of text. comet now
  sends such a request once more after a short pause (upstream's
  `Retry-After` up to 2 s, else 300-600 ms; counted as
  `comet_upstream_attempts_total{result="gateway_retry"}`), and if it fails
  again answers the same status, with upstream's `Retry-After` and request ids,
  and a short fixed message in the entry protocol's error shape (Gemini:
  `DEADLINE_EXCEEDED` for 504, `UNAVAILABLE` for 502 and 503) instead of the
  whole page. The start of the page stays in the access log, with GitHub's
  request id as `gh_req`. A JSON error from Copilot is passed on unchanged and
  not retried. Not retried: image requests, a client that has gone away, a
  failure that took 20 s or more, and a request that has used half its time for
  response headers. The web search behind Gemini's `googleSearch` and the
  follow-up requests after it do the same, and a follow-up that still fails
  keeps the gateway's status instead of 502. So does each
  `COMET_STREAM_CONTINUE` continuation request, before the continuation's own
  pause and next try.

- `/v1/images/edits`: comet reads the `model` field of a multipart body only
  where mime/multipart reads the same one. A preamble line ending in a bare LF
  before the first delimiter is now read as mime/multipart reads it, a header
  line with a bare LF makes the body unread, and the first delimiter must start
  within the first 4 KiB; a malformed body could otherwise have a model picked
  up that mime/multipart would not see.

## [0.10.0] - 2026-12-14

No configuration changes are needed. One token is no longer limited to 128 requests in progress; a value you set for `COMET_ACCOUNT_CONCURRENCY` still applies.

### Added

- Requests to Copilot are spread over `COMET_UPSTREAM_CONNS` (default 4) HTTP/2
  connections instead of one. When a connection died, every request on it
  failed at once. `1` restores the old behaviour.

### Changed

- `COMET_ACCOUNT_CONCURRENCY` is now `0` (no limit) by default; it was 128 in
  0.9.0. Behind a gateway that sends everyone's requests with one token, the
  limit answered 429 to ordinary traffic. Set it to keep one client from taking
  every slot of `COMET_MAX_CONCURRENCY`.
- A request whose connection to Copilot breaks before any response headers
  arrive is sent once more instead of being answered 502. The client has
  received no part of an answer at that point. If Copilot had already processed
  the first copy it may count both, as when a client retries a 502. Image
  requests are not sent again. `comet_upstream_attempts_total{result="conn_broke"}` counts them.

## [0.9.0] - 2026-12-11

No configuration changes are needed. One client token can now have at most 128 requests in progress at once (`COMET_ACCOUNT_CONCURRENCY`; `0` restores the old behaviour), and settings comet cannot parse are now reported instead of being taken as "off" (see Changed).

### Added

- `/metrics` shows what `/stats` shows: the runtime section (goroutines, heap,
  allocations, GC pauses and CPU fraction, GOMAXPROCS, GOMEMLIMIT and GOGC, open
  file descriptors and their limit), retries, the Gemini tool schema cache, the
  version (`comet_build_info`) and the Copilot CLI identity in use
  (`comet_client_info`). Figures that mean what the standard Prometheus Go and
  process collectors export have their names (`go_goroutines`, `go_memstats_*`,
  `go_gc_duration_seconds`, `process_open_fds`, ...), so their dashboards work;
  "no limit" is `+Inf`. A scrape does not stop the world. The metric list is in
  docs/configuration.md.

### Changed

- One account (one client token) can have at most `COMET_ACCOUNT_CONCURRENCY`
  (default 128) requests in progress at once, so one client can no longer take
  every slot of `COMET_MAX_CONCURRENCY` and leave everyone else with 503. The
  next request gets 429 with `Retry-After: 1` in the protocol's rate-limit shape
  (OpenAI `rate_limit_exceeded`, Anthropic `rate_limit_error`, Gemini
  `RESOURCE_EXHAUSTED`) and takes no global slot. Refusals are counted as
  `account_conc_refused` and logged with `tries=0 err="account concurrency
  limit"`. `0` turns it off; each instance counts on its own. The request body
  budget is still shared by all accounts.
- A switch set to a value comet does not recognise (`COMET_IMAGE_SHRINK=ture`)
  no longer turns the feature off: like a bad number, duration or size, it is
  logged as a `config warning` and the default is used. Switches take
  `1`/`true`/`yes`/`on` and `0`/`false`/`no`/`off`, in any case.
- At startup comet warns once for each `COMET_*` variable it does not know: a
  typo (`COMET_KEEPALIVES`, with the closest known name) or one that releases
  before 0.7.0 read. Warnings never stop comet; they are logged even with
  `COMET_LOG=off`, and with `COMET_LOG_FILE` they also go to stderr, so they
  reach the journal.
- `/metrics` has a `# HELP` line for every family, its series in a stable order,
  and label values escaped as the text format has it. Existing metric names and
  labels are unchanged.
- GitHub release notes are the version's section of `CHANGELOG.md`, and a
  release is published only after the full checks pass on the tagged commit.

### Fixed

- When comet could not reach Copilot or GitHub, the error it sent the client
  could contain the host's own IP and port, the upstream's address or the
  `HTTPS_PROXY` address. Clients now get fixed wording such as "could not connect
  to Copilot", "timed out waiting for Copilot's response headers" or "GitHub
  answered HTTP 503 to /copilot_internal/user: ..."; the access log still has the
  full error. The same goes for `GET /copilot_internal/user` (whose failures are
  now logged), web search, Gemini streams, and the note left for a `fileData` URL
  or a video that could not be used.
- An account with a request in progress could be dropped from the account cache
  (past 1024 tokens, or by the idle sweep) while the request read or prepared its
  body; the token's next request then used a second account.

## [0.8.1] - 2026-12-10

No configuration changes are needed. Installing from source now uses the `cmd/comet` path (see Changed); release binaries and `install.sh` are unaffected.

### Added

- `/stats` has a `runtime` section: goroutines, heap, allocation totals and rate,
  GC cycles, pause quantiles and CPU fraction, the GOMAXPROCS, GOMEMLIMIT and GOGC
  in effect, uptime and, on Linux, open file descriptors.

### Changed

- `/stats` no longer stops the world on every poll: its figures come from
  `runtime/metrics`, and a sample serves the polls of the next second.
  `heap_alloc` and `sys` keep their meaning and come from the same sample.
- The Gemini endpoints keep what a `tools` array translates to, by its bytes, so
  the tools an agent sends on every turn are translated once: 200 declarations
  (315 KB) took 23 ms and allocated 5.8 MB per request; a hit takes 0.9 ms and
  0.4 MB. The per-request limits are unchanged. The cache holds up to 32 MiB;
  `/stats` shows it as `tool_schema_cache`.
- The Go sources moved from the repository root to `cmd/comet/`; the root keeps
  docs, deploy files and scripts. From source, install with
  `go install github.com/comet-proxy/comet/cmd/comet@latest`. From the next
  release on, the old root path `github.com/comet-proxy/comet@latest` no longer
  builds comet.

### Fixed

- A chat, Responses or messages stream that upstream ended early (closed, reset,
  idle, or nothing at all) reached the client as a clean end, which many SDKs take
  for a complete or empty answer. It now ends with the protocol's error event, or
  an HTTP 502 / 504 when nothing was sent yet; streams that end properly are
  passed on unchanged. Cuts are logged (`cut=`) and counted in `/stats`
  (`stream_cuts`).
- A Gemini `streamGenerateContent` request without `alt=sse` whose web search round
  got an unreadable answer ended with `]]`, which is not valid JSON.

## [0.8.0] - 2026-12-09

No configuration changes are needed; changed defaults are listed under Changed.

### Added

- Image endpoints `/v1/images/generations` and `/v1/images/edits` (multipart) for
  `gpt-image-*`, with OpenAI's response shape. `stream: true` gets a 400, as on
  Copilot; `/v1/images/variations` is not offered (404).
- A model that Copilot serves only on another endpoint (an image model on chat, a
  responses-only model on chat) gets a clear 400 naming the endpoints it is served on.
- The Copilot client identity (`User-Agent`, `Copilot-Integration-Id:
  copilot-developer-cli`, `X-GitHub-Api-Version`) follows the Copilot CLI. A daily
  workflow in this repository extracts the latest CLI's values from npm,
  smoke-tests them against Copilot and publishes them to the `client-identity`
  branch; comet reads them once a day, falls back to npm's latest CLI version if
  that file is unreadable for a week, and never goes below its built-in values
  (CLI 1.0.123, API `2026-09-21`). On by default: `COMET_CLIENT_AUTOUPDATE=0`
  turns it off, `COMET_USER_AGENT` / `COMET_API_VERSION` pin a value, and a custom
  `COMET_INTEGRATION_ID` also turns it off. `/stats` shows the identity in use (`client`).
- The identity sent to GitHub can be set with `COMET_EDITOR_VERSION`,
  `COMET_EDITOR_PLUGIN_VERSION`, `COMET_GITHUB_USER_AGENT` and `COMET_GITHUB_API_VERSION`.

### Changed

- Faster and leaner on every request: a 5 MB request now takes about 5–7 ms in
  the handler instead of 8–17 ms (Gemini: about 20 ms instead of 49 ms). The body
  is read once, cached-token lookups take no lock, JPEG sizes are read without
  decoding, `/responses` streaming allocates nothing per event, and .docx
  conversions are cached.
- `COMET_HEADER_TIMEOUT` defaults to 10 minutes (was 5): Copilot sometimes holds
  the headers of Gemini thinking requests longer than 5 minutes under load.
- Keepalives are timed from the last byte the client got, and the idle timeout
  from the last byte upstream sent.
- GitHub calls for tokens not yet verified run at most 4 at once; other requests
  for unverified tokens wait up to 5 s, then get 503 with `Retry-After: 5`.
  Verified tokens are unaffected. When the account cache is full, unverified
  tokens are evicted first.
- A 200 from `/copilot_internal/user` verifies a token; concurrent calls for a new
  token reach GitHub one at a time.
- count_tokens endpoints answer 413 for a body that is too large and 503 when the
  body budget is full.
- Web search rounds count against the body budget (503, or an error event once
  streaming has begun). `/v1/alpha/search` is under the concurrency limit and the
  body budget, and counted in the stats.
- With two instances sharing `COMET_SHARED_DIR`, the shared directory lock waits
  at most 2 s.
- A model rename is written in place (a shorter name is padded with spaces), and
  for duplicate model ids in the catalog the first row wins.
- The Docker image builds with the current Go release (`golang:alpine`).

### Fixed

- HTTP/2 kept each request body, and its share of `COMET_BODY_BUDGET`, until the
  answer ended, so under load new requests got 503s. Bodies are now released once
  sent (#4).
- A Gemini request with web search and shrunk images could panic or misplace the
  search results.
- A token GitHub refused was treated as verified again after a GitHub 5xx on a
  catalog refresh.
- Two instances sweeping the shared image cache at once removed up to twice what
  the cap asked.
- Gemini: a small crafted request could take hundreds of MiB or seconds of CPU in
  translation. Requests past the new limits (50,000 contents and parts, 100,000
  tool and schema values, a schema-cleaning budget) get 400 `INVALID_ARGUMENT`
  naming the limit; real requests are unchanged.

## [0.7.9] - 2026-12-08

### Changed

- The request checks for images, unsupported parts and attachments run in one
  pass over the body instead of eleven substring searches: on a 5 MB chat request
  they took about 36 ms and now take 2–4 ms. No behaviour change (#2).

## [0.7.8] - 2026-12-07

### Added

- Every response carries an `X-Comet-Version` header, and every Gemini response
  object a `cometVersion` member, so clients behind gateways that drop headers can
  tell which comet build answered (#1).

### Changed

- Gemini streams send each tool call as soon as its arguments are complete,
  instead of holding all parallel calls until the end; long parallel turns no
  longer run into idle timeouts on gateways in front of comet (#1).

## [0.7.7] - 2026-12-06

### Fixed

- Gemini: a Word, text or JSON file in a tool's `functionResponse.parts` was
  converted and then dropped. It now follows the tool result, labelled
  `[file from tool <name>]`, as images do.

## [0.7.6] - 2026-12-06

### Added

- Image shrinking uses `djpeg` / `cjpeg` (libjpeg-turbo) in child processes when
  they are installed and pass a self-test, for a third to a half of the CPU.
  `COMET_DJPEG` / `COMET_CJPEG` set a path or `off`; without them comet uses pure Go.
- Shrunk images are shared between instances through `COMET_SHARED_DIR/img`,
  sealed with a key derived from the image (at most 64 MiB / 2048 files). New
  stats: `image_cache_hits`, `image_cache_shared_hits`, `image_shrinks_computed`,
  `image_tool_shrinks`, `image_tool_fallbacks`.

### Fixed

- Word: the main document part is found the way Word finds it (package
  relationships, then `word/document.xml`, then the content type), so files whose
  main part is not `word/document.xml` convert. A file that cannot be read now
  logs its size and file signature (never its content), with fixed, bounded
  error texts.
- JPEGs with more than 100 scans are left as is instead of costing minutes to decode.
- A GIF frame smaller than its screen was stretched when shrunk.

## [0.7.5] - 2026-12-04

### Added

- At startup comet checks for a newer release in the background and logs
  `update available` with the `sudo comet update` command. It never delays
  anything; `dev` builds skip it, and `COMET_UPDATE_CHECK=0` turns it off. It uses
  `COMET_DOWNLOAD_BASE` and `HTTPS_PROXY`.

### Changed

- `comet update` works with more mirrors: the tag is read from the `/latest`
  redirect, and GET is used when a mirror rejects HEAD.
- `deploy/comet.env.example` lists `COMET_SVG_RENDER` and `COMET_UPDATE_CHECK`.

### Fixed

- With `COMET_SVG_RENDER=1`, renders could fail on hosts with many cores (about
  32 or more); they are now single-threaded.

### Upgrade notes

- `sudo comet update` is enough; no unit changes.

## [0.7.4] - 2026-12-04

### Added

- Gemini endpoint: SVG images are no longer sent to Copilot as images (it rejects
  them). Small structural SVGs (up to 32 KiB) go as text; others get a note (400
  with `COMET_STRIP_PARTS=0`).
- *(Opt-in)* `COMET_SVG_RENDER=1` renders other SVGs to PNG with ffmpeg's librsvg
  decoder (`COMET_FFMPEG`), never loading external resources and limited in
  memory, time and concurrency. New stats: `svg_rendered`, `svg_failed`.

### Fixed

- Video contact sheets are always encoded as full-range 4:2:0 JPEG; ffmpeg 8
  refused limited-range input and failed the whole video on some sources. An
  ffmpeg failure names the source's pixel format and range.

### Upgrade notes

- `sudo comet update` is enough; no unit changes. SVG rendering is off by default.

## [0.7.3] - 2026-12-04

### Added

- `install.sh --systemd` installs, starts and enables two instances, `comet@a`
  and `comet@b`, on `comet.socket`; a running `comet.service` is moved over without
  a gap. `--single` installs one instance as before; `--swap` is accepted and ignored.
- The instances keep each other up: `WatchdogSec=30s` (comet pings only while a
  self-check passes, so a hung process is killed with `SIGABRT` and restarted) and
  `StartLimitIntervalSec=0`.
- `COMET_SHARED_DIR` (`/run/comet` in the units) lets instances share each token's
  Copilot credential and model list, sealed with a key derived from the token.
- `GET /copilot_internal/user` passes through to GitHub with the client's token.

### Changed

- `comet swap` alternates between the pairs `comet@a`/`comet@b` and
  `comet@c`/`comet@d`, then stops every other instance, including one stuck in
  auto-restart.
- OAuth tokens (`gho_`, `ghu_`) are used directly as the bearer first, as the
  Copilot CLI does; a 401 from Copilot switches that account to the token exchange.

### Upgrade notes

- Rerun `install.sh --systemd` to get the new units; `sudo comet update` alone
  keeps the old unit files.
- Instance state directories moved from `/var/lib/comet/<i>` to
  `/var/lib/comet-<i>`. Old failed-request captures stay where they were.

## [0.7.2] - 2026-12-04

### Fixed

- Chat completions with Claude models: Copilot's one-choice-per-block answer is
  folded into a single choice (text joined, all tool calls), and streamed tool
  call indexes are renumbered from 0. Not applied when `n > 1`.
- GitHub CLI tokens (`gh auth token`) work: when the token exchange refuses a
  token, comet checks the account's Copilot access and uses the token directly.

## [0.7.1] - 2026-12-04

### Fixed

- Responses streams: clients that merge the final `response.completed` snapshot
  by id (AI SDK, OpenCode, …) no longer duplicate every item; comet keeps the first
  `response.id` and pins the snapshot's item ids (`COMET_PIN_ITEM_IDS`, on).
- A token GitHub just rejected gets 401 on `GET /v1/models` too, instead of an
  empty list.

## [0.7.0] - 2026-12-04

### Breaking

- Clients bring their own GitHub token (`gho_`, `ghu_` or `github_pat_`) as the
  API key (`Authorization: Bearer`, `x-api-key`, `api-key`; on Gemini paths also
  `x-goog-api-key` / `?key=`), and comet uses that token's Copilot subscription.
  A request without a GitHub token, or with one GitHub refuses, gets 401.
- There are no API keys and no shared account pool any more, so no failover
  between accounts: Copilot's 402/429/5xx go straight back to the client.
- comet starts on a public address without any key: anyone who can reach it can
  use it with their own token.

### Removed

- `COMET_API_KEYS`, `COMET_API_KEYS_FILE`, `COMET_NO_AUTH`, `COMET_TOKEN`,
  `COMET_TOKENS_FILE`, `COMET_MAX_TRIES`, `COMET_COOLDOWN_402`,
  `COMET_RELOAD_INTERVAL`, `COMET_GITHUB_WEB` (now ignored); the `-tokens` /
  `-keys` flags; the `comet login` / `comet check` subcommands. The tokens file is
  no longer read.
- `/stats` and `/metrics` no longer need a key and carry no per-account data;
  `comet_accounts` is a plain gauge.

### Upgrade notes

- Give each client a GitHub token instead of the old `sk-...` key.
- Expose comet only to clients you trust, or put an authenticating proxy in front.
- If you installed the systemd units, update them (`install.sh --systemd`, or
  remove the `COMET_TOKENS_FILE` and `LoadCredential=tokens` lines).

## [0.6.0] - 2026-12-04

### Added

- Upgrades without dropping requests: two systemd instances (`comet@.service`)
  share `comet.socket`. `comet swap` starts the idle instance on the new binary
  and drains the old one; `comet update` downloads a release, checks
  `SHA256SUMS`, replaces the binary and swaps (`-version`, `-no-swap`).
  `install.sh --systemd --swap` sets this up.
- Shutdown drains in three steps (stop accepting, retire keep-alive connections
  with `Connection: close`, wait for in-flight requests); `/healthz` answers 503
  meanwhile. New `COMET_DRAIN_IDLE` (default `5s`).
- Access log fields `finish`, `max_out`, `cached_tok`, `reason_tok`; new counter
  `truncated_outputs`.
- *(Opt-in)* `COMET_CAPTURE_DIR` saves bodies of requests Copilot rejects with a
  4xx, rate-limited (`COMET_CAPTURE_PER_HOUR`) and capped
  (`COMET_CAPTURE_MAX_FILES`, `COMET_CAPTURE_MAX_SIZE`); headers are never saved.
- Gemini: three more schema rules for shapes Copilot's Gemini models rejected
  (`properties` without `type`, `items` without `type`, type unions with
  `array`/`object`).

### Changed

- The units use `Type=notify` and `NonBlocking=yes`; a draining instance could
  hang in `accept` until the next connection arrived.
- Gemini: a data URL is moved out of a tool result only when it decodes to a real
  image header, so data URLs in returned source code stay text.

### Fixed

- A paletted PNG with more than 4 KiB of metadata before its palette escaped the
  8000 px limit.

### Upgrade notes

- If you install the units yourself, update them: `comet.service` now needs
  `Type=notify` and the new binary.

## [0.5.0] - 2026-12-03

### Added

- `COMET_STREAM_EARLY_COMMIT` (default `20s`, `0` off): a streaming request that
  has waited this long for upstream headers gets 200 and keepalives from comet, so
  proxies in front don't drop slow reasoning streams. A later failure arrives as
  the protocol's own in-stream error. New counter `early_commits`.
- Gemini: images in tool results (`COMET_TOOL_RESULT_IMAGES`, on) are sent as
  real image parts instead of text.

### Changed

- `COMET_HEADER_TIMEOUT` defaults to `5m` (was `120s`).
- Gemini: `inlineData` with an empty or `application/octet-stream` mime type is
  identified from its bytes instead of being dropped.
- Gemini: five schema-cleaning rules now match Copilot's internal proxy (`enum`
  typing, `enum` on arrays, list-form `type`, merged `anyOf`, tuples).

## [0.4.0] - 2026-12-03

### Added

- Three switches, on by default, for images Copilot would reject (none changes a
  request that would have succeeded):
  - `COMET_IMAGE_SHRINK` downscales PNG, JPEG and GIF to `COMET_IMAGE_MAX_SIDE`
    (2048) when the chat body is over `COMET_CHAT_UPSTREAM_MAX_BODY` (5 MiB) or an
    image is over Claude's limits.
  - `COMET_IMAGE_TRIM` replaces the oldest images with a note if the body is
    still too large.
  - `COMET_IMAGE_CLEAN` drops undecodable images, strips JPEG ICC profiles and
    resends once after a 400.
- Counters `images_shrunk`, `images_trimmed`, `images_cleaned`, `image_retries`.

### Changed

- A model no account's catalog lists gets a 404 in each SDK's format
  (`model_not_found`, `not_found_error`, Gemini `NOT_FOUND`) instead of 503.

## [0.3.0] - 2026-12-03

### Added

- `.docx` attachments become text on every endpoint (chat `file` parts and
  Anthropic `document` blocks), not only on Gemini.

### Changed

- The configuration reference moved to `docs/configuration.md` (and
  `docs/configuration.zh-CN.md`).

### Fixed

- A client that stopped reading mid-stream could crash the process.
- Stalled chunked uploads could hold the whole body budget; a body read now times
  out after 30 s without progress, and `fileData` downloads count against the budget.
- Gemini: a `functionResponse` whose id was rewritten was paired with the wrong call.
- Token-exchange errors no longer quote the response body, and invalid fetch URLs
  no longer echo their query.
- The SSRF guard blocks NAT64, 6to4, IPv4-compatible and site-local IPv6 addresses.
- `GET /v1/models/{id}` returns OpenAI's shape to OpenAI clients.
- Smaller fixes: search 401 handling, the search array fallback, schema cleaning
  speed, the idle timeout for non-streaming bodies, a data race on account labels.

## [0.2.0] - 2026-12-03

### Added

- Optional features, each with its own switch:
  - `COMET_CONTEXT_ERRORS` (on): Copilot's prompt-too-long error becomes each
    protocol's own context-length error, so clients compact.
  - `COMET_DOCX_TEXT` (on): Gemini `.docx` inline data becomes plain text.
  - `COMET_CONTEXT_CHECK` (off): local prompt-size check against the catalog limit.
  - `COMET_VIDEO_FRAMES` (off): video to contact sheets via ffmpeg.
  - `COMET_FETCH_URLS` (off): download `fileData` URLs (public addresses only).
  - `COMET_WEB_SEARCH` (off): Gemini `googleSearch` emulated through Copilot's
    web search; also serves Codex's `/v1/alpha/search`.
  - `COMET_LOG_FILE`: log to a file with size rotation; `SIGHUP` reopens it.
- Feature counters in `/stats` and `/metrics`.

### Changed

- `/responses/compact` is forwarded upstream unchanged instead of getting comet's own 404.

## [0.1.0] - 2026-12-03

First release: a GitHub Copilot reverse proxy in one static binary.

### Added

- Passthrough of `/v1/chat/completions`, `/v1/responses`, `/v1/messages` and
  `/v1/embeddings`; `/v1/models`; local `count_tokens` estimate.
- Gemini API (`generateContent`, `streamGenerateContent`, `countTokens`, model
  list) translated to Copilot's chat endpoint, including tool calls,
  `thoughtSignature` round-trips and schema cleaning.
- An account pool from a tokens file or `COMET_TOKEN`: OAuth token exchange and
  fine-grained PATs, session affinity, failover and per-status cooldowns; client
  API keys (`COMET_API_KEYS`); `comet login` (device flow) and `comet check`.
- SSE keepalive, `/healthz`, `/stats` and `/metrics`, systemd socket activation units.
- `install.sh`: downloads a release for linux/darwin amd64/arm64, verifies
  `SHA256SUMS`, and with `--systemd` sets up the units.

[Unreleased]: https://github.com/comet-proxy/comet/compare/v0.11.0...HEAD
[0.11.0]: https://github.com/comet-proxy/comet/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/comet-proxy/comet/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/comet-proxy/comet/compare/v0.8.1...v0.9.0
[0.8.1]: https://github.com/comet-proxy/comet/compare/v0.8.0...v0.8.1
[0.8.0]: https://github.com/comet-proxy/comet/compare/v0.7.9...v0.8.0
[0.7.9]: https://github.com/comet-proxy/comet/compare/v0.7.8...v0.7.9
[0.7.8]: https://github.com/comet-proxy/comet/compare/v0.7.7...v0.7.8
[0.7.7]: https://github.com/comet-proxy/comet/compare/v0.7.6...v0.7.7
[0.7.6]: https://github.com/comet-proxy/comet/compare/v0.7.5...v0.7.6
[0.7.5]: https://github.com/comet-proxy/comet/compare/v0.7.4...v0.7.5
[0.7.4]: https://github.com/comet-proxy/comet/compare/v0.7.3...v0.7.4
[0.7.3]: https://github.com/comet-proxy/comet/compare/v0.7.2...v0.7.3
[0.7.2]: https://github.com/comet-proxy/comet/compare/v0.7.1...v0.7.2
[0.7.1]: https://github.com/comet-proxy/comet/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/comet-proxy/comet/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/comet-proxy/comet/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/comet-proxy/comet/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/comet-proxy/comet/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/comet-proxy/comet/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/comet-proxy/comet/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/comet-proxy/comet/releases/tag/v0.1.0
