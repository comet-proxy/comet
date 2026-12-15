# comet

A GitHub Copilot reverse proxy. It exposes Copilot as OpenAI-, Anthropic- and
Gemini-compatible APIs from a single static binary. Each client brings its own
GitHub token, and comet uses that token's Copilot subscription.

[中文说明](README.zh-CN.md) · [Configuration](docs/configuration.md) · [Architecture (DESIGN.md)](DESIGN.md)

## Highlights

- **Every major client protocol.** OpenAI chat, Responses and Anthropic Messages
  pass straight through. The Gemini API (`generateContent`, streaming,
  `countTokens`) is translated, so gemini-cli and the google-genai SDKs work
  against Copilot's Gemini, Claude and GPT-4-class models.
- **Gemini done properly.** `thoughtSignature` round-trips through Copilot's
  `reasoning_opaque`. Tool-call
  history is repaired: ids are generated, results are paired with their calls, and
  unanswered calls get placeholders. Tool schemas are cleaned into shapes Copilot's
  Gemini models accept, and unsafe function names are renamed and restored.
  Structured JSON output works even though Copilot ignores `response_format` for
  Gemini.
- **Web search for any model** *(opt-in)*. `googleSearch` runs through Copilot's
  own Responses `web_search` in hidden rounds inside one stream, with
  `groundingMetadata` sources. The same search also serves Codex's
  `/v1/alpha/search`.
- **Slow reasoning behind a proxy.** Copilot can hold back response headers while a
  model thinks (30 s measured). After 20 s comet sends the headers and keepalives
  itself, so Cloudflare-style proxies do not cut the stream, and retries still work.
- **Images that would fail.** Copilot's chat endpoint rejects bodies over 5 MiB, Claude
  rejects images over 10 MiB or 8000 px, and a corrupt image fails every later turn.
  comet downscales, trims the oldest images, or drops broken ones, but only when the
  request would otherwise fail, and the result is the same on every turn.
- **Attachments Copilot can't read.** Word `.docx` files become text on the Gemini,
  chat and messages endpoints, and small SVG images become text on the Gemini
  endpoint. *(Opt-in:)* videos become frame contact sheets, other SVGs are rendered
  to PNG, and `fileData` URLs are downloaded with an SSRF guard.
- **Context errors clients understand.** Copilot's over-limit error is rewritten into
  each protocol's own form (`context_length_exceeded`, `prompt is too long`,
  Gemini's token-count error), so Codex, Claude Code and gemini-cli compact their
  history instead of failing.
- **Each client brings its own token.** The client sends its GitHub token as the
  API key, and comet uses that account for the request. comet stores no tokens and
  has no authentication of its own: GitHub decides. OAuth (`gho_`, `ghu_`) and
  fine-grained PAT (`github_pat_`) tokens both work.
- **Two instances that keep each other up.** `install.sh --systemd` runs two
  instances on one socket. When one crashes or hangs (a systemd watchdog catches
  a stuck process and dumps its goroutines), the other keeps serving while
  systemd restarts it. Measured under load with `kill -9` and with `SIGSTOP`:
  2116 requests, none failed. The instances share each token's Copilot
  credential and model list through a tmpfs directory, sealed with that token.
- **Upgrades that drop nothing.** `comet update` downloads and verifies a release,
  then `comet swap` starts a new pair of instances on it and lets the old pair
  finish its streams. Measured: the swap took 0.6 s, 1009 requests during it,
  none failed, and the new instances answered their first request in 3 ms from
  the shared cache (1 s without it).
- **Little to configure.** A listen address is enough. Every optional
  feature has its own switch; see [docs/configuration.md](docs/configuration.md).

## Performance

