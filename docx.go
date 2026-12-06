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
	"strings"
)

const (
	docxMime        = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	docxMaxXMLBytes = 64 << 20 // decompressed document.xml (zip bomb guard)
	docxMaxText     = 1 << 20  // text kept per document
)

var errDocxNoBody = errors.New("main document part missing")

func isDocx(mime string, data []byte) bool {
	if mime == docxMime {
		return true
	}
	// zip with a word/ directory (declared type missing or generic)
	return len(data) > 4 && bytes.HasPrefix(data, []byte("PK\x03\x04")) && bytes.Contains(data[:min(len(data), 4096)], []byte("word/"))
}

// docxNormName normalizes a zip entry name for lookup: some writers use
// backslashes, a leading slash, or different letter case.
func docxNormName(n string) string {
	return strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(n, "\\", "/"), "/"))
}

// docxMainPart finds the main document part. It is usually word/document.xml,
// but the package says where it is: the officeDocument relationship in
// _rels/.rels, or the document.main content type in [Content_Types].xml (Word
// sometimes writes word/document2.xml). Last resort: the only
// word/document*.xml entry.
func docxMainPart(zr *zip.Reader) *zip.File {
	files := map[string]*zip.File{}
	for _, zf := range zr.File {
		files[docxNormName(zf.Name)] = zf
	}
	if f := files["word/document.xml"]; f != nil {
		return f
	}
	readSmall := func(name string) []byte {
		zf := files[name]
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
		} `xml:"Relationship"`
	}
	if xml.Unmarshal(readSmall("_rels/.rels"), &rels) == nil {
		for _, r := range rels.Rel {
			if strings.HasSuffix(r.Type, "/officeDocument") {
				if f := files[docxNormName(r.Target)]; f != nil {
					return f
				}
			}
		}
	}
	var types struct {
		Override []struct {
			PartName    string `xml:"PartName,attr"`
			ContentType string `xml:"ContentType,attr"`
		} `xml:"Override"`
	}
	if xml.Unmarshal(readSmall("[content_types].xml"), &types) == nil {
		for _, o := range types.Override {
			if strings.Contains(o.ContentType, "wordprocessingml.document.main+xml") {
				if f := files[docxNormName(o.PartName)]; f != nil {
					return f
				}
			}
		}
	}
	var found *zip.File
	for n, zf := range files {
		if strings.HasPrefix(n, "word/document") && strings.HasSuffix(n, ".xml") && !strings.Contains(n[len("word/"):], "/") {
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
		return "", false, err
	}
	doc := docxMainPart(zr)
	if doc == nil {
		return "", false, errDocxNoBody
	}
	rc, err := doc.Open()
	if err != nil {
		return "", false, err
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
			return "", false, err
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
