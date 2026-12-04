package main

// comet update: replace this binary with a release from GitHub, then put it in
// service without dropping a request when comet@a / comet@b run (comet swap).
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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	base := strings.TrimRight(env("COMET_DOWNLOAD_BASE", "https://github.com/comet-proxy/comet/releases"), "/")
	hc := &http.Client{Timeout: 5 * time.Minute}

	tag := *want
	if tag == "latest" {
		// /releases/latest redirects to /releases/tag/<tag>
		resp, err := hc.Get(base + "/latest")
		if err != nil {
			return fmt.Errorf("resolving the latest release: %w", err)
		}
		resp.Body.Close()
		tag = filepath.Base(resp.Request.URL.Path)
		if !strings.HasPrefix(tag, "v") {
			return fmt.Errorf("no release found at %s (got %q)", base, tag)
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
		fmt.Println("restart comet to use it (with comet@a / comet@b, `comet swap` restarts without dropping requests)")
	}
	return nil
}

// swapAvailable reports whether comet@a or comet@b is running.
func swapAvailable() bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	return unitState("comet@a.service") == "active" || unitState("comet@b.service") == "active"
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