| | |
|---|---|
| Binary | one static file, 7.8 MB (3.3 MB compressed); no libc, no runtime dependencies |
| Memory | about 14 MB RSS when idle. A soak test with 200 concurrent streams peaks at 55 MiB heap, and that figure includes the fake upstream and the client running in the same process |
| Request scanning | about 29 GB/s at best (a 5 MB body that is mostly one base64 image); about 1.9–8.1 GB/s on real-shaped 5 MB conversations (1.9–2.4 with tool history, 8.1 for plain text). 1 allocation per request. Bodies are scanned at the byte level and never fully decoded; edits splice byte spans, in place when they fit |
| Proxy overhead | about 0.5 ms of CPU per request for client, comet and upstream together, in the end-to-end benchmark (a small streaming chat request over loopback HTTP, all three in one process, 16 requests in flight per core). That is a throughput figure and it grows with cores: one request completes every 0.52–0.55 ms on 1 core, 0.29–0.32 ms on 2, 0.17–0.18 ms on 4. comet's own share is below the 0.5 ms |
| Gemini translation | about 4.2 GB/s for request translation at best (a 5 MB body that is mostly one inline image), about 0.17 GB/s for tool history with large structured tool results; 0 allocations per streamed text event when converting the response |
| Streaming | responses are flushed as they arrive. Upstream uses HTTP/2 keep-alive without compression; keepalive pings are sent only at event boundaries. A chat, Responses or messages stream upstream cuts short ends with the protocol's error event (or an HTTP error if nothing was sent yet), not with a clean end the client would take for a complete answer. Exceptions: a chat stream asking for several choices counts as complete once any choice has a finish reason, and the end is judged from line starts and the last 2 KiB, so an unusually shaped last event may be taken as complete. Gemini streams have their own end handling |
| Memory safety | a global budget for request bodies, pooled buffers, a concurrency cap (and one per account, so one client cannot take every slot), and size limits on every download, video and attachment |

Run them yourself with `go test -run '^$' -bench . ./...` and `scripts/soak.sh`.

## Quick start

```sh
curl -fsSL https://raw.githubusercontent.com/comet-proxy/comet/main/install.sh | sh
# options: sh -s -- --version v0.7.3 --dir ~/.local/bin --systemd [--single]
# or from source: go install github.com/comet-proxy/comet/cmd/comet@latest

comet                # listens on 127.0.0.1:8787 (COMET_LISTEN=0.0.0.0:8787 for all interfaces)
```

Point clients at it, with a GitHub token as the API key:

```sh
# OpenAI-style clients (chat / responses)
export OPENAI_BASE_URL=http://127.0.0.1:8787/v1 OPENAI_API_KEY=gho_xxx
# Claude Code
export ANTHROPIC_BASE_URL=http://127.0.0.1:8787 ANTHROPIC_AUTH_TOKEN=gho_xxx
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
| `POST /v1/images/generations` | `/v1/images/generations` | passthrough (gpt-image models); no streaming: Copilot answers `stream:true` with 400 |
| `POST /v1/images/edits` | `/v1/images/edits` | passthrough, multipart body and boundary unchanged; a body over `COMET_MAX_BODY` (16 MB) gets 413; `/v1/images/variations` answers 404 |
| `GET /v1/models` | `/models` | the token's own catalog, cached |
| `POST /v1beta/models/{m}:generateContent` | `/chat/completions` | Gemini API, translated (see below) |
| `POST /v1beta/models/{m}:streamGenerateContent` | `/chat/completions` | `?alt=sse` or the JSON-array stream |
| `POST /v1beta/models/{m}:countTokens` | — | local estimate |
| `GET /v1beta/models[/{m}]` | — | Gemini-shaped list of chat-capable models |
| `GET /copilot_internal/user` | GitHub `/copilot_internal/user` | the token's plan, quotas and endpoints, as GitHub answers; `Authorization: token …` also accepted |
| `GET /healthz` | — | no token; 200, or 503 while shutting down |
| `POST /v1/alpha/search` | `/responses` + `web_search` | Codex web search; only with `COMET_WEB_SEARCH=1` |
| `GET /stats`, `GET /metrics` | — | JSON / Prometheus text, the same figures (runtime, GC, open fds, counters); no token, no per-account data; see [Monitoring](docs/configuration.md#monitoring) |

Every path also works without the `/v1` prefix; Gemini paths also work under `/v1/`.
Apart from the Gemini API, comet does not translate between protocols. Copilot serves each model on specific endpoints: GPT models on
`/responses`, Claude models on `/v1/messages`. If a model is called through the
wrong endpoint, comet returns a 400 that names the right one. A model that the
token's catalog does not list gets a 404 in the SDK's own shape (`model_not_found`,
`not_found_error`, or Gemini's `NOT_FOUND`).

## Gemini API

Point Gemini clients at `http://host:8787`. The GitHub token goes in
`x-goog-api-key`, in `?key=`, or in any of the usual headers. Requests are translated to Copilot's
`/chat/completions`; streaming works in both SSE (`alt=sse`) and JSON-array form.
DESIGN.md section 11 has the full mapping.

