# comet

A GitHub Copilot reverse proxy. It exposes one or more Copilot subscriptions as
OpenAI- and Anthropic-compatible APIs, and does nothing else.

- **Copilot only.** No other providers and no provider abstraction.
- **No runtime dependencies.** One static binary of about 7 MB (`CGO_ENABLED=0`), no libc and no shared libraries.
  Today it uses only the Go standard library.
- **Fast and small.** Bodies are scanned at the byte level and never fully decoded,
  responses stream straight through, and upstream connections use HTTP/2.
  Idle RSS is about 20 MB.
- **Little to configure.** A token and a listen address are enough.

[中文说明](README.zh-CN.md) · [Architecture (DESIGN.md)](DESIGN.md)

## Quick start

```sh
curl -fsSL https://raw.githubusercontent.com/comet-proxy/comet/main/install.sh | sh
# options: sh -s -- --version v0.1.0 --dir ~/.local/bin --systemd
# or from source: go install github.com/comet-proxy/comet@latest

comet login          # GitHub device flow; saves to ~/.config/comet/tokens
comet                # listens on 127.0.0.1:8787; no API key needed on loopback
```

To skip the tokens file, run `COMET_TOKEN=gho_xxx comet`.

To serve beyond loopback, set an API key. comet refuses to start without one:

```sh
COMET_LISTEN=0.0.0.0:8787 COMET_API_KEYS=sk-my-key comet
```

Point clients at it:

```sh
# OpenAI-style clients (chat / responses)
export OPENAI_BASE_URL=http://127.0.0.1:8787/v1 OPENAI_API_KEY=sk-my-key
# Claude Code
export ANTHROPIC_BASE_URL=http://127.0.0.1:8787 ANTHROPIC_API_KEY=sk-my-key
```

## Endpoints

| Client path | Upstream | Notes |
|---|---|---|
| `POST /v1/chat/completions` | `/chat/completions` | passthrough |
| `POST /v1/responses` | `/responses` | passthrough; item-id pinning, stale-reasoning retry |
| `POST /v1/responses/compact` | `/responses/compact` | passthrough, body unchanged (Copilot returned 404 as of 2026-12) |
| `POST /v1/messages` | `/v1/messages` | passthrough; Claude model names normalised |
| `POST /v1/messages/count_tokens` | — | local estimate (Copilot has no such endpoint) |
| `POST /v1/embeddings` | `/embeddings` | passthrough |
| `GET /v1/models` | `/models` | merged catalog of all accounts, cached |
| `POST /v1beta/models/{m}:generateContent` | `/chat/completions` | Gemini API, translated (see below) |
| `POST /v1beta/models/{m}:streamGenerateContent` | `/chat/completions` | `?alt=sse` or the JSON-array stream |
| `POST /v1beta/models/{m}:countTokens` | — | local estimate |
| `GET /v1beta/models[/{m}]` | — | Gemini-shaped list of chat-capable models |
| `GET /healthz` | — | no auth; 200 when any account is usable |
| `POST /v1/alpha/search` | `/responses` + `web_search` | Codex web search; only with `COMET_WEB_SEARCH=1` |
| `GET /stats`, `GET /metrics` | — | JSON / Prometheus text; need an API key |

Every path also works without the `/v1` prefix; Gemini paths also work under `/v1/`.
Apart from the Gemini API, comet does not translate between protocols. Copilot serves each model on specific endpoints: GPT models on
`/responses`, Claude models on `/v1/messages`. If a model is called through the
wrong endpoint, comet returns a 400 that names the right one.

## Gemini API

Gemini clients such as the google-genai SDKs and gemini-cli can use Copilot models
through comet. Point them at `http://host:8787`. The key can go in `x-goog-api-key`,
in `?key=`, or in any of the usual headers. comet translates each request to Copilot's
`/chat/completions` and translates the response back. Streaming is supported in both
SSE (`alt=sse`) and JSON-array form.

- Any model that Copilot serves on chat can be used, including Gemini, Claude and
  GPT-4-class models. Models served only on `/responses` (GPT-5 family) get a 400.
- The translation covers text, images, `systemInstruction`, `generationConfig`,
  function declarations and `toolConfig`. It also covers function call and response
  history: ids are generated when the client sends none, results are paired with
  their calls, and calls that never got a result get a placeholder. Tool schemas are
  cleaned to the shapes Copilot's Gemini models accept, and function names are made
  safe and restored in responses.
