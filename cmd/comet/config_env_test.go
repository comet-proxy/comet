package main

// Bad configuration is reported, never silently turned into other
// behaviour: a value the env helpers cannot parse warns and keeps the
// default, and a COMET_ variable comet does not know warns at serve
// startup (config.go). These tests set the environment: not parallel.

import (
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// warnMsgs is what ws say.
func warnMsgs(ws []envWarning) string {
	var b strings.Builder
	for _, w := range ws {
		b.WriteString(w.name + ": " + w.msg + "\n")
	}
	return b.String()
}

func TestEnvBoolParsing(t *testing.T) {
	takeEnvWarnings()
	for _, v := range []string{"1", "true", "TRUE", "Yes", "on", " On "} {
		t.Setenv("COMET_IMAGE_SHRINK", v)
		if !envBool("COMET_IMAGE_SHRINK", false) {
			t.Errorf("%q: false", v)
		}
	}
	for _, v := range []string{"0", "false", "False", "NO", "off"} {
		t.Setenv("COMET_IMAGE_SHRINK", v)
		if envBool("COMET_IMAGE_SHRINK", true) {
			t.Errorf("%q: true", v)
		}
	}
	t.Setenv("COMET_IMAGE_SHRINK", "")
	if !envBool("COMET_IMAGE_SHRINK", true) || envBool("COMET_IMAGE_SHRINK", false) {
		t.Error("empty must give the default")
	}
	if ws := takeEnvWarnings(); len(ws) != 0 {
		t.Errorf("good values warned:\n%s", warnMsgs(ws))
	}
}

// A typo keeps the default, on and off alike, and says so.
func TestBadEnvValuesKeepDefaults(t *testing.T) {
	takeEnvWarnings()
	t.Setenv("COMET_IMAGE_SHRINK", "ture")     // default on
	t.Setenv("COMET_FETCH_URLS", "enabled")    // default off
	t.Setenv("COMET_MAX_CONCURRENCY", "12k")   // int
	t.Setenv("COMET_KEEPALIVE", "25")          // duration without a unit
	t.Setenv("COMET_MAX_BODY", "lots")         // size
	t.Setenv("COMET_STRIP_PARTS", "off")       // good
	t.Setenv("COMET_CAPTURE_PER_HOUR", " 7 ")  // good
	t.Setenv("COMET_STREAM_EARLY_COMMIT", "0") // good
	c, err := loadConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !c.ImageShrink || c.FetchURLs || c.MaxConc != 512 || c.Keepalive.String() != "25s" || c.MaxBody != 16<<20 {
		t.Errorf("defaults not kept: shrink=%v fetch=%v conc=%d keepalive=%v maxbody=%d", c.ImageShrink, c.FetchURLs, c.MaxConc, c.Keepalive, c.MaxBody)
	}
	if c.StripParts || c.CapturePerHour != 7 || c.EarlyCommit != 0 {
		t.Errorf("good values not taken: strip=%v perhour=%d early=%v", c.StripParts, c.CapturePerHour, c.EarlyCommit)
	}
	got := warnMsgs(c.warnings)
	for _, want := range []string{
		`COMET_IMAGE_SHRINK: bad boolean COMET_IMAGE_SHRINK="ture" (want 1/true/yes/on or 0/false/no/off), using true`,
		`COMET_FETCH_URLS: bad boolean COMET_FETCH_URLS="enabled" (want 1/true/yes/on or 0/false/no/off), using false`,
		`COMET_MAX_CONCURRENCY: bad integer COMET_MAX_CONCURRENCY="12k", using 512`,
		`COMET_KEEPALIVE: bad duration COMET_KEEPALIVE="25", using 25s`,
		`COMET_MAX_BODY: bad size COMET_MAX_BODY="lots", using 16777216`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing warning %q in:\n%s", want, got)
		}
	}
	if n := len(c.warnings); n != 5 {
		t.Errorf("%d warnings, want 5:\n%s", n, got)
	}
	if ws := takeEnvWarnings(); len(ws) != 0 {
		t.Errorf("warnings left behind:\n%s", warnMsgs(ws))
	}
}

func TestUnknownEnvNames(t *testing.T) {
	if _, err := loadConfig(nil); err != nil { // records the names loadConfig reads
		t.Fatal(err)
	}
	ws := unknownEnvWarnings([]string{
		"PATH=/usr/bin",
		"COMET_KEEPALIVES=30s",
		"COMET_KEEPALIVES=31s", // once per name
		"COMET_LISTEN=0.0.0.0:8787",
		"COMET_UPDATE_CHECK=0",
		"COMET_INSTALL_DIR=/opt/bin",
		"COMET_QGO_HELD=/x/go.lock",
		"COMET_TOKEN=gho_secret",
		"COMET_ZZZ_NOTHING_LIKE_IT=s3cret",
		"COMET_=",
	})
	got := warnMsgs(ws)
	want := "COMET_KEEPALIVES: unknown variable COMET_KEEPALIVES, ignored (did you mean COMET_KEEPALIVE?)\n" +
		"COMET_TOKEN: COMET_TOKEN is no longer used (since 0.7.0), ignored\n" +
		"COMET_ZZZ_NOTHING_LIKE_IT: unknown variable COMET_ZZZ_NOTHING_LIKE_IT, ignored\n" +
		"COMET_: unknown variable COMET_, ignored\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "secret") || strings.Contains(got, "s3cret") {
		t.Error("a value was repeated")
	}
}

