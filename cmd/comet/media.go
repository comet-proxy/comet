package main

// Media preparation for the Gemini endpoint, run before translation:
//
//   - COMET_FETCH_URLS (default off): fileData parts with an http(s) fileUri
//     are downloaded (public addresses only, see fetchClient) and handled like
//     inline data. Off by default because it makes comet fetch URLs chosen by
//     clients.
//   - COMET_VIDEO_FRAMES (default off): video/* inline data (and downloaded
//     videos) become contact sheets: frames sampled evenly, 16 per JPEG in a
//     4x4 grid, at most COMET_VIDEO_MAX_SHEETS sheets. Copilot accepts images
//     but no video. Needs ffmpeg and ffprobe on the host, so it is off by
//     default; the comet binary itself stays dependency free.
//   - COMET_SVG_RENDER (default off): image/svg+xml inline data (also in tool
//     results) and downloaded SVGs that are not sent as text are rendered
//     to PNG with ffmpeg (svg.go).
//
// Results are keyed by the part's offset in the request body; the translator
// uses them in place of its own handling of that part.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	fetchMaxFiles   = 10
	fetchMaxTotal   = 64 << 20
	mediaTimeout    = 90 * time.Second
	videoMaxPerReq  = 4
	videoMaxInput   = 64 << 20
	videoFrameWidth = 384
)

var videoSem = make(chan struct{}, 2) // ffmpeg processes at once

type mediaTask struct {
	key  int // part offset
	kind byte
	uri  string
	mime string
	data []byte
}

// needsMedia is the cheap gate.
// bodyscan: gated: every scan sits behind a switch that is off by default
func (s *server) needsMedia(b []byte) bool {
	if s.cfg.FetchURLs && (bytes.Contains(b, []byte(`"fileData"`)) || bytes.Contains(b, []byte(`"file_data"`))) && bytes.Contains(b, []byte(`http`)) {
		return true
	}
	if s.cfg.SVGRender && (bytes.Contains(b, []byte(`svg`)) || bytes.Contains(b, []byte(`SVG`))) {
		return true
	}
	return s.cfg.VideoFrames && bytes.Contains(b, []byte(`video/`))
}

// prepareMedia downloads URLs and converts videos; nil when there is nothing to do.
func (s *server) prepareMedia(ctx context.Context, b []byte) map[int][]cpart {
	if !s.needsMedia(b) {
		return nil
	}
	var m [1]member
	if !scanTop(b, m[:], "contents") || !isArray(b, m[0].value) {
		return nil
	}
	var tasks []mediaTask
	videos := 0
	svgTask := func(p span) bool {
		if id := field2(b, p, "inlineData", "inline_data"); id.ok() && s.cfg.SVGRender &&
			isSVGMime(strValue(b, field2(b, id, "mimeType", "mime_type"))) {
			tasks = append(tasks, mediaTask{key: p.start, kind: 's', mime: svgMime, data: interior(b, field(b, id, "data"))})
			return true
		}
		return false
	}
	forEachElem(b, m[0].value, func(c span) bool {
		forEachElem(b, field(b, c, "parts"), func(p span) bool {
			if svgTask(p) {
				return true
			}
			if fr := field2(b, p, "functionResponse", "function_response"); fr.ok() && s.cfg.SVGRender {
				forEachElem(b, field(b, fr, "parts"), func(q span) bool {
					svgTask(q)
					return true
				})
				return true
			}
			if id := field2(b, p, "inlineData", "inline_data"); id.ok() && s.cfg.VideoFrames {
				mt := strings.ToLower(strValue(b, field2(b, id, "mimeType", "mime_type")))
				if strings.HasPrefix(mt, "video/") && videos < videoMaxPerReq {
					videos++
					tasks = append(tasks, mediaTask{key: p.start, kind: 'v', mime: mt, data: interior(b, field(b, id, "data"))})
				}
				return true
			}
			if fd := field2(b, p, "fileData", "file_data"); fd.ok() && s.cfg.FetchURLs {
				uri := strValue(b, field2(b, fd, "fileUri", "file_uri"))
				if (strings.HasPrefix(uri, "http://") || strings.HasPrefix(uri, "https://")) && len(tasks) < fetchMaxFiles {
					tasks = append(tasks, mediaTask{key: p.start, kind: 'f', uri: uri, mime: strings.ToLower(strValue(b, field2(b, fd, "mimeType", "mime_type")))})
				}
			}
			return true
		})
		return true
	})
	if len(tasks) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, mediaTimeout)
	defer cancel()
	// one budget for every SVG render of the request, semaphore waits included
	svgCtx, svgCancel := context.WithTimeout(ctx, svgReqBudget)
	defer svgCancel()
	out := make(map[int][]cpart, len(tasks))
	var mu sync.Mutex
	var wg sync.WaitGroup
	var total int64
	sem := make(chan struct{}, 4)
	for _, t := range tasks {
		wg.Add(1)
		go func(t mediaTask) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var parts []cpart
			switch t.kind {
			case 'v':
				raw, err := base64.StdEncoding.DecodeString(string(t.data))
				if err != nil {
					parts = noteParts("[video could not be decoded: invalid base64]")
					break
				}
				parts = s.videoParts(ctx, raw, t.mime)
			case 's':
				// nil on any failure: the translator falls back to text or a note
				if raw, err := decodeB64(strings.ReplaceAll(string(t.data), `\/`, "/")); err == nil {
					parts = s.svgParts(svgCtx, raw)
				}
			case 'f':
				parts = s.fetchParts(ctx, svgCtx, t.uri, t.mime, &mu, &total)
			}
			if parts != nil {
				mu.Lock()
				out[t.key] = parts
				mu.Unlock()
			}
		}(t)
	}
	wg.Wait()
	return out
}

