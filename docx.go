package main

// Word (.docx) -> plain text (COMET_DOCX_TEXT, default on), registered as a
// textConverter in attach.go. The body text of the main document part (usually
// word/document.xml, located through the package relationships) is kept:
// paragraphs, line breaks, tabs and table cells. Images, headers, footers,
// comments and formatting are not.

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"net/url"
	"path"
	"regexp"
	"strings"
)

const (
	docxMime        = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	docxMaxXMLBytes = 64 << 20 // decompressed document.xml (zip bomb guard)
	docxMaxText     = 1 << 20  // text kept per document
)

// Conversion errors carry fixed text only: they go into the log and into the
// note the model sees, so nothing from the file (names, XML) may appear in them.
var (
	errDocxNotZip   = errors.New("not a valid .docx (zip) file")
	errDocxNoBody   = errors.New("main document part missing")
	errDocxBadXML   = errors.New("the document XML is malformed")
	errDocxReadPart = errors.New("the document part cannot be decoded")
)

// docxStableErr: docxText reads only the bytes it is given, so each of its
// errors follows from the file and a failed conversion may be cached.
func docxStableErr(err error) bool {
	return errors.Is(err, errDocxNotZip) || errors.Is(err, errDocxNoBody) ||
		errors.Is(err, errDocxBadXML) || errors.Is(err, errDocxReadPart)
}

// bodyscan: bounded: the first 4 KiB of a decoded file
func isDocx(mime string, data []byte) bool {
	if mime == docxMime {
		return true
	}
	// zip with a word/ directory (declared type missing or generic)
	return len(data) > 4 && bytes.HasPrefix(data, []byte("PK\x03\x04")) && bytes.Contains(data[:min(len(data), 4096)], []byte("word/"))
}

// docxNormName normalizes a zip entry or part name for lookup: some writers use
// backslashes, a leading slash, or different letter case.
func docxNormName(n string) string {
	return strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(n, "\\", "/"), "/"))
}

// docxPartName resolves a relationship target or part name (relative to the
// package root, possibly percent-encoded or with ./ and ..) to an entry name;
// case is kept so an exact entry can win over a case-shadowed one.
func docxPartName(n string) string {
	if u, err := url.PathUnescape(n); err == nil {
		n = u
	}
	return strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(n, "\\", "/")), "/")
}

var docxLoneMain = regexp.MustCompile(`^word/document\d*\.xml$`)

// docxMainPart finds the main document part as Word does: the officeDocument
// relationship in _rels/.rels first, then word/document.xml, then the main
// content type in [Content_Types].xml (Word sometimes writes
// word/document2.xml), and last the only word/document<N>.xml entry. An exact
// entry name wins over a normalized one, and the first of duplicates wins.
func docxMainPart(zr *zip.Reader) *zip.File {
	exact := map[string]*zip.File{}
	norm := map[string]*zip.File{}
	for _, zf := range zr.File {
		if _, ok := exact[zf.Name]; !ok {
			exact[zf.Name] = zf
		}
		if k := docxNormName(zf.Name); norm[k] == nil {
			norm[k] = zf
		}
	}
	lookup := func(name string) *zip.File {
		if f := exact[name]; f != nil {
			return f
		}
		return norm[docxNormName(name)]
	}
	readSmall := func(name string) []byte {
		zf := lookup(name)
		if zf == nil {
			return nil
		}
		rc, err := zf.Open()
		if err != nil {
			return nil
		}
		defer rc.Close()
		b, _ := io.ReadAll(io.LimitReader(rc, 1<<20))
		return b
	}
	var rels struct {
		Rel []struct {
			Type   string `xml:"Type,attr"`
			Target string `xml:"Target,attr"`
			Mode   string `xml:"TargetMode,attr"`
		} `xml:"Relationship"`
	}
	if xml.Unmarshal(readSmall("_rels/.rels"), &rels) == nil {
		for _, r := range rels.Rel {
			if strings.HasSuffix(r.Type, "/officeDocument") && !strings.EqualFold(r.Mode, "External") {
				if f := lookup(docxPartName(r.Target)); f != nil {
					return f
				}
			}
		}
	}
	if f := lookup("word/document.xml"); f != nil {
		return f
	}
	var types struct {
		Override []struct {
			PartName    string `xml:"PartName,attr"`
			ContentType string `xml:"ContentType,attr"`
		} `xml:"Override"`
	}
	if xml.Unmarshal(readSmall("[content_types].xml"), &types) == nil {
		for _, o := range types.Override {
			// wordprocessingml.document / .template, ms-word macro-enabled variants
			ct := strings.ToLower(o.ContentType)
			if strings.HasSuffix(ct, ".main+xml") && strings.Contains(ct, "word") {
				if f := lookup(docxPartName(o.PartName)); f != nil {
					return f
				}
			}
		}
	}
	var found *zip.File
	for n, zf := range norm {
		if docxLoneMain.MatchString(n) {
			if found != nil {
				return nil
			}
			found = zf
		}
	}
	return found
}

// docxText extracts the body text; truncated reports the 1 MiB cut.
func docxText(data []byte) (text string, truncated bool, err error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", false, errDocxNotZip
	}
	doc := docxMainPart(zr)
	if doc == nil {
		return "", false, errDocxNoBody
	}
	rc, err := doc.Open()
	if err != nil {
		return "", false, errDocxReadPart
	}
	defer rc.Close()
	dec := xml.NewDecoder(io.LimitReader(rc, docxMaxXMLBytes))
	var sb strings.Builder
	inText := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if sb.Len() > 0 {
				break // keep what we have from a truncated document
			}
			var se *xml.SyntaxError
			if errors.As(err, &se) {
				return "", false, errDocxBadXML
			}
			return "", false, errDocxReadPart
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "t":
				inText = true
			case "tab":
				sb.WriteByte('\t')
			case "br", "cr":
				sb.WriteByte('\n')
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "p", "tr":
				sb.WriteByte('\n')
			case "tc":
				sb.WriteByte('\t')
			}
		case xml.CharData:
			if inText {
				sb.Write(t)
			}
		}
		if sb.Len() > docxMaxText {
			truncated = true
			break
		}
	}
	text = sb.String()
	if len(text) > docxMaxText {
		text = strings.ToValidUTF8(text[:docxMaxText], "")
	}
	// collapse runs of blank lines
	for strings.Contains(text, "\n\n\n") {
		text = strings.ReplaceAll(text, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(text), truncated, nil
}
