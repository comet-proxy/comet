//go:build !unix

package main

// lockFile is a no-op where flock is missing: there is nothing to wait for,
// so it never times out, and shared-cache updates race, which costs at most
// an extra fetch.
func lockFile(string, lockBound) (unlock func(), ok bool) { return func() {}, true }