func noteParts(msg string) []cpart {
	return []cpart{{text: appendQuoted(nil, []byte(msg))}}
}

// fetchParts downloads one fileData URL; nil leaves the part to the translator.
func (s *server) fetchParts(ctx, svgCtx context.Context, uri, declared string, mu *sync.Mutex, total *int64) []cpart {
	// the download is charged to the body budget while it is held
	buf, ctype, err := fetchURL(ctx, uri, s.cfg.FetchMaxBytes, s.bud)
	var data []byte
	if buf != nil {
		defer buf.release() // every part below copies what it keeps
		data = buf.b
	}
	if err == nil {
		mu.Lock()
		if *total+int64(len(data)) > fetchMaxTotal {
			err = publicMsg("per-request download limit reached")
		} else {
			*total += int64(len(data))
		}
		mu.Unlock()
	}
	if err != nil {
		s.stats.urlsFailed.Add(1)
		logEvent("fetch failed", "url", clip([]byte(redactURL(uri)), 200), "err", err.Error())
		return noteParts("[file " + redactURL(uri) + " could not be downloaded: " + fetchErrText(err) + "]")
	}
	s.stats.urlsFetched.Add(1)
	return s.downloadedParts(ctx, svgCtx, data, sniffMime(data, declared, ctype, uri), filepath.Base(redactURL(uri)))
}

// downloadedParts converts a downloaded file of type mt.
func (s *server) downloadedParts(ctx, svgCtx context.Context, data []byte, mt, name string) []cpart {
	// SVG sniffs as text/plain or text/xml: small simple ones go on as text
	// below, others are rendered (COMET_SVG_RENDER) or noted, not sent as
	// megabytes of markup
	if (isSVGMime(mt) || strings.HasPrefix(mt, "text/") || strings.HasSuffix(mt, "/xml")) && isSVG(data) {
		if _, ok := svgText(data); !ok {
			if s.cfg.SVGRender {
				if parts := s.svgParts(svgCtx, data); parts != nil {
					return parts
				}
			}
			return noteParts("[file " + name + " (" + svgMime + ") was downloaded but this type is not supported by Copilot]")
		}
		mt = "text/xml"
	}
	switch {
	case strings.HasPrefix(mt, "image/"):
		return []cpart{{img: true, mime: mt, data: []byte(base64.StdEncoding.EncodeToString(data))}}
	case strings.HasPrefix(mt, "video/"):
		if s.cfg.VideoFrames {
			return s.videoParts(ctx, data, mt)
		}
	case strings.HasPrefix(mt, "text/") || mt == "application/json" || mt == "application/xml":
		if utf8.Valid(data) && len(data) <= 1<<20 {
			return []cpart{{text: appendQuoted(nil, []byte("[file "+name+"]\n"+string(data)))}}
		}
	}
	if text, ok := s.attachmentText(mt, name, data); ok {
		return []cpart{{text: text}}
	}
	return noteParts("[file " + name + " (" + mt + ") was downloaded but this type is not supported by Copilot]")
}

