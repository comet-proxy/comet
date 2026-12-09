//go:build linux

package main

import (
	"encoding/binary"
	"syscall"
)

// openFDs is the number of open file descriptors (-1 when it cannot be
// read) and their soft limit (-1: none, exactJSON). From Linux 6.2 on the
// size of /proc/self/fd is that number: one stat, which needs no
// descriptor, so it still works when they have run out. Before, the size
// is 0 and the entries are counted (listFDs).
func openFDs() (int, int64) {
	var limit int64
	var rl syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl) == nil {
		limit = exactJSON(rl.Cur)
	}
	var st syscall.Stat_t
	if syscall.Stat("/proc/self/fd", &st) == nil && st.Size > 0 {
		return int(st.Size), limit
	}
	return listFDs(), limit
}

// listFDs counts the entries of /proc/self/fd, less the one reading them,
// without building their names; -1 when it cannot (with no descriptor
// left, it cannot open the directory).
func listFDs() int {
	fd, err := syscall.Open("/proc/self/fd", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1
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
			return -1
		}
		if k <= 0 {
			break
		}
		// linux_dirent64: inode (8 bytes), offset (8), record length (2),
		// type (1), the name and a NUL; the names are "." and ".." and
		// the descriptors' numbers
		for off := 0; off < k; {
			if off+20 > k {
				return -1
			}
			reclen := int(binary.NativeEndian.Uint16(buf[off+16:]))
			if reclen < 20 || off+reclen > k {
				return -1
			}
			if buf[off+19] != '.' {
				n++
			}
			off += reclen
		}
	}
	return n - 1
}
