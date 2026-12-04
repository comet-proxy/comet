//go:build linux

package main

// The listener for a socket passed by systemd.
//
// comet@a, comet@b and systemd share one open file description for the
// listening socket, and O_NONBLOCK belongs to that description, not to a
// process. Two things clear it while another instance is serving:
//
//   - systemd, when it spawns an instance, applies the unit's NonBlocking=
//     (default no: clear O_NONBLOCK), even if that instance then fails;
//   - Go's net.FileListener calls (*os.File).Fd, which switches the file to
//     blocking mode before it dups it.
//
// A blocking description makes the running instance's next accept4 block in
// the kernel instead of parking in the netpoller, and closing the listener
// then waits for that accept: the drain hung until the next connection came.
// Measured with comet@a/b: one failed spawn of comet@b left the socket
// blocking for comet@a.
//
// So the units set NonBlocking=yes, and this listener never calls Fd: it waits
// for readiness through the file's RawConn (the netpoller) and sets O_NONBLOCK
// again before each accept4, which also covers units without NonBlocking=yes.

import (
	"errors"
	"net"
	"os"
	"sync/atomic"
	"syscall"
)

type sdListener struct {
	f      *os.File
	rc     syscall.RawConn
	addr   net.Addr
	closed atomic.Bool
}

func newSDListener(fd int) (*sdListener, error) {
	if err := syscall.SetNonblock(fd, true); err != nil {
		return nil, err
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		return nil, os.NewSyscallError("getsockname", err)
	}
	f := os.NewFile(uintptr(fd), "systemd-socket") // non-blocking: registered with the netpoller
	rc, err := f.SyscallConn()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &sdListener{f: f, rc: rc, addr: sockaddrToTCP(sa)}, nil
}

func sockaddrToTCP(sa syscall.Sockaddr) net.Addr {
	switch a := sa.(type) {
	case *syscall.SockaddrInet4:
		return &net.TCPAddr{IP: append(net.IP(nil), a.Addr[:]...), Port: a.Port}
	case *syscall.SockaddrInet6:
		return &net.TCPAddr{IP: append(net.IP(nil), a.Addr[:]...), Port: a.Port}
	case *syscall.SockaddrUnix:
		return &net.UnixAddr{Name: a.Name, Net: "unix"}
	}
	return &net.TCPAddr{}
}

func (l *sdListener) Accept() (net.Conn, error) {
	for {
		var nfd int
		var aerr error
		err := l.rc.Read(func(fd uintptr) bool {
			_ = syscall.SetNonblock(int(fd), true)
			nfd, _, aerr = syscall.Accept4(int(fd), syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC)
			return aerr != syscall.EAGAIN // EAGAIN: wait for the netpoller
		})
		if err != nil {
			if l.closed.Load() || errors.Is(err, os.ErrClosed) {
				return nil, net.ErrClosed
			}
			return nil, err
		}
		switch aerr {
		case nil:
		case syscall.ECONNABORTED, syscall.EINTR:
			continue // the client gave up before we accepted
		default:
			return nil, os.NewSyscallError("accept4", aerr)
		}
		f := os.NewFile(uintptr(nfd), "")
		c, err := net.FileConn(f) // dups the fd; the accepted socket is ours alone
		f.Close()
		if err != nil {
			continue
		}
		return c, nil
	}
}

// Close stops accepting. The socket itself stays open in systemd and in the
// other instance.
func (l *sdListener) Close() error {
	if l.closed.Swap(true) {
		return nil
	}
	return l.f.Close()
}

func (l *sdListener) Addr() net.Addr { return l.addr }
