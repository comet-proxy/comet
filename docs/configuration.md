# Configuration

[中文](configuration.zh-CN.md) · [README](../README.md)

Everything is set with environment variables. The only flag is `-listen`, which
overrides `COMET_LISTEN`. There are no tokens or keys to configure: each client
sends its own GitHub token (see the README's "Tokens" section). Sizes accept `KiB`/`MiB`/`GiB` (`K`/`M`/`G` mean the same);
durations use Go syntax (`90s`, `15m`); switches take `1`/`true`/`yes`/`on` or
`0`/`false`/`no`/`off` (any case). At startup comet logs the optional
features that are on.

A value comet cannot parse is not taken as "off": comet logs a `config warning`
naming the variable and uses the default. At startup `comet serve` also warns
once for each `COMET_*` variable it does not know, such as a typo
(`COMET_KEEPALIVES`, with the closest known name) or a variable an older release
read. Warnings never stop comet, and are logged even with `COMET_LOG=off`: in the
log, and with `COMET_LOG_FILE` also on stderr, so they reach the journal under
systemd either way. Variable values are never repeated in an unknown-variable
warning.

## Variables

**Server**

| Variable | Default | |
|---|---|---|
| `COMET_LISTEN` | `127.0.0.1:8787` | ignored under systemd socket activation |
| `COMET_MODEL_MAP` | – | aliases, e.g. `gpt-4o=gpt-4.1,fast=claude-haiku-4.5`; not applied to `/v1/images/*` requests |

**Limits and timeouts**

| Variable | Default | |
|---|---|---|
| `COMET_MAX_BODY` | `16MiB` | per request (413 above it) |
| `COMET_BODY_BUDGET` | `128MiB` | total request bodies held in memory (503 when full). Shared by all accounts: one client sending many large bodies can fill it for everyone |
| `COMET_MAX_CONCURRENCY` | `512` | requests in flight (503 above it), all accounts together |
| `COMET_ACCOUNT_CONCURRENCY` | `0` | requests one account (one client token) may have in flight at once, so that one client cannot take every slot of `COMET_MAX_CONCURRENCY`; `0`: no limit. Worth setting when clients bring their own tokens; not when a gateway sends everyone's requests with one token. Above the limit the next request is answered 429 with `Retry-After: 1` in the protocol's rate-limit shape (OpenAI `rate_limit_exceeded`, Anthropic `rate_limit_error`, Gemini `RESOURCE_EXHAUSTED`), and takes no global slot. It caps concurrency only: no rate or quota. Covers the same requests as `COMET_MAX_CONCURRENCY` (the POST endpoints, Gemini's `generateContent` / `streamGenerateContent` / `countTokens`, `/v1/alpha/search`); a request counts until it ends, a whole stream included. A value at or above `COMET_MAX_CONCURRENCY` never applies. Each instance counts on its own, as it does for `COMET_MAX_CONCURRENCY`: with `comet@a` and `comet@b` on one socket an account can have up to twice this in flight, and more while `comet swap` lets the old pair drain. Refusals are counted as `account_conc_refused` in `/stats` features and `comet_feature_total`, per endpoint as status 429, and logged as an access line with `tries=0` and `err="account concurrency limit"`, which tells them from Copilot's own 429s |
| `COMET_UPSTREAM_CONNS` | `4` | HTTP/2 connections to Copilot that requests are spread over (at most 64). When a connection dies, every request on it fails at once; more connections make that fewer requests. `1`: all on one |
| `COMET_HEADER_TIMEOUT` | `10m` | streaming: wait for upstream headers (reasoning models can hold them back: 30 s measured for gpt-5.4-nano, over 5 min for Gemini thinking models under load) |
| `COMET_REQUEST_TIMEOUT` | `15m` | non-streaming |
| `COMET_STREAM_IDLE_TIMEOUT` | `5m` | cut a response when upstream sends nothing for this long after the headers (streaming and non-streaming); a cut stream ends with the protocol's error event |
| `COMET_KEEPALIVE` | `25s` | SSE `: ping` at event boundaries once the client has received nothing for this long, whatever upstream is sending (Gemini streams get an empty-text chunk or whitespace instead); `0` disables. Chat, Responses and messages streams hold their response headers for upstream's first bytes, at most this long after the request (and no longer than `COMET_STREAM_EARLY_COMMIT` when that is on), so that a stream upstream ends empty still gets an HTTP error; `0` sends them at once |
| `COMET_STREAM_EARLY_COMMIT` | `20s` | streaming: send headers and keepalives if upstream headers take longer; `0` disables |
| `COMET_DRAIN_IDLE` | `5s` (`15s` in `comet@.service`) | shutdown: answer requests on open keep-alive connections with `Connection: close` for up to this long, so clients retire them instead of racing a server-side close; ends early once no connection is idle. Only under socket activation (when comet owns the port it is cut to 1 s, because new connections are refused meanwhile) |
| `COMET_DRAIN_TIMEOUT` | `60s` (`10m` in `comet@.service`) | shutdown: wait this long for in-flight requests, then close them. With one instance, new connections queue for that time; with two (`comet swap`) the other instance serves them, so the wait can be long |

**Logging**

| Variable | Default | |
|---|---|---|
| `COMET_LOG` | `access` | `access`, `error` or `off` (logfmt). An access line has `status`, `tries`, `ttfb_ms` (upstream headers), `dur_ms`, bytes, and from the response `in_tok`, `out_tok`, `cached_tok`, `reason_tok` and `finish` (the finish / stop reason, e.g. `length`, `max_tokens`, `incomplete`, `MAX_TOKENS`), plus `max_out`, the output limit the request set. `finish` next to `max_out` shows whether an answer was cut at its limit; `/stats` counts those as `truncated_outputs`. A chat, Responses or messages stream that ended before its last event, so that comet added an error, has `cut` (`eof`, `reset`, `idle`, `no_events`); `/stats` counts those as `stream_cuts`. A Gemini stream with `COMET_STREAM_CONTINUE` on that broke has `cont` (stream continuation events). An upstream error has `gh_req`, GitHub's `X-Github-Request-Id`. A request comet refuses itself for `COMET_ACCOUNT_CONCURRENCY` has `status=429 tries=0 err="account concurrency limit"` |
| `COMET_LOG_FILE` | – | write logs to this file instead of stderr (stderr goes to journald under systemd) |
| `COMET_LOG_MAX_SIZE` | `64MiB` | rotate when the file would exceed this (minimum 1 MiB) |
| `COMET_LOG_MAX_FILES` | `5` | rotated files kept (`comet.log.1` … `.5`); older ones are deleted, so the logs never use more than about (files+1) x size. `SIGHUP` reopens the file for an external logrotate. With two instances (`comet@a`, `comet@b`) use the journal or a file per instance: two processes must not rotate the same file. |

**Diagnostics**

| Variable | Default | |
|---|---|---|
| `COMET_CAPTURE_DIR` | – (off) | save the body of requests Copilot rejects with a 4xx (not 401/402/403/429) as JSON files here, to replay failures. A relative path is resolved against systemd's `$STATE_DIRECTORY`, so `captures` lands in `/var/lib/comet/captures` (`/var/lib/comet-<instance>/captures` for `comet@`; before v0.7.3 it was `/var/lib/comet/<instance>/captures`, which is left in place) |
| `COMET_SHARED_DIR` | – (off; `/run/comet` in the systemd units) | directory where instances share each token's Copilot credential and model list, so a new or restarted instance does not fetch them again. Each file is named by a hash of the GitHub token and sealed (AES-256-GCM) with a key derived from it; entries no instance has rewritten for 2 h are deleted (refreshes rewrite the ones in use). Shrunk images are shared there too (see Image shrink). Put it on tmpfs, readable only by comet's user |
| `COMET_CAPTURE_PER_HOUR` | `2` | files per hour per kind of failure (upstream model, status, error message with numbers masked) |
| `COMET_CAPTURE_MAX_FILES` | `200` | the oldest files are deleted beyond this |
| `COMET_CAPTURE_MAX_SIZE` | `256MiB` | and beyond this total size |

**Request handling**

| Variable | Default | |
|---|---|---|
| `COMET_STRIP_PARTS` | `1` | replace content parts Copilot rejects (audio, files) with a placeholder; `0` returns a 400 |
| `COMET_STRIP_STALE_REASONING` | `1` | Responses: retry without stale `encrypted_content` |
| `COMET_PIN_ITEM_IDS` | `1` | Responses: keep response and output item ids consistent in streams, including the final snapshot |
| `COMET_CONTEXT_ERRORS` | `1` | rewrite Copilot's over-limit error per protocol |
| `COMET_CONTEXT_CHECK` | `0` | reject locally when the estimated prompt exceeds the catalog limit |
| `COMET_DOCX_TEXT` | `1` | Word attachments to plain text (Gemini, chat and messages) |
| `COMET_TOOL_RESULT_IMAGES` | `1` | Gemini: data URL images inside tool results become image parts |
| `COMET_IMAGE_SHRINK` | `1` | downscale images that Copilot would reject or that do not fit |
| `COMET_IMAGE_TRIM` | `1` | replace the oldest images when the body still does not fit |
| `COMET_IMAGE_CLEAN` | `1` | on an upstream 400, drop undecodable images and JPEG ICC profiles, then resend once |
| `COMET_IMAGE_MAX_SIDE` | `2048` | long side of a downscaled image, in pixels (256–8000) |
| `COMET_DJPEG` / `COMET_CJPEG` | `djpeg` / `cjpeg` | libjpeg-turbo's tools (Debian/Ubuntu `libjpeg-turbo-progs`, Homebrew `jpeg-turbo`). When found and working, images are decoded and encoded by them in child processes, at a third to a half of the CPU of Go's decoder; otherwise, or when one fails on an image, comet shrinks in Go. `off` disables them. Not used on Windows or in the container image |
| `COMET_CHAT_UPSTREAM_MAX_BODY` | `5MiB` | Copilot's `/chat/completions` body limit (it answers 413 above it); Gemini requests count as chat |
| `COMET_VIDEO_FRAMES` | `0` | Gemini: video to contact sheets (needs ffmpeg) |
| `COMET_FFMPEG`, `COMET_FFPROBE` | `ffmpeg`, `ffprobe` | paths of the binaries |
| `COMET_VIDEO_MAX_SHEETS` | `4` | contact sheets per video (16 frames each) |
| `COMET_FETCH_URLS` | `0` | Gemini: download `fileData` http(s) URLs (public addresses only) |
| `COMET_FETCH_MAX_BYTES` | `20MiB` | per downloaded file |
| `COMET_SVG_RENDER` | `0` | Gemini: render SVG images that are not sent as text to PNG (needs ffmpeg with librsvg) |

**Web search**

| Variable | Default | |
|---|---|---|
| `COMET_WEB_SEARCH` | `0` | emulate `googleSearch` on the Gemini endpoint and serve `/v1/alpha/search` |
| `COMET_SEARCH_MODEL` | `gpt-6-luna` | Copilot model that runs the search (needs `/responses`) |
| `COMET_SEARCH_MAX_ROUNDS` | `2` | search rounds per request; the last one tells the model to answer |
| `COMET_SEARCH_TIMEOUT` | `60s` | per search |
| `COMET_SEARCH_CONTEXT_SIZE` | `low` | `web_search` `search_context_size`: `low`, `medium` or `high` |
| `COMET_SEARCH_REASONING_EFFORT` | `low` | search model's reasoning effort |

**Stream continuation**

| Variable | Default | |
|---|---|---|
| `COMET_STREAM_CONTINUE` | `0` | Gemini: when Copilot cuts a stream after text went out, continue it in the same client stream (see below) |
| `COMET_STREAM_CONTINUE_MODELS` | `gemini-4-carbon,gemini-4-neon,gemini-4-hydrogen` | upstream models it is on for, comma separated; `*` for all |
| `COMET_STREAM_CONTINUE_MAX_AGE` | `25m` | no continuation for a stream older than this; `0`: no limit |
| `COMET_STREAM_CONTINUE_MAX_BODY` | `2MiB` | no continuation for a larger translated request body (it is held, against `COMET_BODY_BUDGET`, for the whole stream) |
| `COMET_STREAM_CONTINUE_BUDGET` | `COMET_BODY_BUDGET`/4 | request body bytes all streams together may hold for continuation; a stream that would go over it is not continued |

**Upstream identity** (override when the built-in values age)

| Variable | Default | |
|---|---|---|
| `COMET_USER_AGENT` | Copilot CLI user agent (`copilot/1.0.123 ...`) | setting it pins the whole UA and turns off the version auto-update |
| `COMET_CLIENT_AUTOUPDATE` | `1` | follow the Copilot CLI's stable releases in the UA's version and in `X-GitHub-Api-Version` (see below); `0` pins the built-in ones |
| `COMET_CLIENT_IDENTITY_URL` | `https://raw.githubusercontent.com/comet-proxy/comet/client-identity/client-identity.json` | the published, smoke-tested client identity (see below); empty or `off` turns it off |
| `COMET_NPM_REGISTRY` | `https://registry.npmjs.org` | registry asked for the CLI version when the identity file is off, or has failed 7 days in a row (a mirror) |
| `COMET_INTEGRATION_ID` | `copilot-developer-cli` | any other value turns the client identity auto-update off (see below) |
| `COMET_API_VERSION` | `2026-09-21` | `X-GitHub-Api-Version`; setting it pins it (the UA can still follow) |
| `COMET_EDITOR_VERSION` | `vscode/1.104.1` | `Editor-Version` of the token exchange and `copilot_internal/user` |
| `COMET_EDITOR_PLUGIN_VERSION` | `copilot-chat/0.31.2` | `Editor-Plugin-Version` of the same |
| `COMET_GITHUB_USER_AGENT` | `GitHubCopilotChat/0.31.2` | `User-Agent` of the same |
| `COMET_GITHUB_API_VERSION` | `2025-05-01` | `X-GitHub-Api-Version` of the same |
| `COMET_API_BASE` | – | force the Copilot API base instead of each account's `endpoints.api` |
| `COMET_GITHUB_API` | `https://api.github.com` | token exchange and account info |
| `COMET_UPDATE_CHECK` | `1` | at startup, look up the latest release and log `update available` if it is newer (see below); `0` turns it off |
| `HTTPS_PROXY`, `GOMEMLIMIT` | | standard (`HTTPS_PROXY` is not used for `fileData` downloads) |

**install.sh**

| Variable | Default | |
|---|---|---|
| `COMET_VERSION` | latest release | same as `--version` |
| `COMET_INSTALL_DIR` | `/usr/local/bin` | same as `--dir` |
| `COMET_DOWNLOAD_BASE` | GitHub releases | mirror for the release assets |
| `COMET_RAW_BASE` | raw.githubusercontent.com | mirror for the systemd unit files |
| `COMET_NO_SWAP` | `0` | same as `--no-swap`: do not swap a running `comet@a` / `comet@b` onto the new binary |

`comet update` reads `COMET_DOWNLOAD_BASE` too.

At startup comet logs its version and, in the background, looks up the latest release at `COMET_DOWNLOAD_BASE` (through `HTTPS_PROXY` if set). If a newer one exists it logs `update available` with the command to run; the check never delays or affects serving. This means every start sends one request to github.com (or your mirror), which sees the host's IP address; nothing else is sent. Set `COMET_UPDATE_CHECK=0` to turn it off.

The Copilot CLI version in the user agent and the `X-GitHub-Api-Version` the CLI sends age between comet releases, so by default comet follows them. The API version is not published anywhere, so a daily workflow in comet's repository reads it out of each stable CLI release, tests the pair against Copilot, and publishes it as `client-identity.json` (`COMET_CLIENT_IDENTITY_URL`). About 30 s after start and then daily comet fetches that file (through `HTTPS_PROXY` if set). The file is authoritative: if it is valid (the version a plain `X.Y.Z` without leading zeros, of the same major version; the API version a real `YYYY-MM-DD` date not in the future) comet uses its values even when they are lower than the ones in use, so a bad identity can be rolled back, but never below the built-in values. Both change together. If the file names an integration id other than `copilot-developer-cli`, nothing from it is used (that needs a comet release) and a warning is logged once. If the file's `verified_at` is more than 21 days old, it is still used and `client identity is stale` is logged once (the publishing workflow may have stopped). A failed check is logged and changes nothing. Only when the file has failed on 7 daily checks in a row does comet fall back to the `latest` dist-tag of `@github/copilot` on `COMET_NPM_REGISTRY`, for the UA's version only and only forward: that version has not been smoke-tested. With the identity file off (`COMET_CLIENT_IDENTITY_URL=off`) npm is the source. With `COMET_SHARED_DIR` what was learned is kept there (`client-identity.json`, with its source), so restarted instances and the other instance use it too: values from the identity file are followed like the file itself (a rollback included), each time they change there (an instance falling back to npm is then moved forward again by npm in the same check if npm has a newer version, so for it a rollback goes only as far back as npm's version); a version from npm is taken only by an instance that would ask npm itself (identity file off, or failing for 7 checks in a row), only forward, and never replaces the identity file's values there. Changes are logged as `client version` and `api version`; `/stats` shows the UA, the API version and where each came from (`default`, `env`, `identity`, `auto` for npm, or `shared`). `COMET_USER_AGENT` pins the UA and `COMET_API_VERSION` the API version, each on its own; `COMET_CLIENT_AUTOUPDATE=0` pins both to the built-in values and sends no checks, and so does a custom `COMET_INTEGRATION_ID` (the published identity is the CLI's, tested with the default id). The GitHub-side identity is never updated automatically.