// sniffMime prefers the content, then the declared type, then the response header and extension.
func sniffMime(data []byte, declared, ctype, uri string) string {
	if isDocx(declared, data) && (declared == docxMime || strings.HasSuffix(strings.ToLower(pathOf(uri)), ".docx") || strings.Contains(ctype, "wordprocessingml")) {
		return docxMime
	}
	got := http.DetectContentType(data)
	if i := strings.IndexByte(got, ';'); i > 0 {
		got = got[:i]
	}
	if strings.HasPrefix(got, "image/") || strings.HasPrefix(got, "video/") {
		return got
	}
	for _, c := range []string{declared, ctype} {
		if mt, _, err := mime.ParseMediaType(c); err == nil && mt != "" && mt != "application/octet-stream" {
			if strings.HasPrefix(mt, "image/") || strings.HasPrefix(mt, "video/") {
				break // the bytes did not confirm it
			}
			return mt
		}
	}
	if ext := filepath.Ext(pathOf(uri)); ext != "" {
		if mt := mime.TypeByExtension(ext); mt != "" {
			mt, _, _ = mime.ParseMediaType(mt)
			if !strings.HasPrefix(mt, "image/") && !strings.HasPrefix(mt, "video/") {
				return mt
			}
		}
	}
	return got
}

func pathOf(uri string) string {
	if u, err := url.Parse(uri); err == nil {
		return u.Path
	}
	return uri
}

// redactURL drops the query (signed URLs carry credentials there).
func redactURL(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return "(invalid URL)"
	}
	u.RawQuery, u.Fragment, u.User = "", "", nil
	return u.String()
}

// --- downloads: public addresses only ---

var errBlockedAddr = errors.New("address not allowed (private, loopback or link-local)")

func publicIP(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
		switch {
		case ip4[0] == 0, ip4[0] >= 240, // this network, reserved
			ip4[0] == 100 && ip4[1]&0xc0 == 64,          // 100.64/10 CGNAT
			ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 0, // 192.0.0/24
			ip4[0] == 198 && ip4[1]&0xfe == 18:          // 198.18/15 benchmarking
			return false
		}
	}
	if len(ip) == net.IPv6len {
		switch {
		case ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b, // 64:ff9b::/96 and 64:ff9b:1::/48 NAT64
			ip[0] == 0x20 && ip[1] == 0x02,         // 2002::/16 6to4
			ip[0] == 0xfe && ip[1]&0xc0 == 0xc0,    // fec0::/10 site-local
			bytes.Equal(ip[:12], make([]byte, 12)): // ::/96 IPv4-compatible
			return false
		}
	}
	return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified())
}

var fetchClient = &http.Client{
	Timeout: 60 * time.Second,
	Transport: &http.Transport{
		Proxy: nil, // a proxy would hide the address actually connected to
		DialContext: (&net.Dialer{
			Timeout: 10 * time.Second,
			Control: func(network, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return err
				}
				if ip := net.ParseIP(host); ip == nil || !publicIP(ip) {
					return errBlockedAddr
				}
				return nil
			},
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		MaxIdleConns:          8,
		IdleConnTimeout:       30 * time.Second,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return publicMsg("too many redirects")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return publicMsg("redirect to a non-http URL")
		}
		return nil
	},
}

func fetchURL(ctx context.Context, uri string, maxBytes int64, bud *budget) (*bodyBuf, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return nil, "", publicMsg("invalid URL") // the error would quote the URL, query included
	}
	req.Header.Set("User-Agent", "comet/"+version)
	resp, err := fetchClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, "", publicMsg("HTTP " + strconv.Itoa(resp.StatusCode))
	}
	bb, err := readBody(ctx, resp.Body, resp.ContentLength, maxBytes, bud, 5*time.Second)
	switch {
	case errors.Is(err, errTooLarge):
		return nil, "", publicMsg(fmt.Sprintf("file larger than %d bytes", maxBytes))
	case errors.Is(err, errBudget):
		return nil, "", publicMsg("server busy")
	case err != nil:
		return nil, "", err
	}
	return bb, resp.Header.Get("Content-Type"), nil
}

// fetchErrText is what the model (and so the client) is told about a failed
// download: the reasons comet composed, or the class of a network error,
// which would name comet's own address, the resolver's, or the private
// address a refused host resolved to.
func fetchErrText(err error) string {
	if errors.Is(err, errBlockedAddr) {
		return errBlockedAddr.Error()
	}
	var pe publicError
	if errors.As(err, &pe) {
		return pe.publicText()
	}
	return netWords(err, "the server")
}

// --- video contact sheets (ffmpeg) ---

// looksLikeMediaScript: ffmpeg detects formats by content, and playlists or
// concat scripts can make it open other files or URLs. Such input is refused.
// bodyscan: bounded: the first 1 KiB of a downloaded or inline file
func looksLikeMediaScript(b []byte) bool {
	head := bytes.TrimSpace(b[:min(len(b), 1024)])
	if bytes.HasPrefix(head, []byte("#EXTM3U")) || bytes.HasPrefix(head, []byte("ffconcat")) || bytes.Contains(head, []byte("#EXT-X-")) {
		return true
	}
	// text-only input is not a video container
	return utf8.Valid(head) && bytes.IndexByte(head, 0) < 0
}

