#!/bin/sh
# qgo.sh: run go through one queue per machine user.
#
#   scripts/qgo.sh test ./...
#   scripts/qgo.sh test -race ./...
#
# Builds, tests and benchmarks from several checkouts, worktrees or sessions
# on one machine wait for each other instead of running at once: one lock for
# every checkout, low priority, limited parallelism. Build temp files go to
# disk, not to /tmp (often a RAM disk shared with other services).
#
# COMET_QUEUE_DIR  lock and temp files (default ~/.cache/comet-queue)
# GOMAXPROCS       default 4
# GOFLAGS          default -p=2
set -eu

dir=${COMET_QUEUE_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/comet-queue}
mkdir -p "$dir/tmp"
GOTMPDIR="$dir/tmp" TMPDIR="$dir/tmp"
GOMAXPROCS=${GOMAXPROCS:-4} GOFLAGS=${GOFLAGS:--p=2}
export GOTMPDIR TMPDIR GOMAXPROCS GOFLAGS
if ! command -v go >/dev/null 2>&1 && [ -x /usr/local/go/bin/go ]; then
  PATH="/usr/local/go/bin:$PATH"
  export PATH
fi

lock="$dir/go.lock"
if ! flock -n "$lock" true; then
  echo "qgo: waiting for another go run to finish ($lock)" >&2
fi
exec flock "$lock" nice -n 10 go "$@"
