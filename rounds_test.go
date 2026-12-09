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