- **`thoughtSignature` round-trips.** Copilot's `reasoning_opaque` comes back as
  `thoughtSignature`, and comet sends it upstream again on the next turn. Session
  affinity keeps the conversation on the account the signature belongs to.
- **Structured output.** Copilot ignores `response_format` for Gemini models, so when
  `responseMimeType` is `application/json` comet also puts the schema into the system
  prompt.
- **Not supported:** `cachedContent` (Copilot caches prompts implicitly), the built-in
  tools other than `googleSearch` (`codeExecution`, `urlContext` and so on),
  `candidateCount` > 1, and image or audio output. PDF and audio parts become a text
  placeholder; with `COMET_STRIP_PARTS=0` they return a 400 instead. Word documents,
  video, `fileData` URLs and `googleSearch` are handled by the optional features
  below.
- Errors use Gemini's shape (`{"error":{"code","message","status"}}`). A 402 (quota
  exhausted) is reported as 429 `RESOURCE_EXHAUSTED`.

## Optional features

Each feature has its own switch. A feature is on by default only when it is
deterministic, needs nothing outside the comet binary, and fixes something that
would otherwise fail. The other features are off.

| Feature | Switch | Default | Why |
|---|---|---|---|
| Context-length errors | `COMET_CONTEXT_ERRORS` | **on** | Copilot answers an over-long prompt with `model_max_prompt_tokens_exceeded`, which no client recognises. comet rewrites it as each protocol's own error so clients compact their history: `context_length_exceeded` (OpenAI, Codex), `prompt is too long: N tokens > M maximum` (Anthropic, Claude Code), and `The input token count (N) exceeds the maximum number of tokens allowed (M).` (Gemini). It is only a rewrite of an error, so there is no risk. |
| Word to text | `COMET_DOCX_TEXT` | **on** | On the Gemini endpoint, `.docx` inline data becomes plain text (paragraphs, tables, line breaks; at most 1 MiB). It is pure Go and has a zip-bomb guard. Without it, the document becomes a placeholder. |
| Local context check | `COMET_CONTEXT_CHECK` | off | Rejects a request locally when the *estimated* prompt exceeds the catalog's `max_prompt_tokens`. Copilot already rejects real overruns in under a second, the estimate is approximate, and the catalog limit is not strict for every model (Claude accepted 180k tokens against a listed 128k). So this saves little and can reject valid requests. |
| Video frames | `COMET_VIDEO_FRAMES` | off | On the Gemini endpoint, `video/*` parts become 4x4 contact sheets of evenly spaced frames, at most `COMET_VIDEO_MAX_SHEETS` JPEGs, with a note saying audio is missing. It needs `ffmpeg` and `ffprobe` on the host and costs CPU. Playlists and concat scripts are refused, and ffmpeg may only read the local file. |
| Download `fileData` URLs | `COMET_FETCH_URLS` | off | `fileData` parts with an http(s) URL are downloaded and treated as inline data: images, video (with video frames), docx, and text/JSON. This makes comet fetch addresses chosen by clients, so it is opt-in. Private, loopback, link-local and CGNAT addresses are blocked at connect time (this also covers redirects and DNS rebinding). Limits: `COMET_FETCH_MAX_BYTES` per file, 10 files and 64 MiB per request. Query strings never appear in logs or notes. |
| Web search | `COMET_WEB_SEARCH` | off | See below. Each search is an extra Copilot request, which costs quota and time. |

**Web search.** Copilot has no `googleSearch` tool. When search is on, a Gemini
request that asks for `googleSearch` gets a `web_search(query)` function instead.
When the model calls that function, comet runs the search through Copilot's own
Responses API, using `COMET_SEARCH_MODEL` with the `web_search` tool. It adds the
result to the conversation and asks the model again, for at most
`COMET_SEARCH_MAX_ROUNDS` rounds. The client gets one answer: the text of every
round, never the hidden call, and `groundingMetadata` listing the queries and
sources. Streaming stays live, with keepalives while a search runs. Usage is the
sum of all rounds, and the search model's tokens are added to `promptTokenCount`.
The same search also answers Codex's `POST /v1/alpha/search`. If the client
declares its own `web_search` function, comet's function is named
`comet_web_search`.

## Tokens

The tokens file has one token per line with an optional label. `#` starts a comment.

```
gho_xxxxxxxxxxxx      alice
github_pat_xxxxxxxx   bob
```

- `gho_` / `ghu_` (OAuth, e.g. from `comet login`) are exchanged for short-lived
  Copilot tokens and refreshed before they expire.
