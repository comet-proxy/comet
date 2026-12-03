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
  tools (`googleSearch`, `codeExecution` and so on), `candidateCount` > 1, and
  image or audio output. PDF, audio, video and `fileData` parts become a text
  placeholder. With `COMET_STRIP_PARTS=0` they return a 400 instead.
- Errors use Gemini's shape (`{"error":{"code","message","status"}}`). A 402 (quota
  exhausted) is reported as 429 `RESOURCE_EXHAUSTED`.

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
`-tokens` and `-keys`.

| Variable | Default | |
|---|---|---|
| `COMET_LISTEN` | `127.0.0.1:8787` | ignored under systemd socket activation |
| `COMET_TOKENS_FILE` | `~/.config/comet/tokens` | |
| `COMET_TOKEN` | – | comma-separated tokens, merged with the file |
| `COMET_API_KEYS` / `COMET_API_KEYS_FILE` | – | client keys (`Authorization: Bearer`, `x-api-key` or `api-key`) |
| `COMET_NO_AUTH` | `0` | allow no key on non-loopback addresses |
| `COMET_MODEL_MAP` | – | aliases, e.g. `gpt-4o=gpt-4.1,fast=claude-haiku-4.5` |
| `COMET_LOG` | `access` | `access`, `error`, `off` (logfmt on stderr) |
| `COMET_MAX_TRIES` | `3` | accounts tried per request |
| `COMET_MAX_BODY` | `16MiB` | per request |
| `COMET_BODY_BUDGET` | `128MiB` | total request bodies held in memory |
| `COMET_MAX_CONCURRENCY` | `512` | |
| `COMET_HEADER_TIMEOUT` | `120s` | streaming: wait for upstream headers |
| `COMET_REQUEST_TIMEOUT` | `15m` | non-streaming |
| `COMET_STREAM_IDLE_TIMEOUT` | `5m` | |
| `COMET_KEEPALIVE` | `25s` | SSE `: ping` at event boundaries; `0` disables |
| `COMET_COOLDOWN_402` | `6h` | 402 cooldown when the reset date is unknown |
| `COMET_STRIP_PARTS` | `1` | drop chat content parts Copilot rejects (audio, files) |
| `COMET_STRIP_STALE_REASONING` | `1` | Responses: retry without stale `encrypted_content` |
| `COMET_PIN_ITEM_IDS` | `1` | Responses: keep output item ids consistent in streams |
| `COMET_USER_AGENT`, `COMET_INTEGRATION_ID`, `COMET_API_VERSION` | Copilot CLI values | override when they age |
| `HTTPS_PROXY`, `GOMEMLIMIT` | | standard |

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
