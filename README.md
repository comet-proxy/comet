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
  chat and messages endpoints. *(Opt-in:)* videos become frame contact sheets, and
  `fileData` URLs are downloaded with an SSRF guard.
- **Context errors clients understand.** Copilot's over-limit error is rewritten into
  each protocol's own form (`context_length_exceeded`, `prompt is too long`,
  Gemini's token-count error), so Codex, Claude Code and gemini-cli compact their
  history instead of failing.
- **Each client brings its own token.** The client sends its GitHub token as the
  API key, and comet uses that account for the request. comet stores no tokens and
  has no authentication of its own: GitHub decides. OAuth (`gho_`, `ghu_`) and
  fine-grained PAT (`github_pat_`) tokens both work.
- **Upgrades that drop nothing.** `comet update` downloads and verifies a release,
  then `comet swap` hands over between two systemd instances: the new one serves
  new connections at once, the old one finishes its streams. Measured with a 40 s
  stream and about 20 requests per second: the stream completed, no request failed,
  the longest wait was 46 ms. A plain restart made new requests wait 12 s.
- **Little to configure.** A listen address is enough. Every optional
  feature has its own switch; see [docs/configuration.md](docs/configuration.md).

## Performance

| | |
|---|---|
| Binary | one static file, 7.8 MB (3.3 MB compressed); no libc, no runtime dependencies |
| Memory | about 14 MB RSS when idle. A soak test with 200 concurrent streams peaks at 55 MiB heap, and that figure includes the fake upstream and the client running in the same process |
| Request scanning | about 9.9 GB/s with 1 allocation per request. Bodies are scanned at the byte level and never fully decoded; edits splice byte spans |
| Proxy overhead | about 0.1 ms per request end to end in the benchmark (client → comet → upstream over loopback HTTP) |
| Gemini translation | about 1.6 GB/s for request translation; 0 allocations per streamed text event when converting the response |
| Streaming | responses are flushed as they arrive. Upstream uses HTTP/2 keep-alive without compression; keepalive pings are sent only at event boundaries |
| Memory safety | a global budget for request bodies, pooled buffers, a concurrency cap, and size limits on every download, video and attachment |

Run them yourself with `go test -run '^$' -bench . ./...` and `scripts/soak.sh`.

## Quick start

