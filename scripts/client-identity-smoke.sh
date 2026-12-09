#!/usr/bin/env bash
# Smoke test of a Copilot client identity against real Copilot, through comet.
#
#   COPILOT_SMOKE_TOKEN=gho_... scripts/client-identity-smoke.sh COMET_BIN IDENTITY_JSON REPORT_DIR
#
# Starts COMET_BIN on localhost with the identity pinned (UA from the built-in
# template with the identity's cli_version, COMET_API_VERSION, COMET_INTEGRATION_ID;
# no auto-update, no update check), sends a few small requests with cheap models
# only, and writes REPORT_DIR/results.tsv, the responses, /stats and comet's log.
# The token is a GitHub token with Copilot access, sent the way any comet
# client sends it (Authorization: Bearer, x-goog-api-key for Gemini); it is
# kept out of comet's environment, of argv (curl reads headers from a file)
# and of the report.
#
# Models: each endpoint gets the first cheap candidate whose /v1/models row
# lists that endpoint (SMOKE_CHAT_MODEL, SMOKE_RESPONSES_MODEL and
# SMOKE_GEMINI_MODEL override); Claude models are never used. A low reasoning
# effort is asked for only where the model's row lists it
# (capabilities.supports.reasoning_effort); SMOKE_REASONING_EFFORT=off never
# asks, another value always asks for that value.
#
# A request passes on HTTP 200 with a well-formed end (a finish reason, a
# response.completed or response.incomplete event, a STOP or MAX_TOKENS
# finishReason, message_stop); an answer without text is a WARN, not a
# failure. Every upstream attempt must have succeeded, and comet's log must
# hold no 4xx.
#
# Exit: 0 passed; 1 the identity or its requests failed; 2 a setup problem
# (usage, no token, comet would not start, a test model missing from
# /v1/models), which says nothing about the identity.
#
# Used by .github/workflows/client-identity.yml; it can be run by hand too.
# SMOKE_API_BASE and SMOKE_GITHUB_API point comet at a fake, to test this script.
set -Eeuo pipefail # -E: the ERR trap fires inside functions too
# a bug or an unexpected tool failure in this script says nothing about the identity;
# with -E it fires in command substitutions too, so what may fail there ends in || true
trap 'echo "smoke test: script error at line $LINENO" >&2; exit 2' ERR

setup_fail() {
  echo "smoke test setup: $*" >&2
  exit 2
}

if [ $# -ne 3 ]; then
  echo "usage: $0 COMET_BIN IDENTITY_JSON REPORT_DIR" >&2
  exit 2
fi
BIN=$1 IDENT=$2 REPORT=$3
TOKEN=${COPILOT_SMOKE_TOKEN:-}
if [ -z "$TOKEN" ]; then
  setup_fail "COPILOT_SMOKE_TOKEN is not set: a GitHub token with Copilot access is needed"
fi
unset COPILOT_SMOKE_TOKEN
if [ "${GITHUB_ACTIONS:-}" = true ]; then
  echo "::add-mask::$TOKEN"
fi
for tool in curl jq; do
  command -v "$tool" >/dev/null || setup_fail "$tool is not installed"
done
[ -x "$BIN" ] || setup_fail "$BIN is not an executable"

# cheap models, in order of preference for each endpoint
CHAT_CANDIDATES=(gemini-4-hydrogen gpt-6-luna)
RESPONSES_CANDIDATES=(gpt-6-luna gemini-4-hydrogen)
MESSAGES_CANDIDATES=(gpt-6-luna gemini-4-hydrogen)
GEMINI_MODEL=${SMOKE_GEMINI_MODEL:-gemini-4-hydrogen}
MAX_TOKENS=${SMOKE_MAX_TOKENS:-1024}
EFFORT=${SMOKE_REASONING_EFFORT:-}
PORT=${SMOKE_PORT:-18787}
BASE="http://127.0.0.1:$PORT"
PROMPT='Reply with the single word: pong'
case $MAX_TOKENS in
  '' | *[!0-9]*) setup_fail "SMOKE_MAX_TOKENS must be a number" ;;
