#!/usr/bin/env bash
# Smoke test of a Copilot client identity against real Copilot, through comet.
#
#   COPILOT_SMOKE_TOKEN=gho_... scripts/client-identity-smoke.sh COMET_BIN IDENTITY_JSON REPORT_DIR
#
# Starts COMET_BIN on localhost with the identity pinned (UA from the built-in
# template with the identity's cli_version, COMET_API_VERSION, COMET_INTEGRATION_ID;
# no auto-update, no update check), sends a few tiny requests with cheap models
# only, and writes REPORT_DIR/results.tsv, the responses, /stats and comet's log.
# The token is a GitHub token with Copilot access, sent the way any comet
# client sends it (Authorization: Bearer, x-goog-api-key for Gemini); it is
# kept out of comet's environment, of argv (curl reads headers from a file)
# and of the report. Exit 0 when every request passed.
#
# Used by .github/workflows/client-identity.yml; it can be run by hand too.
# SMOKE_API_BASE and SMOKE_GITHUB_API point comet at a fake, to test this script.
set -euo pipefail

if [ $# -ne 3 ]; then
  echo "usage: $0 COMET_BIN IDENTITY_JSON REPORT_DIR" >&2
  exit 2
fi
BIN=$1 IDENT=$2 REPORT=$3
TOKEN=${COPILOT_SMOKE_TOKEN:-}
if [ -z "$TOKEN" ]; then
  echo "COPILOT_SMOKE_TOKEN is not set: a GitHub token with Copilot access is needed" >&2
  exit 2
fi
unset COPILOT_SMOKE_TOKEN
if [ "${GITHUB_ACTIONS:-}" = true ]; then
  echo "::add-mask::$TOKEN"
fi

CHAT_MODEL=${SMOKE_CHAT_MODEL:-gpt-6-luna}
GEMINI_MODEL=${SMOKE_GEMINI_MODEL:-gemini-4-hydrogen}
MAX_TOKENS=${SMOKE_MAX_TOKENS:-64}
PORT=${SMOKE_PORT:-18787}
BASE="http://127.0.0.1:$PORT"
PROMPT='Reply with the single word: pong'

ver=$(jq -er '.cli_version' "$IDENT")
api=$(jq -er '.api_version' "$IDENT")
integ=$(jq -er '.integration_id' "$IDENT")
# the built-in UA template, with this version in it
here=$(cd "$(dirname "$0")/.." && pwd)
tmpl=${UA_TEMPLATE:-$(sed -n 's/^[[:space:]]*defUserAgent[[:space:]]*=[[:space:]]*"\(.*\)"$/\1/p' "$here/config.go")}
case $tmpl in
  copilot/*' '*) ;;
  *) echo "cannot read the UA template (got '$tmpl')" >&2; exit 2 ;;
esac
ua="copilot/$ver ${tmpl#* }"

mkdir -p "$REPORT"
REPORT=$(cd "$REPORT" && pwd)
: >"$REPORT/results.tsv"
printf 'user_agent\t%s\napi_version\t%s\nintegration_id\t%s\n' "$ua" "$api" "$integ" >"$REPORT/identity.tsv"

secret=$(mktemp -d)
chmod 700 "$secret"
comet_pid=
cleanup() {
  if [ -n "$comet_pid" ]; then kill "$comet_pid" 2>/dev/null || true; wait "$comet_pid" 2>/dev/null || true; fi
  rm -rf "$secret"
}
trap cleanup EXIT
printf 'Authorization: Bearer %s\n' "$TOKEN" >"$secret/bearer"
printf 'x-goog-api-key: %s\n' "$TOKEN" >"$secret/goog"
printf '%s\n' "$TOKEN" >"$secret/pattern"

env -u COPILOT_SMOKE_TOKEN -u GITHUB_TOKEN -u GH_TOKEN \
  COMET_LISTEN="127.0.0.1:$PORT" COMET_LOG=access COMET_LOG_FILE= COMET_SHARED_DIR= \
  COMET_USER_AGENT="$ua" COMET_API_VERSION="$api" COMET_INTEGRATION_ID="$integ" \
  COMET_CLIENT_AUTOUPDATE=0 COMET_UPDATE_CHECK=0 \
  COMET_API_BASE="${SMOKE_API_BASE:-}" COMET_GITHUB_API="${SMOKE_GITHUB_API:-https://api.github.com}" \
  "$BIN" >"$REPORT/comet.log" 2>&1 &
comet_pid=$!
for _ in $(seq 1 50); do
  curl -fsS "$BASE/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done
if ! curl -fsS "$BASE/healthz" >/dev/null 2>&1; then
  echo "comet did not start; its log:" >&2
  cat "$REPORT/comet.log" >&2
  exit 1
fi

fails=0
result() { # name status code detail
  printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" >>"$REPORT/results.tsv"
  printf '%-24s %-4s %s %s\n' "$1" "$2" "$3" "$4"
  if [ "$2" = FAIL ]; then fails=$((fails + 1)); fi
}

# call NAME AUTHFILE METHOD PATH [BODY]: the body goes to REPORT/NAME.out,
# the HTTP status to stdout
call() {
  local args=(-sS -o "$REPORT/$1.out" -w '%{http_code}' -H "@$secret/$2" -X "$3" --max-time 120)
  if [ $# -ge 5 ]; then args+=(-H 'Content-Type: application/json' --data-binary "$5"); fi
  curl "${args[@]}" "$BASE$4" || true # on a connection failure curl still prints 000
}

# check NAME CODE TEXT [MARKER]: 200, non-empty text, and the stream's end marker
check() {
  local name=$1 code=$2 text=$3 marker=${4:-}
  if [ "$code" != 200 ]; then
    result "$name" FAIL "$code" "$(head -c 300 "$REPORT/$name.out" | tr '\n\t' '  ')"
  elif [ -z "$text" ]; then
    result "$name" FAIL "$code" "no text in the answer"
  elif [ -n "$marker" ] && ! grep -qF -- "$marker" "$REPORT/$name.out"; then
    result "$name" FAIL "$code" "stream did not end with $marker"
  else
    result "$name" PASS "$code" "$(printf '%s' "$text" | head -c 60 | tr '\n\t' '  ')"
  fi
}

sse() { sed -n 's/^data: //p' "$REPORT/$1.out" | grep -v '^\[DONE\]$' || true; }

# models
code=$(call models bearer GET /v1/models)
if [ "$code" = 200 ] && jq -e --arg a "$CHAT_MODEL" --arg b "$GEMINI_MODEL" \
  'any(.data[]; .id == $a) and any(.data[]; .id == $b)' "$REPORT/models.out" >/dev/null 2>&1; then
  result models PASS "$code" "lists $CHAT_MODEL and $GEMINI_MODEL"
else
  result models FAIL "$code" "HTTP $code or $CHAT_MODEL / $GEMINI_MODEL not listed"
fi

# chat completions
body=$(jq -nc --arg m "$CHAT_MODEL" --arg p "$PROMPT" --argjson n "$MAX_TOKENS" \
  '{model: $m, max_tokens: $n, messages: [{role: "user", content: $p}]}')
code=$(call chat bearer POST /v1/chat/completions "$body")
check chat "$code" "$(jq -r '.choices[0].message.content // empty' "$REPORT/chat.out" 2>/dev/null || true)"
code=$(call chat_stream bearer POST /v1/chat/completions "$(jq -c '.stream = true' <<<"$body")")
check chat_stream "$code" "$(sse chat_stream | jq -rj '.choices[]?.delta.content // empty' 2>/dev/null || true)" 'data: [DONE]'

# responses
body=$(jq -nc --arg m "$CHAT_MODEL" --arg p "$PROMPT" --argjson n "$MAX_TOKENS" \
  '{model: $m, max_output_tokens: $n, input: $p}')
code=$(call responses bearer POST /v1/responses "$body")
check responses "$code" "$(jq -rj '.output[]? | select(.type == "message") | .content[]? | select(.type == "output_text") | .text' "$REPORT/responses.out" 2>/dev/null || true)"
code=$(call responses_stream bearer POST /v1/responses "$(jq -c '.stream = true' <<<"$body")")
check responses_stream "$code" "$(sse responses_stream | jq -rj 'select(.type == "response.output_text.delta") | .delta' 2>/dev/null || true)" 'response.completed'

# messages: comet passes /v1/messages through and refuses a model whose catalog
# row does not list /v1/messages, so only a cheap model Copilot serves there
# is tried; Claude models are never used
msg_model=
for m in "$CHAT_MODEL" "$GEMINI_MODEL"; do
  if jq -e --arg m "$m" 'any(.data[]; .id == $m and ((.supported_endpoints // []) | index("/v1/messages")))' \
    "$REPORT/models.out" >/dev/null 2>&1; then
    msg_model=$m
    break
  fi
done
if [ -z "$msg_model" ]; then
  result messages SKIP - "no cheap model is served via /v1/messages"
  result messages_stream SKIP - "no cheap model is served via /v1/messages"
else
  body=$(jq -nc --arg m "$msg_model" --arg p "$PROMPT" --argjson n "$MAX_TOKENS" \
    '{model: $m, max_tokens: $n, messages: [{role: "user", content: $p}]}')
  code=$(call messages bearer POST /v1/messages "$body")
  check messages "$code" "$(jq -rj '.content[]? | select(.type == "text") | .text' "$REPORT/messages.out" 2>/dev/null || true)"
  code=$(call messages_stream bearer POST /v1/messages "$(jq -c '.stream = true' <<<"$body")")
  check messages_stream "$code" "$(sse messages_stream | jq -rj 'select(.type == "content_block_delta") | .delta.text // empty' 2>/dev/null || true)" 'message_stop'
fi

# Gemini
body=$(jq -nc --arg p "$PROMPT" --argjson n "$MAX_TOKENS" \
  '{contents: [{role: "user", parts: [{text: $p}]}], generationConfig: {maxOutputTokens: $n}}')
code=$(call gemini goog POST "/v1beta/models/$GEMINI_MODEL:generateContent" "$body")
check gemini "$code" "$(jq -rj '.candidates[0].content.parts[]?.text // empty' "$REPORT/gemini.out" 2>/dev/null || true)"
code=$(call gemini_stream goog POST "/v1beta/models/$GEMINI_MODEL:streamGenerateContent?alt=sse" "$body")
check gemini_stream "$code" "$(sse gemini_stream | jq -rj '.candidates[0].content.parts[]?.text // empty' 2>/dev/null || true)" '"finishReason"'

# every upstream attempt answered 2xx: a 4xx that comet retried away (a 401
# and a re-exchange, say) still counts against the identity
curl -sS "$BASE/stats" >"$REPORT/stats.json" || true
if jq -e '(.attempts // {} | keys - ["ok"] | length) == 0' "$REPORT/stats.json" >/dev/null 2>&1; then
  result upstream PASS - "every upstream attempt succeeded"
else
  result upstream FAIL - "upstream attempts: $(jq -c '.attempts' "$REPORT/stats.json" 2>/dev/null || echo unknown)"
fi
if grep -E ' status=4[0-9][0-9]|event="model catalog fetch failed"' "$REPORT/comet.log" >/dev/null; then
  result log FAIL - "comet logged a 4xx or a failed model list fetch"
else
  result log PASS - "no 4xx in comet's log"
fi

kill "$comet_pid" 2>/dev/null || true
wait "$comet_pid" 2>/dev/null || true
comet_pid=

# the token must not have reached the report
if grep -rlF -f "$secret/pattern" "$REPORT" >"$secret/leaks" 2>/dev/null; then
  while read -r f; do
    printf '[removed: contained the token]\n' >"$f"
  done <"$secret/leaks"
  result token FAIL - "the token appeared in the report (files emptied)"
fi

if [ "$fails" -gt 0 ]; then
  echo "smoke test: $fails failed" >&2
  exit 1
fi
echo "smoke test: passed"
