# comet

A GitHub Copilot reverse proxy. It exposes one or more Copilot subscriptions as
OpenAI-, Anthropic- and Gemini-compatible APIs from a single static binary.

[中文说明](README.zh-CN.md) · [Configuration](docs/configuration.md) · [Architecture (DESIGN.md)](DESIGN.md)

## Highlights

- **Every major client protocol.** OpenAI chat, Responses and Anthropic Messages
  pass straight through. The Gemini API (`generateContent`, streaming,
  `countTokens`) is translated, so gemini-cli and the google-genai SDKs work
  against Copilot's Gemini, Claude and GPT-4-class models.
- **Gemini done properly.** `thoughtSignature` round-trips through Copilot's
  `reasoning_opaque`, and session affinity keeps it on the right account. Tool-call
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
  itself, so Cloudflare-style proxies do not cut the stream, and failover still works.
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
- **Multi-account pool.** Requests from one session stay on one account
  (rendezvous hashing), which keeps Copilot's prompt cache warm. Accounts cool
  down per status: 429 `Retry-After`, 402 until the quota reset date. comet fails
  over to another account only before the first byte reaches the client. OAuth
  and fine-grained PAT tokens are both supported, and the tokens file is
  hot-reloaded.
- **Upgrades that drop nothing.** `comet update` downloads and verifies a release,
  then `comet swap` hands over between two systemd instances: the new one serves
  new connections at once, the old one finishes its streams. Measured with a 40 s
  stream and about 20 requests per second: the stream completed, no request failed,
  the longest wait was 46 ms. A plain restart made new requests wait 12 s.
- **Little to configure.** A token and a listen address are enough. Every optional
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
| `GET /healthz` | — | no auth; 200 when any account is usable, 503 while shutting down |
| `POST /v1/alpha/search` | `/responses` + `web_search` | Codex web search; only with `COMET_WEB_SEARCH=1` |
| `GET /stats`, `GET /metrics` | — | JSON / Prometheus text; need an API key |

Every path also works without the `/v1` prefix; Gemini paths also work under `/v1/`.
Apart from the Gemini API, comet does not translate between protocols. Copilot serves each model on specific endpoints: GPT models on
`/responses`, Claude models on `/v1/messages`. If a model is called through the
wrong endpoint, comet returns a 400 that names the right one. A model that no
account's catalog lists gets a 404 in the SDK's own shape (`model_not_found`,
`not_found_error`, or Gemini's `NOT_FOUND`).

## Gemini API

Point Gemini clients at `http://host:8787`. The key goes in `x-goog-api-key`, in
`?key=`, or in any of the usual headers. Requests are translated to Copilot's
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

Everything is set with environment variables; there is no config file. A token and
a listen address are enough to run. See **[docs/configuration.md](docs/configuration.md)**
([中文](docs/configuration.zh-CN.md)) for every variable and for the optional
features. Of those, context-length error rewriting and Word-to-text are on by
default. Web search, video frames, `fileData` URL downloads, the local context
check and log files are off by default.

## Deploy

`install.sh` downloads the release binary for your OS and arch (linux or darwin,
amd64 or arm64) and checks it against the release's `SHA256SUMS`. It installs to
`/usr/local/bin`, using sudo if needed; change that with `--dir` or
`COMET_INSTALL_DIR`. On Linux, `--systemd` also installs the units below,
`/etc/comet/comet.env` and an empty `/etc/comet/tokens` (0600). It works with
curl or wget.

- **systemd:** `deploy/comet.socket` and `deploy/comet.service` use socket
  activation, `Type=notify`, DynamicUser, a 512 MB memory cap and a tokens file
  loaded with `LoadCredential`. Restarts do not refuse connections, because systemd
  holds the socket in the meantime, but new requests wait until the old process
  has finished its streams (up to `COMET_DRAIN_TIMEOUT`). For upgrades without
  that wait, run two instances (below).
- **Docker:** `docker build -f deploy/Dockerfile -t comet .`, then mount `/data`
  for the tokens file and set `COMET_API_KEYS`.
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
Copilot's own tools. Make sure your use complies with GitHub's terms. Each account's
usage counts against that account's own Copilot plan.
