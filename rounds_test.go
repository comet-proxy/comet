package main

import "testing"

// rounds scales the iteration count of a random, differential or mutation
// test: n in a normal run, a tenth of it (at least one) under -race or
// -short. The race detector makes these single-goroutine loops five to ten
// times slower and finds nothing in them; a tenth of the rounds still
// reaches every path, and the normal run keeps the full count.
func rounds(n int) int {
	if raceEnabled || testing.Short() {
		return max(n/10, 1)
	}
	return n
}

// raceStride: under -race (not -short) the fixed corpora of pure,
// single-goroutine differential tests run one case in raceStride. The race
// detector instruments memory accesses to find unsynchronised ones between
// goroutines; in code that runs on one goroutine and shares nothing it has
// nothing to find, and only makes each case five to ten times slower. The
// normal run (CI runs it too) keeps every case, so the comparison with the
// reference stays complete; the -race run keeps a deterministic, evenly
// spread sample, the first case included. Where the sampled loop runs over
// a list again and again (once per template, cut, file or pre), the kept
// cases shift by the list's length each time, so every member of the list
// still runs at some point. 13 is prime and divides none of the corpus sizes (65536 byte pairs, 22
// or 24 needles, 5 formats, 6 names, 40 bodies a file, ...): a stride that
// shared a factor with one would skip the same members of it in every
// round, such as every odd second byte with 10.
const raceStride = 13

// raceSample picks the cases of a fixed corpus that run: all of them in a
// normal run, under -race the first and then every raceStride-th call to
// keep. A zero raceSample is ready to use; give each loop its own.
type raceSample struct{ n int }

func (s *raceSample) keep() bool {
	s.n++
	return !raceEnabled || s.n%raceStride == 1
}

// raceSpread is for a list of cases tried in each of n bodies: under -race
// case i runs in body i%n only, so every case and every body still run
// (a stride would leave most cases out with only a few bodies).
func raceSpread(i, body, n int) bool {
	return !raceEnabled || i%n == body%n
}