- `github_pat_` (fine-grained PAT) cannot be exchanged, so comet uses it directly
  as the bearer against the account's own `endpoints.api`.

comet checks the file every 5 s and also reloads it on `SIGHUP`. Accounts that stay
in the file keep their state. `comet check` prints each account's plan and
premium quota without printing tokens.

## Account pool

- **Session affinity.** comet uses rendezvous hashing on `X-Session-Id`,
  `prompt_cache_key`, `metadata.user_id`, or a fingerprint of the conversation's
  first message. A conversation stays on one account, so Copilot's per-account
  prompt cache stays warm.
- **Failover.** comet only fails over before the first byte reaches the client,
  and tries at most `COMET_MAX_TRIES` accounts.
- **Cooldowns:**

  | Upstream response | Cooldown |
  |---|---|
  | 429 | account, for `Retry-After` (clamped to 5 s–1 h) |
  | 402 (quota) | that model on that account, until `quota_reset_date` |
  | 403 | that model on that account, 30 min |
  | 401 | OAuth: one forced re-exchange first; if it fails again, the account for 30 min |
  | 5xx or network error | account, 15 s |
  | other 4xx | none; returned to the client unchanged |

- **X-Initiator.** comet sends `agent` when the last turn is a tool result rather
  than user input, matching what Copilot's own clients send.

## Configuration

Everything is set with environment variables. The only flags are `-listen`,
`-tokens` and `-keys`, which override `COMET_LISTEN`, `COMET_TOKENS_FILE` and
`COMET_API_KEYS`. Sizes accept `KiB`/`MiB`/`GiB` (`K`/`M`/`G` mean the same);
durations use Go syntax (`90s`, `15m`). At startup comet logs the optional
features that are on.

**Server and accounts**

| Variable | Default | |
|---|---|---|
| `COMET_LISTEN` | `127.0.0.1:8787` | ignored under systemd socket activation |
| `COMET_TOKENS_FILE` | `~/.config/comet/tokens` | `$XDG_CONFIG_HOME/comet/tokens` when set |
| `COMET_TOKEN` | – | comma-separated tokens, merged with the file |
| `COMET_API_KEYS` | – | comma-separated client keys, sent as `Authorization: Bearer`, `x-api-key` or `api-key`; Gemini paths also take `x-goog-api-key` and `?key=` |
| `COMET_API_KEYS_FILE` | – | one key per line, hot-reloaded, added to `COMET_API_KEYS` |
| `COMET_NO_AUTH` | `0` | allow no key on non-loopback addresses |
| `COMET_MODEL_MAP` | – | aliases, e.g. `gpt-4o=gpt-4.1,fast=claude-haiku-4.5` |
| `COMET_RELOAD_INTERVAL` | `5s` | how often the tokens and keys files are checked |

**Limits and timeouts**

| Variable | Default | |
|---|---|---|
| `COMET_MAX_TRIES` | `3` | accounts tried per request |
| `COMET_MAX_BODY` | `16MiB` | per request (413 above it) |
| `COMET_BODY_BUDGET` | `128MiB` | total request bodies held in memory (503 when full) |
| `COMET_MAX_CONCURRENCY` | `512` | requests in flight (503 above it) |
| `COMET_HEADER_TIMEOUT` | `120s` | streaming: wait for upstream headers |
| `COMET_REQUEST_TIMEOUT` | `15m` | non-streaming |
| `COMET_STREAM_IDLE_TIMEOUT` | `5m` | |
| `COMET_KEEPALIVE` | `25s` | SSE `: ping` at event boundaries; `0` disables |
| `COMET_DRAIN_TIMEOUT` | `60s` | graceful shutdown |
| `COMET_COOLDOWN_402` | `6h` | 402 cooldown when the reset date is unknown |

**Logging**

| Variable | Default | |
|---|---|---|
| `COMET_LOG` | `access` | `access`, `error` or `off` (logfmt) |
| `COMET_LOG_FILE` | – | write logs to this file instead of stderr (stderr goes to journald under systemd) |
| `COMET_LOG_MAX_SIZE` | `64MiB` | rotate when the file would exceed this (minimum 1 MiB) |
| `COMET_LOG_MAX_FILES` | `5` | rotated files kept (`comet.log.1` … `.5`); older ones are deleted, so the logs never use more than about (files+1) x size. `SIGHUP` reopens the file for an external logrotate. |

**Request handling**

