# Working on comet

The maintainers' development machines are shared by several sessions and services, so:

- Run every go command (build, vet, test, bench) through `scripts/qgo.sh`, e.g. `scripts/qgo.sh test -race ./...`, never `go` directly. It queues runs from all checkouts, worktrees and sessions on the machine behind one lock (where `flock` exists) and keeps build and test temp files off `/tmp` (in `~/.cache/comet-queue/qgo-tmp`, pruned after 12 h). Subagents get the same rule in their brief.
- Do not run go commands in the background or in parallel; benchmarks filtered, `-benchtime` ≤ 1s, `-count` ≤ 3.
