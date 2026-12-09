//go:build !unix

package main

import (
	"errors"
)

// No /bin/sh or process groups here: images are shrunk in Go.
const imgToolsSupported = false

func (t *imgTools) runTools([]byte, int, int, ...[]string) ([]byte, error) {
	return nil, errors.New("image tools not supported on this platform")
}
