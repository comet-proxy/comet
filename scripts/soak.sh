#!/usr/bin/env bash
# Soak test: 200 slow concurrent streams through comet against a local fake
# upstream for 5 minutes, then check /stats memory. Run before a release.
set -euo pipefail
cd "$(dirname "$0")/.."
DUR=${DUR:-300}; CONC=${CONC:-200}; LIMIT_MB=${LIMIT_MB:-60}
go test -c -o /tmp/comet-soak.test ./cmd/comet >/dev/null
COMET_SOAK_SECONDS=$DUR COMET_SOAK_CONC=$CONC COMET_SOAK_LIMIT_MB=$LIMIT_MB \
  /tmp/comet-soak.test -test.run '^TestSoak$' -test.v -test.timeout $((DUR + 120))s
