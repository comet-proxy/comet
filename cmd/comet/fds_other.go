//go:build !linux

package main

// openFDs: not counted here (0 leaves them out of /stats).
func openFDs() (int, uint64) { return 0, 0 }