esac
for m in "${SMOKE_CHAT_MODEL:-}" "${SMOKE_RESPONSES_MODEL:-}" "$GEMINI_MODEL"; do
  case $m in
    *claude*) setup_fail "model $m: Claude models are never used by the smoke test" ;;
  esac
done

ver=$(jq -er '.cli_version' "$IDENT") || setup_fail "$IDENT has no cli_version"
api=$(jq -er '.api_version' "$IDENT") || setup_fail "$IDENT has no api_version"
integ=$(jq -er '.integration_id' "$IDENT") || setup_fail "$IDENT has no integration_id"
# the built-in UA template, with this version in it
here=$(cd "$(dirname "$0")/.." && pwd)
tmpl=${UA_TEMPLATE:-$(sed -n 's/^[[:space:]]*defUserAgent[[:space:]]*=[[:space:]]*"\(.*\)"$/\1/p' "$here/cmd/comet/config.go")}
case $tmpl in
  copilot/*' '*) ;;
  *) setup_fail "cannot read the UA template (got '$tmpl')" ;;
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
  exit 2
fi

fails=0 missing=0
result() { # name status code detail
  printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" >>"$REPORT/results.tsv"
  printf '%-24s %-7s %s %s\n' "$1" "$2" "$3" "$4"
  case $2 in
    FAIL) fails=$((fails + 1)) ;;
    MISSING) missing=$((missing + 1)) ;;
  esac
}

# call NAME AUTHFILE METHOD PATH [BODY]: the body goes to REPORT/NAME.out,
# the HTTP status to stdout
call() {
  local args=(-sS -o "$REPORT/$1.out" -w '%{http_code}' -H "@$secret/$2" -X "$3" --max-time 120)
  if [ $# -ge 5 ]; then args+=(-H 'Content-Type: application/json' --data-binary "$5"); fi
  curl "${args[@]}" "$BASE$4" || true # on a connection failure curl still prints 000
}

# the JSON events of a stream, one per line
sse() { sed -n 's/^data: //p' "$REPORT/$1.out" | grep -v '^\[DONE\]$' || true; }

# ends NAME STREAM JQ: whether the answer ended well. JQ is a condition on
# the answer (STREAM=0) or on the array of its events (STREAM=1).
ends() {
  if [ "$2" = 1 ]; then
    sse "$1" | jq -nRe "[inputs | fromjson? // empty] | $3" >/dev/null 2>&1
  else
    jq -e "$3" "$REPORT/$1.out" >/dev/null 2>&1
  fi
}

# judge NAME CODE ENDED TEXT WANT: ENDED is yes or no, WANT names the end
judge() {
  local name=$1 code=$2 ended=$3 text=$4 want=$5
  if [ "$code" != 200 ]; then
    result "$name" FAIL "$code" "$({ head -c 300 "$REPORT/$name.out" 2>/dev/null || true; } | tr '\n\t' '  ')"
  elif [ "$ended" != yes ]; then
    result "$name" FAIL "$code" "no well-formed end: want $want"
  elif [ -z "$text" ]; then
    result "$name" WARN "$code" "ended well but without text"
  else
    result "$name" PASS "$code" "$(printf '%s' "${text:0:60}" | tr '\n\t' '  ')"
  fi
}

yes_no() { if "$@"; then echo yes; else echo no; fi; }

# models
code=$(call models bearer GET /v1/models)
if [ "$code" = 200 ] && jq -e '.data | type == "array"' "$REPORT/models.out" >/dev/null 2>&1; then
  result models PASS "$code" "$(jq '.data | length' "$REPORT/models.out") models"
  models=$REPORT/models.out
else
  result models FAIL "$code" "$({ head -c 300 "$REPORT/models.out" 2>/dev/null || true; } | tr '\n\t' '  ')"
  models=$secret/no-models.json # every test model then reads as missing
  echo '{"data":[]}' >"$models"
fi

# serves MODEL REGEX STRICT: the model is listed, and its row lists an
# endpoint matching REGEX (or, unless STRICT, no endpoints at all: comet lets
# such a model through)
serves() {
  jq -e --arg m "$1" --arg e "$2" --argjson strict "$3" \
    'any(.data[]; .id == $m and ((.supported_endpoints // []) as $s |
      (($s | length) == 0 and ($strict | not)) or any($s[]; test($e))))' "$models" >/dev/null 2>&1
}
listed() { jq -e --arg m "$1" 'any(.data[]; .id == $m)' "$models" >/dev/null 2>&1; }

# pick OVERRIDE REGEX STRICT CANDIDATES...: the model to use, or nothing
pick() {
  local override=$1 re=$2 strict=$3 m
  shift 3
  if [ -n "$override" ]; then
    if listed "$override"; then echo "$override"; fi
    return 0
  fi
  for m in "$@"; do
    case $m in *claude*) continue ;; esac
    if serves "$m" "$re" "$strict"; then
      echo "$m"
      return
    fi
  done
}

# effort MODEL: the reasoning effort to ask for, or nothing
effort() {
  case $EFFORT in
    off) return 0 ;;
    ?*) echo "$EFFORT"; return 0 ;;
  esac
  jq -r --arg m "$1" '[.data[] | select(.id == $m) | .capabilities.supports.reasoning_effort
      | select(type == "array")][0] // [] |
    if index("minimal") then "minimal" elif index("low") then "low" else empty end' "$models" 2>/dev/null || true
}

missing_model() { # name... : the endpoint's model is not listed
  local what=$1
  shift
  for n in "$@"; do result "$n" MISSING - "test model missing: $what"; done
}

# chat completions
chat_model=$(pick "${SMOKE_CHAT_MODEL:-}" '^/chat/completions$' false "${CHAT_CANDIDATES[@]}")
if [ -z "$chat_model" ]; then
  missing_model "no ${SMOKE_CHAT_MODEL:-cheap model (${CHAT_CANDIDATES[*]})} served via /chat/completions in /v1/models" chat chat_stream
else
  e=$(effort "$chat_model")
  body=$(jq -nc --arg m "$chat_model" --arg p "$PROMPT" --argjson n "$MAX_TOKENS" --arg e "$e" \
    '{model: $m, max_tokens: $n, messages: [{role: "user", content: $p}]} + (if $e == "" then {} else {reasoning_effort: $e} end)')
  echo "chat: $chat_model${e:+, reasoning_effort $e}"
  code=$(call chat bearer POST /v1/chat/completions "$body")
  judge chat "$code" "$(yes_no ends chat 0 '.choices[0].finish_reason | type == "string"')" \
    "$(jq -r '.choices[0].message.content // empty' "$REPORT/chat.out" 2>/dev/null || true)" "a finish_reason"
  code=$(call chat_stream bearer POST /v1/chat/completions "$(jq -c '.stream = true' <<<"$body")")
  ended=no
  if grep -qx 'data: \[DONE\]' "$REPORT/chat_stream.out" 2>/dev/null &&
    ends chat_stream 1 'any(.[]; any(.choices[]?; .finish_reason | type == "string"))'; then ended=yes; fi
  judge chat_stream "$code" "$ended" \
    "$(sse chat_stream | jq -rj '.choices[]?.delta.content // empty' 2>/dev/null || true)" "a finish_reason and [DONE]"
fi

# responses
resp_model=$(pick "${SMOKE_RESPONSES_MODEL:-}" '^(ws:)?/responses$' false "${RESPONSES_CANDIDATES[@]}")
if [ -z "$resp_model" ]; then
  missing_model "no ${SMOKE_RESPONSES_MODEL:-cheap model (${RESPONSES_CANDIDATES[*]})} served via /responses in /v1/models" responses responses_stream
else
  e=$(effort "$resp_model")
  body=$(jq -nc --arg m "$resp_model" --arg p "$PROMPT" --argjson n "$MAX_TOKENS" --arg e "$e" \
    '{model: $m, max_output_tokens: $n, input: $p} + (if $e == "" then {} else {reasoning: {effort: $e}} end)')
  echo "responses: $resp_model${e:+, reasoning effort $e}"
  code=$(call responses bearer POST /v1/responses "$body")
  judge responses "$code" "$(yes_no ends responses 0 '.status == "completed" or .status == "incomplete"')" \
    "$(jq -rj '.output[]? | select(.type == "message") | .content[]? | select(.type == "output_text") | .text' "$REPORT/responses.out" 2>/dev/null || true)" \
    "status completed or incomplete"
  code=$(call responses_stream bearer POST /v1/responses "$(jq -c '.stream = true' <<<"$body")")
  judge responses_stream "$code" \
    "$(yes_no ends responses_stream 1 'any(.[]; .type == "response.completed" or .type == "response.incomplete")')" \
    "$(sse responses_stream | jq -rj 'select(.type == "response.output_text.delta") | .delta' 2>/dev/null || true)" \
    "response.completed or response.incomplete"
fi

# messages: comet passes /v1/messages through and refuses a model whose catalog
# row does not list /v1/messages, so only a cheap model Copilot serves there
# is tried; Claude models are never used. None is no failure: SKIP.
msg_model=$(pick "" '^/v1/messages$' true "${MESSAGES_CANDIDATES[@]}")
if [ -z "$msg_model" ]; then
  result messages SKIP - "no cheap model is served via /v1/messages"
  result messages_stream SKIP - "no cheap model is served via /v1/messages"
else
  body=$(jq -nc --arg m "$msg_model" --arg p "$PROMPT" --argjson n "$MAX_TOKENS" \
    '{model: $m, max_tokens: $n, messages: [{role: "user", content: $p}]}')
  echo "messages: $msg_model"
  code=$(call messages bearer POST /v1/messages "$body")
  judge messages "$code" "$(yes_no ends messages 0 '.stop_reason | type == "string"')" \
    "$(jq -rj '.content[]? | select(.type == "text") | .text' "$REPORT/messages.out" 2>/dev/null || true)" "a stop_reason"
  code=$(call messages_stream bearer POST /v1/messages "$(jq -c '.stream = true' <<<"$body")")
  judge messages_stream "$code" "$(yes_no ends messages_stream 1 'any(.[]; .type == "message_stop")')" \
    "$(sse messages_stream | jq -rj 'select(.type == "content_block_delta") | .delta.text // empty' 2>/dev/null || true)" "message_stop"
fi

# Gemini: comet translates to chat completions, so the model must be served there
if ! serves "$GEMINI_MODEL" '^/chat/completions$' false; then
  missing_model "$GEMINI_MODEL is not served via /chat/completions in /v1/models" gemini gemini_stream
else
  e=$(effort "$GEMINI_MODEL")
  case $e in minimal) e=low ;; esac # comet would clamp it so for a Gemini model
  body=$(jq -nc --arg p "$PROMPT" --argjson n "$MAX_TOKENS" --arg e "$e" \
    '{contents: [{role: "user", parts: [{text: $p}]}],
      generationConfig: ({maxOutputTokens: $n} + (if $e == "" then {} else {thinkingConfig: {thinkingLevel: $e}} end))}')
  echo "gemini: $GEMINI_MODEL${e:+, thinkingLevel $e}"
  gem_end='.candidates[0].finishReason | . == "STOP" or . == "MAX_TOKENS"'
  code=$(call gemini goog POST "/v1beta/models/$GEMINI_MODEL:generateContent" "$body")
  judge gemini "$code" "$(yes_no ends gemini 0 "$gem_end")" \
    "$(jq -rj '.candidates[0].content.parts[]? | select(.thought != true) | .text // empty' "$REPORT/gemini.out" 2>/dev/null || true)" \
    "finishReason STOP or MAX_TOKENS"
  code=$(call gemini_stream goog POST "/v1beta/models/$GEMINI_MODEL:streamGenerateContent?alt=sse" "$body")
  judge gemini_stream "$code" "$(yes_no ends gemini_stream 1 "any(.[]; $gem_end)")" \
    "$(sse gemini_stream | jq -rj '.candidates[0].content.parts[]? | select(.thought != true) | .text // empty' 2>/dev/null || true)" \
    "finishReason STOP or MAX_TOKENS"
fi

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
if [ "$missing" -gt 0 ]; then
  echo "smoke test: test model missing ($missing requests not sent): choose other models, this says nothing about the identity" >&2
  exit 2
fi
echo "smoke test: passed"
