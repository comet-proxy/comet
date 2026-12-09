#!/bin/sh
# qgo.sh: run go through one queue per machine user.
#
#   scripts/qgo.sh test ./...
#   scripts/qgo.sh test -race ./...
#
# Builds, tests and benchmarks from several checkouts, worktrees or sessions
# on one machine wait for each other instead of running at once: one lock for
# every checkout, low priority, limited parallelism. Temp files (GOTMPDIR,
# TMPDIR, so t.TempDir too) go to qgo-tmp in the queue directory on disk, not
# to /tmp (often a RAM disk shared with other services); what a killed run
# left there is removed by a later run after half a day. A qgo.sh started
# under a qgo.sh run (go generate, a test helper) runs at once: its parent
# holds the lock.
#
# COMET_QUEUE_DIR  lock and temp files (default ~/.cache/comet-queue)
# GOMAXPROCS       default 4
# GOFLAGS          -p=2 is put in front of it (and of go env -w); a later -p wins
# COMET_QGO_HELD   set by qgo.sh for what go runs: the lock it holds
#
# The wait counts against the caller's own timeout. `lslocks` shows who holds
# the lock; a process go started that outlives it keeps holding it.
# Without flock(1) (macOS) it runs without the queue.
set -eu

dir=${COMET_QUEUE_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/comet-queue}
mkdir -p -- "$dir/qgo-tmp"
dir=$(CDPATH='' cd -- "$dir" && pwd)
if ! command -v go >/dev/null 2>&1 && [ -x /usr/local/go/bin/go ]; then
  PATH="/usr/local/go/bin:$PATH"
  export PATH
fi
GOTMPDIR="$dir/qgo-tmp" TMPDIR="$dir/qgo-tmp"
GOMAXPROCS=${GOMAXPROCS:-4}
flags=$(go env GOFLAGS)
case " $flags " in
*" -p=2 "*) GOFLAGS=$flags ;;
*) GOFLAGS="-p=2${flags:+ $flags}" ;;
esac
export GOTMPDIR TMPDIR GOMAXPROCS GOFLAGS
lock="$dir/go.lock"

# under a qgo.sh run that holds this very lock (inherited on fd 9): run now
if [ "${COMET_QGO_HELD:-}" = "$lock" ] && command -v flock >/dev/null 2>&1 &&
  flock -n 9 2>/dev/null; then
  exec go "$@"
fi

if ! command -v flock >/dev/null 2>&1; then
  echo "qgo: no flock(1), running without the queue" >&2
  exec nice -n 10 go "$@"
fi
exec 9>>"$lock"
if ! flock -n 9; then
  echo "qgo: waiting for another go run to finish (lslocks shows who holds $lock)" >&2
  flock 9
fi
# the lock is held: no run of ours is using the temp dir
find "$dir/qgo-tmp" -mindepth 1 -maxdepth 1 -mmin +720 -exec rm -rf {} + 2>/dev/null || true
COMET_QGO_HELD=$lock
export COMET_QGO_HELD
exec nice -n 10 go "$@"