```sh
curl -fsSL https://raw.githubusercontent.com/comet-proxy/comet/main/install.sh | sh
# options: sh -s -- --version v0.5.0 --dir ~/.local/bin --systemd [--swap]
# or from source: go install github.com/comet-proxy/comet@latest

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
| `GET /v1/models` | `/models` | the token's own catalog, cached |
| `POST /v1beta/models/{m}:generateContent` | `/chat/completions` | Gemini API, translated (see below) |
| `POST /v1beta/models/{m}:streamGenerateContent` | `/chat/completions` | `?alt=sse` or the JSON-array stream |
| `POST /v1beta/models/{m}:countTokens` | — | local estimate |
| `GET /v1beta/models[/{m}]` | — | Gemini-shaped list of chat-capable models |
| `GET /healthz` | — | no token; 200, or 503 while shutting down |
| `POST /v1/alpha/search` | `/responses` + `web_search` | Codex web search; only with `COMET_WEB_SEARCH=1` |
| `GET /stats`, `GET /metrics` | — | JSON / Prometheus text; no token, no per-account data |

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
DESIGN.md section 13 has the full mapping.

- Any model that Copilot serves on chat works. Models served only on `/responses`
  (GPT-5 family) get a 400.
- Not supported: `cachedContent` (Copilot caches prompts implicitly), built-in
  tools other than `googleSearch`, `candidateCount` > 1, and image or audio output.
  PDF and audio parts become a text placeholder; with `COMET_STRIP_PARTS=0` they
  return a 400 instead.
- Errors use Gemini's shape. A 402 (quota exhausted) is reported as 429
  `RESOURCE_EXHAUSTED`.

## Tokens

Clients send a GitHub token wherever their SDK puts the API key:
`Authorization: Bearer`, `x-api-key` or `api-key`, and on Gemini paths also
`x-goog-api-key` or `?key=`. If a client sends several, comet uses the first one
that looks like a GitHub token. comet has no keys of its own and checks nothing
itself:

- no GitHub token in the request: 401;
- `gho_` / `ghu_` (OAuth tokens of a Copilot client): exchanged for a short-lived
  Copilot token, which is cached and renewed before it expires. The exchange only
  takes tokens of Copilot's own apps; others, such as the GitHub CLI's
  (`gh auth token`), are used directly like a PAT when the account has Copilot;
- `github_pat_` (fine-grained PAT): cannot be exchanged, so comet uses it directly
  as the bearer against the account's own `endpoints.api`;
- a token GitHub refuses, or an account without Copilot: 401.

The first request with a new token waits for the exchange and the account's model
list. After that both are cached in memory, and dropped after an hour without
use. Tokens are never written to disk or to logs.

Each request goes to its own token's account only, so there is no failover.
Copilot's errors (402 quota, 429 with `Retry-After`, 5xx) go back to the client.
comet retries on the same account in three cases: an OAuth 401 (it exchanges the
token again first), a stale encrypted reasoning item, and a 400 caused by an image.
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
default. Web search, video frames, `fileData` URL downloads, the local context
check and log files are off by default.

## Deploy

`install.sh` downloads the release binary for your OS and arch (linux or darwin,
amd64 or arm64) and checks it against the release's `SHA256SUMS`. It installs to
`/usr/local/bin`, using sudo if needed; change that with `--dir` or
`COMET_INSTALL_DIR`. On Linux, `--systemd` also installs the units below,
and `/etc/comet/comet.env`. It works with curl or wget.

- **systemd:** `deploy/comet.socket` and `deploy/comet.service` use socket
  activation, `Type=notify`, DynamicUser and a 512 MB memory cap. Restarts do not refuse connections, because systemd
  holds the socket in the meantime, but new requests wait until the old process
  has finished its streams (up to `COMET_DRAIN_TIMEOUT`). For upgrades without
  that wait, run two instances (below).
- **Docker:** `docker build -f deploy/Dockerfile -t comet .`, then
  `docker run -p 8787:8787 comet`.
- **Logs:** logfmt, to the journal or a rotated file; tokens never appear. Access
  lines carry token usage, the finish reason and the request's output limit, so a
  cut-off answer is visible. *(Opt-in:)* `COMET_CAPTURE_DIR` saves the bodies of
  requests Copilot rejects, rate-limited and capped, to replay failures.

### Upgrading without downtime

Two instances, `comet@a` and `comet@b` (`deploy/comet@.service`), share
`comet.socket`; normally one runs. Set it up once:

```sh
curl -fsSL https://raw.githubusercontent.com/comet-proxy/comet/main/install.sh | sh -s -- --systemd --swap
sudo systemctl disable --now comet.service 2>/dev/null
sudo systemctl enable --now comet@a.service && sudo systemctl restart comet.socket
```

Then upgrade with either of:

```sh
sudo comet update                 # latest release; or: sudo comet update -version v0.6.0
curl -fsSL .../install.sh | sh    # same thing: install.sh swaps when comet@a/b runs
```

Both download the release, check its SHA-256 and replace the binary, then run
`comet swap`, which you can also run by hand after installing a binary yourself:

1. start the idle instance on the new binary. systemd returns once it reports
   ready, and if it fails to start, the old instance just keeps serving;
2. stop the old instance without waiting. It stops accepting, answers requests
   on its keep-alive connections with `Connection: close` for up to
   `COMET_DRAIN_IDLE` (15 s), and lets in-flight streams finish for up to
   `COMET_DRAIN_TIMEOUT` (10 min). New connections go to the new instance
   meanwhile.

The live instance alternates between `a` and `b`; `systemctl status 'comet@*'`
shows which. A swap right after another is refused while the previous old
instance is still draining. Outside systemd (or with one instance),
`comet update` only replaces the binary and tells you to restart.

comet does not terminate TLS. Put Caddy, nginx or a CDN in front of it. comet
accepts h2c from such a proxy.

## Development

```sh
go test -race ./...
go test -run '^$' -bench . ./...
scripts/soak.sh        # 200 slow streams for 5 min with a memory check
```

## Acknowledgements

comet's Copilot handling owes a lot to [Astra-Gate](https://github.com/239573049/Astra-Gate)
by [@239573049](https://github.com/239573049) (MIT). Its account handling, token
exchange and Copilot request details were a reference for comet's design. Thanks!

## Disclaimer

comet talks to Copilot's internal endpoints and presents the client identity of
Copilot's own tools. Make sure your use complies with GitHub's terms. Each request
counts against the Copilot plan of the token it carries.
