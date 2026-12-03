# Configuration

[中文](configuration.zh-CN.md) · [README](../README.md)

Everything is set with environment variables. The only flags are `-listen`,
`-tokens` and `-keys`, which override `COMET_LISTEN`, `COMET_TOKENS_FILE` and
`COMET_API_KEYS`. Sizes accept `KiB`/`MiB`/`GiB` (`K`/`M`/`G` mean the same);
durations use Go syntax (`90s`, `15m`). At startup comet logs the optional
features that are on.

## Variables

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
| `COMET_HEADER_TIMEOUT` | `5m` | streaming: wait for upstream headers (reasoning models can hold them back; 30 s measured) |
| `COMET_REQUEST_TIMEOUT` | `15m` | non-streaming |
| `COMET_STREAM_IDLE_TIMEOUT` | `5m` | cut a response when upstream sends nothing for this long after the headers (streaming and non-streaming) |
| `COMET_KEEPALIVE` | `25s` | SSE `: ping` at event boundaries; `0` disables |
| `COMET_STREAM_EARLY_COMMIT` | `20s` | streaming: send headers and keepalives if upstream headers take longer; `0` disables |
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
| `COMET_DOCX_TEXT` | `1` | Word attachments to plain text (Gemini, chat and messages) |
| `COMET_TOOL_RESULT_IMAGES` | `1` | Gemini: data URL images inside tool results become image parts |
| `COMET_IMAGE_SHRINK` | `1` | downscale images that Copilot would reject or that do not fit |
| `COMET_IMAGE_TRIM` | `1` | replace the oldest images when the body still does not fit |
| `COMET_IMAGE_CLEAN` | `1` | on an upstream 400, drop undecodable images and JPEG ICC profiles, then resend once |
| `COMET_IMAGE_MAX_SIDE` | `2048` | long side of a downscaled image, in pixels (256–8000) |
| `COMET_CHAT_UPSTREAM_MAX_BODY` | `5MiB` | Copilot's `/chat/completions` body limit (it answers 413 above it); Gemini requests count as chat |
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

## Optional features

Each feature has its own switch. A feature is on by default only when it is
deterministic, needs nothing outside the comet binary, and fixes something that
would otherwise fail. The other features are off.

| Feature | Switch | Default | Why |
|---|---|---|---|
| Context-length errors | `COMET_CONTEXT_ERRORS` | **on** | Copilot answers an over-long prompt with `model_max_prompt_tokens_exceeded`, which no client recognises. comet rewrites it as each protocol's own error so clients compact their history: `context_length_exceeded` (OpenAI, Codex), `prompt is too long: N tokens > M maximum` (Anthropic, Claude Code), and `The input token count (N) exceeds the maximum number of tokens allowed (M).` (Gemini). It is only a rewrite of an error, so there is no risk. |
| Word to text | `COMET_DOCX_TEXT` | **on** | A `.docx` attachment becomes a text block (paragraphs, tables, line breaks; at most 1 MiB). This applies to Gemini `inlineData` and downloaded `fileData`, chat `{"type":"file"}` parts with a data URL, and Anthropic `{"type":"document"}` blocks with a base64 source. Without it, Copilot rejects the file: `/v1/messages` answers 400 `media_type must be application/pdf`, and chat drops it to a placeholder. It is pure Go and has a zip-bomb guard. A file that cannot be read becomes a short note, and the request still goes through. PDFs and other types are left as they are. |
| Early commit | `COMET_STREAM_EARLY_COMMIT` | **on** (20s) | While a reasoning model thinks, Copilot may hold back the response headers (measured: 30 s for gpt-5.4-nano at high effort). Proxies in front of comet, such as Cloudflare at about 100 s, drop a connection that long without a byte. After 20 s without upstream headers, comet sends 200 and the stream headers itself, then keepalives. Nothing of the answer has been sent, so failover still works. If every attempt fails, the error arrives as the protocol's in-stream error instead of an HTTP status: `data: {"error":…}` (chat), `event: error` (messages), `response.failed` (Responses), or a Gemini error object. Type and code are kept, so context-length errors are still recognised. Requests that get headers within 20 s are not affected. |
| Tool-result images | `COMET_TOOL_RESULT_IMAGES` | **on** | Tools like Codex's `view_image` put screenshots in a Gemini `functionResponse` as `"data:image/png;base64,..."` strings. As text, a 3 MB screenshot counts as about 2 million tokens, and the model sees base64 instead of a picture. comet moves each data URL into a real image part and leaves `[image N attached]` in its place. This also covers data URLs inside a serialised JSON string. |
| Image shrink | `COMET_IMAGE_SHRINK` | **on** | Copilot's `/chat/completions` answers 413 to a body over 5 MiB, which a few screenshots reach; Gemini requests are translated to chat and share the limit. Claude models also reject an image over 10 MiB or with a side over 8000 px, on `/v1/messages` and on chat. comet downscales inline PNG, JPEG and GIF images to `COMET_IMAGE_MAX_SIDE` as JPEG (transparency becomes white) in those cases only; a request that fits is not touched. For the body limit, images under 200 KB are left alone and a result is kept only if it is smaller. Results are deterministic and cached by content hash, so the same history gives the same bytes on every turn and the prompt cache keeps its prefix. |
| Image trim | `COMET_IMAGE_TRIM` | **on** | If the chat body is still over the limit, the oldest images in the conversation are replaced by a text note, in batches of 5, so the set changes rarely as a session grows. System prompts are never touched. Without it, the request fails with 413 on every turn from then on. |
| Image clean | `COMET_IMAGE_CLEAN` | **on** | Every endpoint answers 400 to an image it cannot decode (truncated PNG, broken data), and such an image stays in the history, so every later turn fails too. On a 400 for a body with images, comet decodes them, replaces the ones that do not decode with a note, strips JPEG ICC profiles, and resends once. It costs nothing until such a 400 happens; if nothing needed cleaning, the 400 is returned as is. |
| Local context check | `COMET_CONTEXT_CHECK` | off | Rejects a request locally when the *estimated* prompt exceeds the catalog's `max_prompt_tokens`. Copilot already rejects real overruns in under a second, the estimate is approximate, and the catalog limit is not strict for every model (Claude accepted 180k tokens against a listed 128k). So this saves little and can reject valid requests. |
| Video frames | `COMET_VIDEO_FRAMES` | off | On the Gemini endpoint, `video/*` parts become 4x4 contact sheets of evenly spaced frames, at most `COMET_VIDEO_MAX_SHEETS` JPEGs, with a note saying audio is missing. It needs `ffmpeg` and `ffprobe` on the host and costs CPU. Playlists and concat scripts are refused, and ffmpeg may only read the local file. |
| Download `fileData` URLs | `COMET_FETCH_URLS` | off | `fileData` parts with an http(s) URL are downloaded and treated as inline data: images, video (with video frames), docx, and text/JSON. This makes comet fetch addresses chosen by clients, so it is opt-in. Private, loopback, link-local and CGNAT addresses are blocked at connect time (this also covers redirects and DNS rebinding). Limits: `COMET_FETCH_MAX_BYTES` per file, 10 files and 64 MiB per request. Query strings never appear in logs or notes. |
| Web search | `COMET_WEB_SEARCH` | off | See below. Each search is an extra Copilot request, which costs quota and time. |

### Web search

Copilot has no `googleSearch` tool. When search is on, a Gemini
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