- Any model that Copilot serves on chat works. Models served only on `/responses`
  (GPT-5 family) get a 400.
- Not supported: `cachedContent` (Copilot caches prompts implicitly), built-in
  tools other than `googleSearch`, `candidateCount` > 1, and image or audio output.
  PDF and audio parts become a text placeholder; with `COMET_STRIP_PARTS=0` they
  return a 400 instead.
- Errors use Gemini's shape. A 402 (quota exhausted) is reported as 429
  `RESOURCE_EXHAUSTED`.
- Copilot cuts long Gemini streams at about 10.5 minutes. With
  `COMET_STREAM_CONTINUE=1` comet asks the model to continue from the text already
  sent and splices the rest into the same stream, billed as one request
  ([details](docs/configuration.md#stream-continuation)).

## Tokens

Clients send a GitHub token wherever their SDK puts the API key:
`Authorization: Bearer`, `x-api-key` or `api-key`, and on Gemini paths also
`x-goog-api-key` or `?key=`. If a client sends several, comet uses the first one
that looks like a GitHub token. comet has no keys of its own and checks nothing
itself:

- no GitHub token in the request: 401;
- every token is first used as is, the way Copilot's own CLI does:
  `copilot_internal/user` confirms the subscription and names the account's
  `endpoints.api`, and the token is the bearer. This covers fine-grained PATs
  (`github_pat_`) and OAuth tokens from any app, the GitHub CLI's
  (`gh auth token`) included;
- an OAuth token (`gho_`, `ghu_`) that Copilot refuses as a bearer (401) is
  exchanged for a short-lived Copilot token instead, which is renewed before it
  expires;
- a token GitHub refuses, or an account without Copilot: 401.

The first request with a new token waits for its credential and the account's
model list. After that both are cached in memory, and dropped after an hour
without use. Under systemd the instances also share them in `/run/comet`
(tmpfs; `COMET_SHARED_DIR`), each file named by a hash of the GitHub token and
sealed with a key derived from it, so it is useless without the token itself.
When the token is the bearer, it is in there too, sealed with a key derived from
itself; it is written nowhere else, and never logged.

Each request goes to its own token's account only, so there is no failover.
Copilot's errors (402 quota, 429 with `Retry-After`, 5xx) go back to the client.
comet's own limits answer too: 503 when the server is full
(`COMET_MAX_CONCURRENCY`, `COMET_BODY_BUDGET`), and, if
`COMET_ACCOUNT_CONCURRENCY` is set (off by default), 429 with `Retry-After: 1`
when one token already has that many requests in progress; the access log tells that 429 from Copilot's (`tries=0`).
comet retries on the same account in five cases: an OAuth 401 (it switches to,
or repeats, the exchange first), a stale encrypted reasoning item, a 400 caused
by an image, a connection that broke before any response headers, and a 502,
503 or 504 from GitHub's frontend (an HTML or plain-text body, not Copilot's
JSON error). If that fails again, the client gets a short fixed message with
the same status instead of GitHub's HTML page.
comet sends `X-Initiator: agent` when the last turn is a tool result rather than
user input, matching what Copilot's own clients send.

Anyone who can reach comet can use it with their own token, and with features
like `COMET_FETCH_URLS` they make comet fetch URLs on their behalf. Expose it
only to clients you trust, or behind a proxy that authenticates them.

## Configuration

Everything is set with environment variables; there is no config file. A listen
address is enough to run. See **[docs/configuration.md](docs/configuration.md)**
([中文](docs/configuration.zh-CN.md)) for every variable and for the optional
features. Of those, context-length error rewriting and Word-to-text are on by
default. Web search, video frames, SVG rendering, `fileData` URL downloads, the local context
check and log files are off by default. The Copilot CLI version and API version
comet presents follow the CLI's stable releases (checked daily against an identity
file this repository publishes after testing it); `COMET_CLIENT_AUTOUPDATE=0`
pins them.

## Deploy