## Optional features

Each feature has its own switch. A feature is on by default only when it is
deterministic, needs nothing outside the comet binary, and fixes something that
would otherwise fail. The other features are off.

| Feature | Switch | Default | Why |
|---|---|---|---|
| Context-length errors | `COMET_CONTEXT_ERRORS` | **on** | Copilot answers an over-long prompt with `model_max_prompt_tokens_exceeded`, which no client recognises. comet rewrites it as each protocol's own error so clients compact their history: `context_length_exceeded` (OpenAI, Codex), `prompt is too long: N tokens > M maximum` (Anthropic, Claude Code), and `The input token count (N) exceeds the maximum number of tokens allowed (M).` (Gemini). It is only a rewrite of an error, so there is no risk. |
| Word to text | `COMET_DOCX_TEXT` | **on** | A `.docx` attachment becomes a text block (paragraphs, tables, line breaks; at most 1 MiB). This applies to Gemini `inlineData` and downloaded `fileData`, chat `{"type":"file"}` parts with a data URL, and Anthropic `{"type":"document"}` blocks with a base64 source. Without it, Copilot rejects the file: `/v1/messages` answers 400 `media_type must be application/pdf`, and chat drops it to a placeholder. It is pure Go and has a zip-bomb guard. The main document part is found through the package relationships, so files whose body is not at `word/document.xml` also work. A file that cannot be read becomes a short note, and the request still goes through; the log records its size and file signature (for example `D0CF11E0` for a legacy `.doc` or an encrypted file), never its content. PDFs and other types are left as they are. |
| Early commit | `COMET_STREAM_EARLY_COMMIT` | **on** (20s) | While a reasoning model thinks, Copilot may hold back the response headers (measured: 30 s for gpt-5.4-nano at high effort). Proxies in front of comet, such as Cloudflare at about 100 s, drop a connection that long without a byte. After 20 s without upstream headers, comet sends 200 and the stream headers itself, then keepalives. Nothing of the answer has been sent, so retries still work. If the request fails, the error arrives as the protocol's in-stream error instead of an HTTP status: `data: {"error":…}` (chat), `event: error` (messages), `response.failed` (Responses), or a Gemini error object. Type and code are kept, so context-length errors are still recognised. Requests that get headers within 20 s are not affected. |
| Tool-result images | `COMET_TOOL_RESULT_IMAGES` | **on** | Tools like Codex's `view_image` put screenshots in a Gemini `functionResponse` as `"data:image/png;base64,..."` strings. As text, a 3 MB screenshot counts as about 2 million tokens, and the model sees base64 instead of a picture. comet moves each data URL into a real image part and leaves `[image N attached]` in its place. This also covers data URLs inside a serialised JSON string. |
| Image shrink | `COMET_IMAGE_SHRINK` | **on** | Copilot's `/chat/completions` answers 413 to a body over 5 MiB, which a few screenshots reach; Gemini requests are translated to chat and share the limit. Claude models also reject an image over 10 MiB or with a side over 8000 px, on `/v1/messages` and on chat. comet downscales inline PNG, JPEG and GIF images to `COMET_IMAGE_MAX_SIDE` as JPEG (transparency becomes white) in those cases only; a request that fits is not touched. For the body limit, images under 200 KB are left alone and a result is kept only if it is smaller. Results are deterministic and cached by content hash, so the same history gives the same bytes on every turn and the prompt cache keeps its prefix. With `COMET_SHARED_DIR` the instances share the results (`img/`, unused entries go after 1 h, 64 MiB at most: on tmpfs the files count against the writing instance's memory limit), each file named by a hash of the image and sealed with a key derived from it. |
| Image trim | `COMET_IMAGE_TRIM` | **on** | If the chat body is still over the limit, the oldest images in the conversation are replaced by a text note, in batches of 5, so the set changes rarely as a session grows. System prompts are never touched. Without it, the request fails with 413 on every turn from then on. |
| Image clean | `COMET_IMAGE_CLEAN` | **on** | Every endpoint answers 400 to an image it cannot decode (truncated PNG, broken data), and such an image stays in the history, so every later turn fails too. On a 400 for a body with images, comet decodes them, replaces the ones that do not decode with a note, strips JPEG ICC profiles, and resends once. It costs nothing until such a 400 happens; if nothing needed cleaning, the 400 is returned as is. |
| Local context check | `COMET_CONTEXT_CHECK` | off | Rejects a request locally when the *estimated* prompt exceeds the catalog's `max_prompt_tokens`. Copilot already rejects real overruns in under a second, the estimate is approximate, and the catalog limit is not strict for every model (Claude accepted 180k tokens against a listed 128k). So this saves little and can reject valid requests. |
| Video frames | `COMET_VIDEO_FRAMES` | off | On the Gemini endpoint, `video/*` parts become 4x4 contact sheets of evenly spaced frames, at most `COMET_VIDEO_MAX_SHEETS` JPEGs, with a note saying audio is missing. It needs `ffmpeg` and `ffprobe` on the host and costs CPU. Playlists and concat scripts are refused, and ffmpeg may only read the local file. |
| SVG images | always / `COMET_SVG_RENDER` | text on / render off | Copilot takes raster images only, so on the Gemini endpoint an `image/svg+xml` part (inline, in a tool result, or downloaded) is never sent as an image. A small SVG (up to 32 KiB, UTF-8, no embedded raster images, not mostly path data) is sent as its markup, which models read well. With `COMET_SVG_RENDER` any other SVG is rendered to a PNG with ffmpeg's librsvg decoder, on white, long side 1024 px with the aspect of its `viewBox` (or absolute `width`/`height`). Each render runs under a 1.2 GB address-space limit and a 10 s timeout, at most 2 at once and 15 s per request, so filter chains or huge embedded images fail fast instead of taking gigabytes; external references (files, URLs) are not loaded. An SVG that is neither is handled like other unsupported content (a note with `COMET_STRIP_PARTS`). |
| Download `fileData` URLs | `COMET_FETCH_URLS` | off | `fileData` parts with an http(s) URL are downloaded and treated as inline data: images, video (with video frames), docx, and text/JSON. This makes comet fetch addresses chosen by clients, so it is opt-in. Private, loopback, link-local and CGNAT addresses are blocked at connect time (this also covers redirects and DNS rebinding). Limits: `COMET_FETCH_MAX_BYTES` per file, 10 files and 64 MiB per request. Query strings never appear in logs or notes. |
| Web search | `COMET_WEB_SEARCH` | off | See below. Each search is an extra Copilot request, which costs quota and time. |
| Stream continuation | `COMET_STREAM_CONTINUE` | off | See below. Holds each eligible request body for the whole stream, and a continuation is an extra Copilot request. |
| Failed-request capture | `COMET_CAPTURE_DIR` | off | The files hold whole prompts, which may be private, so writing them to disk is your call. Request headers (API keys, tokens) and query strings are never saved. Samples are rate-limited per kind of failure, so a client retrying a broken request in a loop leaves a few files, and the directory is capped by count and size. Work happens only on the failure path, in a background writer; a full queue drops the sample. For Gemini requests the saved body is the translated chat request, which is what Copilot rejected. Multipart image edits are not captured (the files are JSON). |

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