| Variable | Default | |
|---|---|---|
| `COMET_STRIP_PARTS` | `1` | replace content parts Copilot rejects (audio, files) with a placeholder; `0` returns a 400 |
| `COMET_STRIP_STALE_REASONING` | `1` | Responses: retry without stale `encrypted_content` |
| `COMET_PIN_ITEM_IDS` | `1` | Responses: keep output item ids consistent in streams |
| `COMET_CONTEXT_ERRORS` | `1` | rewrite Copilot's over-limit error per protocol |
| `COMET_CONTEXT_CHECK` | `0` | reject locally when the estimated prompt exceeds the catalog limit |
| `COMET_DOCX_TEXT` | `1` | Gemini: Word documents to plain text |
| `COMET_VIDEO_FRAMES` | `0` | Gemini: video to contact sheets (needs ffmpeg) |
| `COMET_FFMPEG`, `COMET_FFPROBE` | `ffmpeg`, `ffprobe` | paths of the binaries |
| `COMET_VIDEO_MAX_SHEETS` | `4` | contact sheets per video (16 frames each) |
| `COMET_FETCH_URLS` | `0` | Gemini: download `fileData` http(s) URLs (public addresses only) |
| `COMET_FETCH_MAX_BYTES` | `20MiB` | per downloaded file |

**Web search**

| Variable | Default | |
|---|---|---|
| `COMET_WEB_SEARCH` | `0` | emulate `googleSearch` on the Gemini endpoint and serve `/v1/alpha/search` |
| `COMET_SEARCH_MODEL` | `gpt-6-luna` | Copilot model that runs the search (needs `/responses`) |
| `COMET_SEARCH_MAX_ROUNDS` | `2` | search rounds per request; the last one tells the model to answer |
| `COMET_SEARCH_TIMEOUT` | `60s` | per search |
| `COMET_SEARCH_CONTEXT_SIZE` | `low` | `web_search` `search_context_size`: `low`, `medium` or `high` |
| `COMET_SEARCH_REASONING_EFFORT` | `low` | search model's reasoning effort |

**Upstream identity** (override when the built-in values age)

| Variable | Default | |
|---|---|---|
| `COMET_USER_AGENT` | Copilot CLI user agent | |
| `COMET_INTEGRATION_ID` | `copilot-developer-cli` | |
| `COMET_API_VERSION` | `2026-07-01` | `X-GitHub-Api-Version` |
| `COMET_API_BASE` | – | force the Copilot API base instead of each account's `endpoints.api` |
| `COMET_GITHUB_API` | `https://api.github.com` | token exchange and account info |
| `COMET_GITHUB_WEB` | `https://github.com` | device login |
| `HTTPS_PROXY`, `GOMEMLIMIT` | | standard (`HTTPS_PROXY` is not used for `fileData` downloads) |

**install.sh**

| Variable | Default | |
|---|---|---|
| `COMET_VERSION` | latest release | same as `--version` |
| `COMET_INSTALL_DIR` | `/usr/local/bin` | same as `--dir` |
| `COMET_DOWNLOAD_BASE` | GitHub releases | mirror for the release assets |
| `COMET_RAW_BASE` | raw.githubusercontent.com | mirror for the systemd unit files |

## Deploy

`install.sh` downloads the release binary for your OS and arch (linux or darwin,
amd64 or arm64) and checks it against the release's `SHA256SUMS`. It installs to
`/usr/local/bin`, using sudo if needed; change that with `--dir` or
`COMET_INSTALL_DIR`. On Linux, `--systemd` also installs the units below,
`/etc/comet/comet.env` and an empty `/etc/comet/tokens` (0600). It works with
curl or wget.

- **systemd:** `deploy/comet.socket` and `deploy/comet.service` use socket
  activation, DynamicUser, a 512 MB memory cap and a tokens file loaded with
  `LoadCredential`. Restarts do not refuse connections, because systemd holds the
  socket in the meantime.
- **Docker:** `docker build -f deploy/Dockerfile -t comet .`, then mount `/data`
  for the tokens file and set `COMET_API_KEYS`.

comet does not terminate TLS. Put Caddy, nginx or a CDN in front of it. comet
accepts h2c from such a proxy.

## Development

```sh
go test -race ./...
go test -run '^$' -bench . ./...
scripts/soak.sh        # 200 slow streams for 5 min with a memory check
```

## Disclaimer

comet talks to Copilot's internal endpoints and presents the client identity of
Copilot's own tools. Make sure your use complies with GitHub's terms. Each account's
usage counts against that account's own Copilot plan.
