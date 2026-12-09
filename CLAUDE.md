# Working on comet

- Run every go command (build, vet, test, bench) through `scripts/qgo.sh`, e.g. `scripts/qgo.sh test -race ./...`, never `go` directly. It queues runs from all checkouts, worktrees and sessions on the machine behind one lock, and keeps build temp files off `/tmp`. Subagents get the same rule in their brief.
- Do not run go commands in the background or in parallel; benchmarks filtered, `-benchtime` ≤ 1s, `-count` ≤ 3.
