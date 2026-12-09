//go:build linux

package main

import (
	"encoding/binary"
	"syscall"
)

// openFDs is the number of open file descriptors, the entries of
// /proc/self/fd less the one reading it (-1 when it cannot be read),
// counted without building their names, and their soft limit.
func openFDs() (int, uint64) {
	var limit uint64
	var rl syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl) == nil {
		limit = rl.Cur
	}
	fd, err := syscall.Open("/proc/self/fd", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, limit
	}
	defer syscall.Close(fd)
	var buf [8 << 10]byte
	n := 0
	for {
		k, err := syscall.ReadDirent(fd, buf[:])
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return -1, limit
		}
		if k <= 0 {
			break
		}
		// linux_dirent64: inode (8 bytes), offset (8), record length (2),
		// type (1), the name and a NUL; the names are "." and ".." and
		// the descriptors' numbers
		for off := 0; off < k; {
			if off+20 > k {
				return -1, limit
			}
			reclen := int(binary.NativeEndian.Uint16(buf[off+16:]))
			if reclen < 20 || off+reclen > k {
				return -1, limit
			}
			if buf[off+19] != '.' {
				n++
			}
			off += reclen
		}
	}
	return n - 1, limit
}