`install.sh` downloads the release binary for your OS and arch (linux or darwin,
amd64 or arm64) and checks it against the release's `SHA256SUMS`. It installs to
`/usr/local/bin`, using sudo if needed; change that with `--dir` or
`COMET_INSTALL_DIR`. On Linux, `--systemd` also installs and starts the units
below, and `/etc/comet/comet.env`. It works with curl or wget.

- **systemd:** `deploy/comet.socket` with two instances of `deploy/comet@.service`
  (below): socket activation, `Type=notify`, a watchdog, DynamicUser and a 512 MB
  memory cap each, restarted without limit. `--single` installs one instance,
  `deploy/comet.service`, instead: restarts do not refuse connections, because
  systemd holds the socket meanwhile, but new requests wait for the old process
  to finish its streams (up to `COMET_DRAIN_TIMEOUT`).
- **Docker:** `docker build -f deploy/Dockerfile -t comet .`, then
  `docker run -p 8787:8787 comet`.
- **Logs:** logfmt, to the journal or a rotated file; tokens never appear. Access
  lines carry token usage, the finish reason and the request's output limit, so a
  cut-off answer is visible. *(Opt-in:)* `COMET_CAPTURE_DIR` saves the bodies of
  requests Copilot rejects, rate-limited and capped, to replay failures.

### Two instances, and upgrading without downtime

```sh
curl -fsSL https://raw.githubusercontent.com/comet-proxy/comet/main/install.sh | sh -s -- --systemd
```

starts `comet@a` and `comet@b` on `comet.socket` and enables them for boot. A
running `comet.service` is moved over without a gap: the instances start first,
then the single one drains and exits. Both instances accept from the same
socket; the kernel usually hands new connections to one of them, and the other
takes over the moment it stops accepting:

- a crash, or an OOM kill: systemd restarts it after 1 s, with no limit on
  restarts;
- a hang: comet tells systemd it is alive (`WatchdogSec=30s`) only while a
  self-check passes, so a stuck process is killed with `SIGABRT`, which writes
  every goroutine's stack to the journal, and restarted.

Upgrade with either of:

```sh
sudo comet update                 # latest release; or: sudo comet update -version v0.7.3
curl -fsSL .../install.sh | sh -s -- --systemd    # the same, and refreshes the units
```

Both download the release, check its SHA-256 and replace the binary, then run
`comet swap`, which you can also run by hand after installing a binary yourself:

1. start the other pair, `comet@c` and `comet@d` (or back to `a` and `b`), on the
   new binary. systemd returns once both report ready; if one fails to start,
   the old pair just keeps serving;
2. stop the old pair without waiting. They stop accepting, answer requests on
   their keep-alive connections with `Connection: close` for up to
   `COMET_DRAIN_IDLE` (15 s), and let in-flight streams finish for up to
   `COMET_DRAIN_TIMEOUT` (10 min). New connections go to the new pair meanwhile.

`systemctl status 'comet@*'` shows which pair serves; boot starts `a` and `b`. A
swap is refused while the previous old pair is still draining. Outside systemd,
`comet update` only replaces the binary and tells you to restart.

What each release changed, with upgrade notes: [CHANGELOG.md](CHANGELOG.md).

comet does not terminate TLS. Put Caddy, nginx or a CDN in front of it. comet
accepts h2c from such a proxy.

## Development

```sh
go test ./...
go test -race ./...     # random and differential tests run a tenth of their rounds
go test -run '^$' -bench . ./...
scripts/soak.sh        # 200 slow streams for 5 min with a memory check
python3 -m unittest discover -s scripts -p 'test_*.py'
```

Maintainers: the `client-identity` workflow (`.github/workflows/client-identity.yml`)
needs the repository secret `COPILOT_SMOKE_TOKEN`, a GitHub token with Copilot
access, for its smoke test, and it writes the `client-identity` branch: do not
protect that branch, and edit it only to roll an identity back. See DESIGN.md 8.5
and 9.5.

## Acknowledgements

comet's Copilot handling owes a lot to [Astra-Gate](https://github.com/239573049/Astra-Gate)
by [@239573049](https://github.com/239573049) (MIT). Its account handling, token
exchange and Copilot request details were a reference for comet's design. Thanks!

## Disclaimer

comet talks to Copilot's internal endpoints and presents the client identity of
Copilot's own tools. Make sure your use complies with GitHub's terms. Each request
counts against the Copilot plan of the token it carries.
