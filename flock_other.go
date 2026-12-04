//go:build !unix

package main

// lockFile is a no-op where flock is missing: shared-cache updates then race,
// which costs at most an extra fetch.
func lockFile(string) func() { return func() {} }