// reportConfig writes each warning once, as a "config warning" event even
// with COMET_LOG=off, and later warnings go out at once.
func TestReportConfigWarnings(t *testing.T) {
	lc := &logCapture{}
	addLogSink(t, lc)
	old := logMode.Load()
	logMode.Store("off")
	t.Cleanup(func() {
		logMode.Store(old)
		envReg.Lock()
		envReg.live = false
		envReg.Unlock()
	})
	takeEnvWarnings()
	t.Setenv("COMET_IMAGE_TRIM", "maybe")
	c, err := loadConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	reportConfig(c, []string{"COMET_MAX_BODYS=1", "COMET_LOG=access"})
	envBool("COMET_UPDATE_CHECK", true) // read when used: unparsable after startup
	logs := lc.String()
	for _, want := range []string{
		`event="config warning" var=COMET_IMAGE_TRIM detail="bad boolean COMET_IMAGE_TRIM=\"maybe\"`,
		`event="config warning" var=COMET_MAX_BODYS detail="unknown variable COMET_MAX_BODYS, ignored (did you mean COMET_MAX_BODY?)"`,
	} {
		if strings.Count(logs, want) != 1 {
			t.Errorf("want once %s in:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "COMET_UPDATE_CHECK") {
		t.Errorf("a good value warned:\n%s", logs)
	}
	t.Setenv("COMET_UPDATE_CHECK", "nope")
	envBool("COMET_UPDATE_CHECK", true)
	if !strings.Contains(lc.String(), `var=COMET_UPDATE_CHECK detail="bad boolean COMET_UPDATE_CHECK=\"nope\"`) {
		t.Errorf("a warning after startup did not go out:\n%s", lc.String())
	}
}

// With COMET_LOG_FILE the event goes to the file and a plain line to stderr
// (the journal under systemd).
func TestConfigWarningWithLogFile(t *testing.T) {
	dir := t.TempDir()
	lf, err := openRotFile(filepath.Join(dir, "comet.log"), 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	errf, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	logMu.Lock()
	oldOut, oldErr := logOut, os.Stderr
	logOut, os.Stderr = lf, errf
	logMu.Unlock()
	t.Cleanup(func() {
		logMu.Lock()
		logOut, os.Stderr = oldOut, oldErr
		logMu.Unlock()
		lf.f.Close()
		errf.Close()
	})
	writeConfigWarning(envWarning{"COMET_KEEPALIVES", "unknown variable COMET_KEEPALIVES, ignored"})
	file, _ := os.ReadFile(filepath.Join(dir, "comet.log"))
	stderr, _ := os.ReadFile(filepath.Join(dir, "stderr"))
	if !strings.Contains(string(file), `event="config warning" var=COMET_KEEPALIVES detail="unknown variable COMET_KEEPALIVES, ignored"`) {
		t.Errorf("log file: %q", file)
	}
	if string(stderr) != "comet: config warning: unknown variable COMET_KEEPALIVES, ignored\n" {
		t.Errorf("stderr: %q", stderr)
	}
}

func TestEditDistance(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"COMET_KEEPALIVES", "COMET_KEEPALIVE", 1}, {"COMET_LISTN", "COMET_LISTEN", 1}, {"COMET_LGO", "COMET_LOG", 2}, {"abc", "abc", 0}, {"COMET_X", "COMET_LISTEN", 3}} {
		if got := editDistance(c.a, c.b, 3); got != c.want {
			t.Errorf("%s/%s: %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

var cometNameRE = regexp.MustCompile(`COMET_[A-Z0-9_]*[A-Z0-9]`)

// TestEnvNamesKnown: every COMET_ name in a string literal of the sources
// is one comet knows, so the startup check never calls a variable comet
// reads unknown; and every name in envOtherNames is still used somewhere.
func TestEnvNamesKnown(t *testing.T) {
	if _, err := loadConfig(nil); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		var sc scanner.Scanner
		sc.Init(fset.AddFile(f, -1, len(src)), src, nil, 0)
		for {
			pos, tok, lit := sc.Scan()
			if tok == token.EOF {
				break
			}
			if tok != token.STRING {
				continue
			}
			for _, name := range cometNameRE.FindAllString(lit, -1) {
				if known, _ := envKnown(name); !known && envRetired[name] == "" {
					t.Errorf("%s: %s is not a COMET_ name comet knows: read it through env/envBool/envInt/envDur/envSize/envURLOff in loadConfig, "+
						"or, if it is read later or by another program, add it to envOtherNames in config.go (and document it in docs/configuration*.md)",
						fset.Position(pos), name)
				}
			}
		}
	}

	// the names in envOtherNames are used somewhere in the repository
	var corpus strings.Builder
	root := filepath.Join("..", "..")
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Base(p) == "config.go" || strings.HasPrefix(d.Name(), "CHANGELOG") {
			return nil
		}
		switch filepath.Ext(p) {
		case ".go", ".sh", ".yml", ".yaml", ".py", "":
			if b, err := os.ReadFile(p); err == nil && len(b) < 4<<20 {
				corpus.Write(b)
			}
		}
		return nil
	})
	all := corpus.String()
	for _, n := range envOtherNames {
		if !strings.Contains(all, n) {
			t.Errorf("%s is in envOtherNames but nothing uses it any more: remove it", n)
		}
	}
}
