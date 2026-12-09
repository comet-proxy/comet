#!/bin/sh
# qgo.sh: run go through one queue per machine user.
#
#   scripts/qgo.sh test ./...
#   scripts/qgo.sh test -race ./...
#
# Builds, tests and benchmarks from several checkouts, worktrees or sessions
# on one machine wait for each other instead of running at once: one lock for
# every checkout, low priority, limited parallelism. Temp files (GOTMPDIR,
# TMPDIR, so t.TempDir too) go to the queue directory on disk, not to /tmp
# (often a RAM disk shared with other services); what a killed run left there
# is removed by a later run after half a day.
#
# COMET_QUEUE_DIR  lock and temp files (default ~/.cache/comet-queue)
# GOMAXPROCS       default 4
# GOFLAGS          -p=2 is put in front; a later -p wins
#
# The wait counts against the caller's own timeout. `lslocks` shows who holds
# the lock; a process go started that outlives it keeps holding it.
# Without flock(1) (macOS) it runs without the queue.
set -eu

dir=${COMET_QUEUE_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/comet-queue}
mkdir -p "$dir/tmp"
dir=$(cd "$dir" && pwd)
if ! command -v go >/dev/null 2>&1 && [ -x /usr/local/go/bin/go ]; then
  PATH="/usr/local/go/bin:$PATH"
  export PATH
fi
GOTMPDIR="$dir/tmp" TMPDIR="$dir/tmp"
GOMAXPROCS=${GOMAXPROCS:-4}
GOFLAGS="-p=2${GOFLAGS:+ $GOFLAGS}"
export GOTMPDIR TMPDIR GOMAXPROCS GOFLAGS

if ! command -v flock >/dev/null 2>&1; then
  echo "qgo: no flock(1), running without the queue" >&2
  exec nice -n 10 go "$@"
fi
lock="$dir/go.lock"
exec 9>>"$lock"
if ! flock -n 9; then
  echo "qgo: waiting for another go run to finish (lslocks shows who holds $lock)" >&2
  flock 9
fi
# the lock is held: no run of ours is using the temp dir
find "$dir/tmp" -mindepth 1 -maxdepth 1 -mmin +720 -exec rm -rf {} + 2>/dev/null || true
exec nice -n 10 go "$@"