func (s *server) videoParts(ctx context.Context, data []byte, mt string) []cpart {
	parts, err := s.videoSheets(ctx, data, mt)
	if err != nil {
		s.stats.videoFailed.Add(1)
		logEvent("video conversion failed", "mime", mt, "bytes", strconv.Itoa(len(data)), "err", err.Error())
		// the error may hold a temporary path or ffmpeg's output: the log has it
		return noteParts("[video (" + mt + ") could not be converted to frames: " + publicTextOr(err, "conversion failed") + "]")
	}
	s.stats.videoConverted.Add(1)
	return parts
}

func (s *server) videoSheets(ctx context.Context, data []byte, mt string) ([]cpart, error) {
	if len(data) > videoMaxInput {
		return nil, publicMsg(fmt.Sprintf("video larger than %d bytes", videoMaxInput))
	}
	if looksLikeMediaScript(data) {
		return nil, publicMsg("not a video file")
	}
	select {
	case videoSem <- struct{}{}:
		defer func() { <-videoSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	dir, err := os.MkdirTemp("", "comet-video-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "in")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	dur := 0.0
	var pixFmt, colorRange string // for error messages
	if o, err := exec.CommandContext(ctx, s.cfg.FFprobe, "-v", "error", "-protocol_whitelist", "file", "-select_streams", "v:0",
		"-show_entries", "format=duration:stream=pix_fmt,color_range", "-of", "default=noprint_wrappers=1", in).Output(); err == nil {
		for _, line := range strings.Split(string(o), "\n") {
			k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
			switch k {
			case "duration":
				dur, _ = strconv.ParseFloat(v, 64)
			case "pix_fmt":
				pixFmt = v
			case "color_range":
				colorRange = v
			}
		}
	} else if errors.Is(err, exec.ErrNotFound) {
		return nil, publicMsg("ffprobe not found (COMET_FFPROBE)")
	}
	sheets := s.cfg.VideoSheets
	fps := 1.0
	if dur > 0 {
		fps = min(1.0, float64(sheets*16)/dur)
		sheets = min(sheets, int(dur*fps/16)+1)
	}
	// The sheets are pinned to full-range 4:2:0 (yuvj420p). Frames tagged
	// limited range reach the encoder as such, and ffmpeg 8's mjpeg encoder
	// then refuses to start ("Non full-range YUV is non-standard", exit 234).
	// "-strict unofficial" lets it start whatever the tags say; the filter
	// pin makes sure what it writes really is full range, since Go's JPEG
	// decoder (and most viewers) ignore the range and would show limited
	// range washed out. Neither is enough alone.
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, s.cfg.FFmpeg, "-nostdin", "-v", "error", "-protocol_whitelist", "file",
		"-i", in, "-an",
		"-vf", fmt.Sprintf("fps=%.6f,scale=%d:-2:out_range=full,tile=4x4,format=yuvj420p", fps, videoFrameWidth),
		"-frames:v", strconv.Itoa(sheets), "-q:v", "5", "-strict", "unofficial", filepath.Join(dir, "sheet%02d.jpg"))
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, publicMsg("ffmpeg not found (COMET_FFMPEG)")
		}
		src := ""
		if pixFmt != "" {
			src = " (source " + pixFmt
			if colorRange != "" {
				src += ", range " + colorRange
			}
			src += ")"
		}
		// ffmpeg's output names the temporary file: the client gets the exit
		// and the source format only
		return nil, &withPublic{"ffmpeg failed" + src, fmt.Errorf("ffmpeg%s: %v: %s", src, err, clip(bytes.TrimSpace(stderr.Bytes()), 200))}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "sheet*.jpg"))
	sort.Strings(files)
	if len(files) == 0 {
		return nil, publicMsg("no frames decoded")
	}
	every := 1 / fps
	note := fmt.Sprintf("[video (%s", mt)
	if dur > 0 {
		note += fmt.Sprintf(", %.0f s long", dur)
	}
	note += fmt.Sprintf("), shown as %d contact sheet(s): each is a 4x4 grid of frames sampled every %.1f s, in reading order (left to right, top to bottom). Audio is not included.]", len(files), every)
	parts := noteParts(note)
	for _, f := range files {
		img, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		parts = append(parts, cpart{img: true, mime: "image/jpeg", data: []byte(base64.StdEncoding.EncodeToString(img))})
	}
	return parts, nil
}
