package main

// Word (.docx) -> plain text (COMET_DOCX_TEXT, default on). Copilot takes
// only text and images in chat content, so a docx attachment would otherwise
// become a placeholder. The body text of word/document.xml is kept:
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

var errDocxNoBody = errors.New("word/document.xml missing")

func isDocx(mime string, data []byte) bool {
	if mime == docxMime {
		return true
	}
	// zip with a word/ directory (declared type missing or generic)
	return len(data) > 4 && bytes.HasPrefix(data, []byte("PK\x03\x04")) && bytes.Contains(data[:min(len(data), 4096)], []byte("word/"))
}

// docxText extracts the body text; truncated reports the 1 MiB cut.
func docxText(data []byte) (text string, truncated bool, err error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", false, err
	}
	var doc *zip.File
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			doc = f
			break
		}
	}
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

// docxPart renders the text part sent upstream for a docx attachment.
func (s *server) docxPart(name string, data []byte) []byte {
	text, cut, err := docxText(data)
	if err != nil || text == "" {
		s.stats.docxFailed.Add(1)
		msg := "[Word document"
		if name != "" {
			msg += " " + name
		}
		msg += " could not be read"
		if err != nil {
			msg += ": " + err.Error()
		}
		return appendQuoted(nil, []byte(msg+"]"))
	}
	s.stats.docxConverted.Add(1)
	head := "[Word document"
	if name != "" {
		head += " " + name
	}
	head += ", converted to plain text; images and formatting are not included]\n"
	if cut {
		text += "\n[truncated at 1 MiB]"
	}
	return appendQuoted(nil, []byte(head+text))
}
