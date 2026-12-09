package main

import (
	"os"
	"strconv"
	"syscall"
)

// Address-space cap for the tools (macOS's sh rejects ulimit -v).
var imgToolMemLimit = `; ulimit -v ` + strconv.Itoa(imgToolMemKB)

// growPipe raises a pipe's buffer to 1 MiB (F_SETPIPE_SZ): with the default
// 64 KiB a PPM of a dozen MB takes hundreds of reads and wakeups. Failure only
// costs speed.
func growPipe(f *os.File) {
	const fSetPipeSz = 1031
	if rc, err := f.SyscallConn(); err == nil {
		_ = rc.Control(func(fd uintptr) {
			_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, fd, fSetPipeSz, 1<<20)
		})
	}
}
