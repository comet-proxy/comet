//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

const imgToolsSupported = true

// runTools joins stages into a pipeline (each one's stdout to the next one's
// stdin), each tool started under the limits by sh, which execs it: the exit
// status is the tool's own. in goes to the first stdin; the last stdout comes
// back, a failure past maxOut bytes (hint presizes the buffer). All of them share a new process group,
// killed whole by cmd.Cancel on timeout; the timeout also closes the read end,
// so the read always returns. The environment is only PATH and LC_ALL. An
// error wrapping errImgToolTransient means the failure had nothing to do with
// the image (a signal, a tool that could not run): the pure-Go stand-in is not
// cached.
func (t *imgTools) runTools(in []byte, hint, maxOut int, stages ...[]string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), imgToolTimeout)
	defer cancel()
	limits := `ulimit -c 0; ulimit -t ` + strconv.Itoa(imgToolCPUSecs) + imgToolMemLimit + ` && exec "$@"`
	transient := func(err error) error { return fmt.Errorf("%w: %v", errImgToolTransient, err) }

	var files []*os.File // pipe ends the parent closes
	closeAll := func() {
		for _, f := range files {
			f.Close()
		}
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, transient(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, transient(err)
	}
	growPipe(inW)
	growPipe(outW)
	files = append(files, inR, outW)
	cmds := make([]*exec.Cmd, len(stages))
	stderrs := make([]bytes.Buffer, len(stages))
	pgid := 0
	var startErr error
	prevOut := inR
	for i, st := range stages {
		cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", limits, "sh"}, st...)...)
		cmd.Env = []string{"PATH=/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin", "LC_ALL=C"}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
		// Kill the group, by a known id: the first tool's group is its own pid
		// (Start sets Process before the goroutine watching ctx); later tools
		// copy it. Never 0: kill(0) would hit comet's own process group.
		if pgid == 0 {
			c := cmd
			cmd.Cancel = func() error { return killGroup(c.Process.Pid) }
		} else {
			g := pgid
			cmd.Cancel = func() error { return killGroup(g) }
		}
		cmd.WaitDelay = 2 * time.Second
		cmd.Stdin, cmd.Stderr = prevOut, &stderrs[i]
		if i == len(stages)-1 {
			cmd.Stdout = outW
		} else {
			r, w, err := os.Pipe()
			if err != nil {
				startErr = err
				break
			}
			growPipe(w)
			files = append(files, r, w)
			cmd.Stdout, prevOut = w, r
		}
		if err := cmd.Start(); err != nil {
			startErr = err
			break
		}
		if pgid == 0 {
			pgid = cmd.Process.Pid
		}
		cmds[i] = cmd
	}
	closeAll() // the children hold their own copies
	if startErr != nil {
		_ = killGroup(pgid)
		for _, c := range cmds {
			if c != nil {
				_ = c.Wait()
			}
		}
		inW.Close()
		outR.Close()
		imgToolLogErr("start", startErr, nil)
		return nil, transient(startErr)
	}
	stop := context.AfterFunc(ctx, func() { outR.Close() })
	go func() {
		_, _ = inW.Write(in) // EPIPE when a tool exits early: the exit status decides
		inW.Close()
	}()
	out := bytes.NewBuffer(make([]byte, 0, min(hint, maxOut)+bytes.MinRead))
	n, rerr := out.ReadFrom(io.LimitReader(outR, int64(maxOut)+1))
	stop()
	outR.Close() // past maxOut: the tool gets SIGPIPE / EPIPE
	werrs := make([]error, len(cmds))
	for i, c := range cmds {
		werrs[i] = c.Wait()
	}
	if ctx.Err() != nil {
		// Known slow inputs are refused up front (scan count, -maxscans); what
		// still times out is most likely the image itself. Treat it as the
		// image's result (the Go stand-in is cached) rather than paying again
		// on every turn.
		err := fmt.Errorf("timeout after %v", imgToolTimeout)
		imgToolLogErr(stages[0][0], err, nil)
		return nil, err
	}
	if n > int64(maxOut) { // we closed the read end: a SIGPIPE after this is ours
		err := fmt.Errorf("output over %d bytes", maxOut)
		imgToolLogErr(stages[len(stages)-1][0], err, nil)
		return nil, err
	}
	// A tool killed by a signal other than SIGPIPE, or that could not run,
	// makes the failure transient. Checked first: when the OOM killer takes
	// djpeg, cjpeg reads truncated input and exits 1 like for a bad image.
	for i, werr := range werrs {
		if werr != nil && exitTransient(werr) && !isSIGPIPE(werr) {
			imgToolLogErr(stages[i][0], werr, stderrs[i].Bytes())
			return nil, transient(werr)
		}
	}
	// djpeg refused an image over the scan limit: it is left as is (and not
	// handed to Go's decoder, which has no such limit).
	for i, werr := range werrs {
		if werr != nil && bytes.Contains(stderrs[i].Bytes(), []byte("maximum scans")) {
			return nil, fmt.Errorf("%w: %v", errImgRefused, werr)
		}
	}
	// The last tool that failed decides; an earlier one killed by SIGPIPE
	// because a later one exited first is not at fault.
	for i := len(cmds) - 1; i >= 0; i-- {
		werr := werrs[i]
		if werr == nil {
			continue
		}
		imgToolLogErr(stages[i][0], werr, stderrs[i].Bytes())
		if i < len(cmds)-1 && werrs[len(cmds)-1] == nil && isSIGPIPE(werr) {
			return nil, werr // a later tool exited cleanly but early: incomplete, the image fails
		}
		if exitTransient(werr) {
			return nil, transient(werr)
		}
		return nil, werr
	}
	if rerr != nil {
		imgToolLogErr("read", rerr, nil)
		return nil, rerr
	}
	return out.Bytes(), nil
}

// killGroup kills process group pgid; nothing for pgid <= 1 (kill(0) and
// kill(-1) would reach comet itself or every process).
func killGroup(pgid int) error {
	if pgid <= 1 {
		return os.ErrProcessDone
	}
	return syscall.Kill(-pgid, syscall.SIGKILL)
}

func isSIGPIPE(err error) bool {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() && ws.Signal() == syscall.SIGPIPE {
			return true
		}
	}
	return false
}

// exitTransient: killed by a signal (ulimit -t's SIGXCPU, the OOM killer, an
// outside kill) or an exit status from 126 up (sh could not run the tool). A
// tool's own error exit (bad image, CMYK, a warning, out of memory) is the
// same every time for an image.
func exitTransient(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return true
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return true
	}
	return ee.ExitCode() >= 126
}
