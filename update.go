package main

// comet update: replace this binary with a release from GitHub, then put it in
// service without dropping a request when comet@ instances run (comet swap).
//
// It does what install.sh does: resolve the tag (latest by default), download
// comet_<tag>_<os>_<arch>.tar.gz and SHA256SUMS, check the checksum, and
// rename the new binary over the running one (safe: the running process
// keeps its inode). COMET_DOWNLOAD_BASE points it at a mirror.

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const updateMaxDownload = 64 << 20

func runUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	want := fs.String("version", "latest", "release tag to install")
	noSwap := fs.Bool("no-swap", false, "only replace the binary; do not run comet swap")
	force := fs.Bool("force", false, "reinstall even if this version is already running")
	if err := fs.Parse(args); err != nil {
		return err
	}
	base := downloadBase()
	hc := &http.Client{Timeout: 5 * time.Minute}

	tag := *want
	if tag == "latest" {
		var err error
		if tag, err = latestTag(context.Background(), hc, base); err != nil {
			return err
		}
	} else if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	if tag == version && !*force {
		fmt.Printf("comet %s is already installed (use -force to reinstall)\n", version)
		return nil
	}

	self, err := os.Executable()
	if err != nil {
		return err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return err
	}
	dir := filepath.Dir(self)
	if f, err := os.CreateTemp(dir, ".comet-update-*"); err != nil {
		return fmt.Errorf("%s is not writable (run with sudo): %w", dir, err)
	} else {
		f.Close()
		os.Remove(f.Name())
	}

	name := "comet_" + tag + "_" + runtime.GOOS + "_" + runtime.GOARCH
	fmt.Printf("downloading comet %s for %s/%s\n", tag, runtime.GOOS, runtime.GOARCH)
	sums, err := download(hc, base+"/download/"+tag+"/SHA256SUMS")
	if err != nil {
		return err
	}
	tgz, err := download(hc, base+"/download/"+tag+"/"+name+".tar.gz")
	if err != nil {
		return err
	}
	if err := checkSum(sums, name+".tar.gz", tgz); err != nil {
		return err
	}
	bin, err := untarFile(tgz, name+"/comet")
	if err != nil {
		return err
	}

	tmp := filepath.Join(dir, ".comet.new")
	if err := os.WriteFile(tmp, bin, 0o755); err != nil {
		return err
	}
	out, err := exec.Command(tmp, "version").Output()
	if err != nil || !bytes.Contains(out, []byte(tag)) {
		os.Remove(tmp)
		return fmt.Errorf("the downloaded binary does not run here (%v)", err)
	}
	if err := os.Rename(tmp, self); err != nil {
		os.Remove(tmp)
		return err
	}
	fmt.Printf("installed %s", out)

	switch {
	case *noSwap:
	case swapAvailable():
		return runSwap(nil)
	default:
		fmt.Println("restart comet to use it (with the comet@ instances, `comet swap` restarts without dropping requests)")
	}
	return nil
}

// swapAvailable reports whether comet@ instances are running.
func swapAvailable() bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	return len(runningInstances("comet")) > 0
}

func download(hc *http.Client, url string) ([]byte, error) {
	resp, err := hc.Get(url)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("download %s: HTTP %d", url, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, updateMaxDownload+1))
	if err == nil && len(b) > updateMaxDownload {
		err = errors.New("too large")
	}
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	return b, nil
}

// checkSum verifies data against its line in a sha256sum listing.
func checkSum(sums []byte, file string, data []byte) error {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == file {
			got := sha256.Sum256(data)
			if !strings.EqualFold(f[0], hex.EncodeToString(got[:])) {
				return fmt.Errorf("checksum mismatch for %s", file)
			}
			return nil
		}
	}
	return fmt.Errorf("%s is not listed in SHA256SUMS", file)
}

func untarFile(tgz []byte, path string) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err != nil {
			return nil, fmt.Errorf("archive has no %s: %v", path, err)
		}
		if h.Name == path && h.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, updateMaxDownload))
		}
	}
}

func downloadBase() string {
	return strings.TrimRight(env("COMET_DOWNLOAD_BASE", "https://github.com/comet-proxy/comet/releases"), "/")
}

// latestTag resolves the newest release from the /releases/latest redirect
// (to .../releases/tag/<tag>). The tag is read from Location without
// requesting the tag page, which an asset-only mirror may not serve; HEAD is
// tried first and GET when it does not yield a tag (some mirrors reject HEAD).
func latestTag(ctx context.Context, hc *http.Client, base string) (string, error) {
	c := *hc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var last error
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		u := base + "/latest"
		for hop := 0; hop < 5; hop++ {
			req, err := http.NewRequestWithContext(ctx, method, u, nil)
			if err != nil {
				return "", err
			}
			resp, err := c.Do(req)
			if err != nil {
				return "", fmt.Errorf("resolving the latest release: %w", err)
			}
			resp.Body.Close()
			loc, err := resp.Location()
			if err != nil {
				last = fmt.Errorf("no release found at %s (%s %s: %s, no redirect)", base, method, u, resp.Status)
				break
			}
			if tag := path.Base(loc.Path); strings.HasPrefix(tag, "v") && strings.Contains(loc.Path, "/tag/") {
				return tag, nil
			}
			u = loc.String() // a mirror's own redirect (another host, a trailing slash)
		}
	}
	if last == nil {
		last = fmt.Errorf("no release found at %s (too many redirects)", base)
	}
	return "", last
}

// newerVersion reports whether tag a (vX.Y.Z) is a later release than b.
// Anything that does not parse (a dev build, a pre-release) is never newer
// and never older, so it produces no notice.
func newerVersion(a, b string) bool {
	pa, oka := parseVersion(a)
	pb, okb := parseVersion(b)
	if !oka || !okb {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	f := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(f) != 3 {
		return out, false
	}
	for i, s := range f {
		if s == "" || strings.Trim(s, "0123456789") != "" {
			return out, false
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// checkLatest logs a notice when a newer release exists. It runs once, in the
// background after startup, and never affects serving: failures are only
// logged. COMET_UPDATE_CHECK=0 turns it off (offline hosts, mirrors).
func checkLatest(ctx context.Context) {
	if !envBool("COMET_UPDATE_CHECK", true) {
		return
	}
	if _, ok := parseVersion(version); !ok {
		return // dev build
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true}}
	tag, err := latestTag(ctx, hc, downloadBase())
	if err != nil {
		if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			logEvent("update check failed", "error", err.Error())
		}
		return
	}
	if newerVersion(tag, version) {
		logEvent("update available", "version", version, "latest", tag, "run", "sudo comet update")
	}
}