### Stream continuation

Copilot resets long Gemini streams (HTTP/2 `RST_STREAM CANCEL`), and connections
to it are sometimes lost mid-stream. Measured on one production deployment
(2026-12-15): the cuts come about 10 min 31 s after the request
starts, all within tens of milliseconds of that, and are not documented. The client
had then received about 10 minutes and about 14k tokens of answer, and got an
error instead of the rest. With `COMET_STREAM_CONTINUE=1`, comet sends the request
again with the text already sent as a trailing assistant message (a prefill), and
splices what the model writes next into the same stream: the client sees one
uninterrupted answer.

- **Measured** (the same algorithm on that deployment, first hour): every cut stream
  with visible text was rescued, none failed. The continuation started streaming
  6 to 26 s after the cut (at most 57 s), so the client waits seconds more instead
  of retrying for another 10 minutes.
- **Cost.** Without it the client redoes the whole request: the first attempt's
  prompt (about 87k tokens on average in that sample) and the about 14k output
  tokens already generated are wasted, and regenerating about 19k tokens takes
  about 10 minutes again, so the retry is likely cut too. With it, only the rest of
  the output (about 5k tokens) is generated. The extra cost is sending the prompt
  plus the sent text once more as input, once per continuation.
- **Billing.** The client is billed as for one uninterrupted request: the cut
  stream reports no usage, and the continuation's is rewritten with estimated
  counts (prompt minus a high estimate of the prefill, cached capped at that,
  candidates a low estimate of the text sent before plus the continuation's own).
  The continuation's `maxOutputTokens` is reduced by a low estimate of what was
  sent, but not below 1024, so the whole answer can run somewhat past the
  client's `maxOutputTokens`.
- **Function calls.** A stream that had sent complete function calls and then broke
  (a Copilot cut, or nothing for `COMET_STREAM_IDLE_TIMEOUT` after the calls) now
  ends as a normal completed turn (`finishReason` `STOP`) instead of an error. A
  call not yet complete is dropped.
- **The seam.** The prefill stops at the last word boundary; the model must write
  the rest of that word again, which comet checks and drops. When it rephrases
  instead (about 7 of 18 attempts in that sample), one more continuation is sent
  with the whole text as the prefill; all of those completed the answer. A
  continuation that starts the answer again, or ends without adding anything, is
  not used: the client gets the original error.
- **Why in comet.** No extra hop or latency, and every comet client benefits.

Continuation reasoning is not forwarded; `responseId` and `modelVersion` stay those
of the first stream. Not continued: structured output (`responseMimeType` JSON),
web search requests, non-streaming requests, models outside
`COMET_STREAM_CONTINUE_MODELS` (the default lists the ones prefill continuation was
verified on), streams older than `COMET_STREAM_CONTINUE_MAX_AGE`, a client that is
gone, more than 2 cuts per request, and bodies over `COMET_STREAM_CONTINUE_BUDGET`.
No new continuation starts while comet drains for shutdown; a continued stream
lives longer than one request, so `COMET_DRAIN_TIMEOUT` should cover
`COMET_STREAM_CONTINUE_MAX_AGE` if such streams are to finish. Continuation requests are agent turns
(`X-Initiator: agent`). Chat and messages streams are not continued: there is no
evidence that Copilot cuts them or that a prefill works there. The access line has
`cont` (what happened, e.g. `joined_overlap`, `mismatch,joined_exact`,
`fn_call_end`, `restart`, `empty`, `limit`, `model`, `budget`), and `/stats` `stream_continue` counts
the same events (`sent` for each continuation request).

## Monitoring

`GET /stats` (JSON) and `GET /metrics` (Prometheus text format 0.0.4) need no
token and show no per-account data. They show the same figures: the runtime ones
come from one sample, taken without stopping the world and kept for a second, so
polling either often costs little and the two agree. Where a figure means exactly
what a metric of the standard Prometheus Go and process collectors means, it has
that metric's name, so their dashboards work; the others are named `comet_`.
"No limit" (`-1` in `/stats`) is `+Inf` in `/metrics`. There are no latency
histograms: the access log has `ttfb_ms` and `dur_ms`.

| Metric | Type | `/stats` | Meaning |
|---|---|---|---|
| `comet_requests_total{endpoint,status}` | counter | `requests` | requests answered |
| `comet_upstream_attempts_total{result}` | counter | `attempts` | requests sent upstream |
| `comet_retries_total` | counter | `retries` | tries past the first, same account |
| `comet_token_refresh_total{result}` | counter | `token_refresh` | Copilot token exchanges |
| `comet_stream_cuts_total{endpoint,reason}` | counter | `stream_cuts` | streams that ended before their last event |
| `comet_stream_continue_total{endpoint,event}` | counter | `stream_continue` | stream continuation events |
| `comet_stream_bytes_total` | counter | `stream_bytes` | streamed bytes relayed |
| `comet_feature_total{event}` | counter | `features` | optional-feature events |
| `comet_inflight`, `comet_accounts`, `comet_body_budget_bytes` | gauge | `inflight`, `accounts`, `body_budget_use` | requests being served; client accounts cached; request body bytes held |
| `comet_tool_schema_cache_{hits,misses,evictions}_total` | counter | `tool_schema_cache` | Gemini tool schema cache |
| `comet_tool_schema_cache_entries`, `comet_tool_schema_cache_bytes` | gauge | `tool_schema_cache` | its size |
| `comet_build_info{version}` | gauge (1) | `version` | |
| `comet_client_info{user_agent,version,source,api_version,api_source,auto_update}` | gauge (1) | `client` | the Copilot CLI identity in use |
| `go_info{version}` | gauge (1) | `runtime.go_version` | |
| `go_goroutines`, `go_sched_gomaxprocs_threads` | gauge | `runtime.goroutines`, `gomaxprocs` | |
| `go_gc_gogc_percent`, `go_gc_gomemlimit_bytes` | gauge | `gogc_percent`, `gomemlimit_bytes` | `+Inf`: GC off, no limit |
| `go_memstats_heap_alloc_bytes`, `_heap_inuse_bytes`, `_heap_objects`, `_next_gc_bytes`, `_sys_bytes` | gauge | `heap_objects_bytes` (`heap_alloc`), `heap_inuse_bytes`, `heap_objects`, `heap_goal_bytes`, `memory_total_bytes` (`sys`) | |
| `go_memstats_alloc_bytes_total`, `go_memstats_mallocs_total` | counter | `alloc_bytes_total`, `alloc_objects_total` | |
| `go_gc_heap_live_bytes` | gauge | `heap_live_bytes` | |
| `go_gc_duration_seconds` | summary | `gc_pause_seconds`, `gc_cycles` | quantiles 0.5, 0.9, 0.99, 1 of single GC pauses since the start; `_count` is GC cycles, `_sum` the pauses' total, estimated from the runtime's histogram |
| `go_memstats_gc_cpu_fraction`, `comet_gc_cpu_busy_ratio` | gauge | `gc_cpu_fraction`, `gc_cpu_fraction_busy` | GC share of the CPU time available; of the CPU time used |
| `process_start_time_seconds` | gauge | `uptime_seconds` | |
| `process_open_fds`, `process_max_fds` | gauge | `open_fds`, `fd_limit` | Linux only; `process_open_fds` is left out when it could not be counted |

Not in `/metrics`: `alloc_bytes_per_second` and `alloc_rate_seconds` (use
`rate(go_memstats_alloc_bytes_total[…])`), `sample_age_seconds`, and the top-level
`goroutines` (read at the poll; `go_goroutines` is the sampled one).
