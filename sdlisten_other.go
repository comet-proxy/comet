//go:build !linux

package main

import (
	"net"
	"os"
)

// Socket activation is a systemd (Linux) feature; elsewhere the plain
// FileListener is enough, since no other instance shares the socket.
func newSDListener(fd int) (net.Listener, error) {
	f := os.NewFile(uintptr(fd), "systemd-socket")
	defer f.Close()
	return net.FileListener(f)
}
