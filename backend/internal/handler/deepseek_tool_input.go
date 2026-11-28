package handler

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"

	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/tidwall/gjson"
)

type deepSeekInput struct {
	prompt, model string
	units         int
}

func validateDeepSeekInput(tool, ct string, body []byte) (in deepSeekInput, err error) {
	media, params, parseErr := mime.ParseMediaType(ct)
	if ct != "" && parseErr != nil {
		return in, errors.New("Invalid Content-Type")
	}
	if tool == "asr" || tool == "ocr" {
		if media != "multipart/form-data" || params["boundary"] == "" {
			return in, errors.New("multipart/form-data with a boundary is required")
		}
		return deepSeekUpload(tool, params["boundary"], body)
	}
	if tool == "tts" && len(body) > 64<<10 {
		return in, &http.MaxBytesError{Limit: 64 << 10}
	}
	if media != "application/json" && (ct != "" || tool == "tts") {
		return in, errors.New("Content-Type must be application/json")
	}
	if !utf8.Valid(body) || !json.Valid(body) || !gjson.ParseBytes(body).IsObject() {
		return in, errors.New("A JSON object is required")
	}
	field := map[string]string{"search": "query", "fetch": "url", "tts": "text"}[tool]
	seen := map[string]bool{}
	gjson.ParseBytes(body).ForEach(func(k, x gjson.Result) bool {
		name := k.String()
		lower := strings.ToLower(name)
		if lower != field && lower != "model" && (tool != "tts" || (lower != "voice_id" && lower != "format" && lower != "filter_markdown")) {
			return true
		}
		if seen[lower] || name != lower {
			err = errors.New("Ambiguous request field")
			return false
		}
		seen[lower] = true
		switch name {
		case field:
			if x.Type != gjson.String || strings.TrimSpace(x.Str) == "" {
				err = errors.New(field + " must be a nonempty string")
			} else {
				in.prompt = x.Str
			}
		case "model":
			if x.Type != gjson.String || strings.TrimSpace(x.Str) == "" {
				err = errors.New("Invalid model hint")
			} else {
				in.model = strings.TrimSpace(x.Str)
			}
		case "format":
			if x.Type != gjson.String || (x.Str != "wav" && x.Str != "pcm") {
				err = errors.New("Unsupported audio format")
			}
		case "voice_id":
			if x.Type != gjson.String || (x.Str != "stella" && x.Str != "tide") {
				err = errors.New("Unsupported voice_id")
			}
		case "filter_markdown":
			if x.Type != gjson.True && x.Type != gjson.False {
				err = errors.New("filter_markdown must be boolean")
			}
		}
		return err == nil
	})
	if err != nil {
		return in, err
	}
	if in.prompt == "" {
		return in, errors.New(field + " is required")
	}
	in.units = 1
	if tool == "tts" {
		in.units = service.DeepSeekToolTTSInputUnits(body)
		if in.units > 10000 {
			return in, errors.New("text exceeds the 10,000 billable character limit")
		}
	}
	return in, nil
}
func deepSeekUpload(tool, boundary string, body []byte) (in deepSeekInput, err error) {
	limit := int64(8 << 20)
	if tool == "ocr" {
		limit = 100 << 20
	}
	if int64(len(body)) > limit+1<<20 {
		return in, &http.MaxBytesError{Limit: limit + 1<<20}
	}
	r := multipart.NewReader(bytes.NewReader(body), boundary)
	seen := map[string]bool{}
	for {
		part, e := r.NextRawPart()
		if e == io.EOF {
			break
		}
		if e != nil {
			return in, errors.New("Invalid multipart body")
		}
		name := part.FormName()
		if seen[name] || part.Header.Get("Content-Transfer-Encoding") != "" {
			return in, errors.New("Duplicate or encoded multipart field")
		}
		seen[name] = true
		switch name {
		case "purpose":
			if tool != "ocr" || part.FileName() != "" {
				return in, errors.New("Unexpected purpose field")
			}
			value, e := io.ReadAll(io.LimitReader(part, 32))
			if e != nil || (string(value) != "text_recognition" && string(value) != "rich_layout_recognition") {
				return in, errors.New("purpose must be text_recognition or rich_layout_recognition")
			}
		case "file":
			if part.FileName() == "" {
				return in, errors.New("Expected a file upload")
			}
			header, e := io.ReadAll(io.LimitReader(part, 64<<10))
			if e != nil || len(header) == 0 {
				return in, errors.New("Empty or unreadable file")
			}
			n, e := io.Copy(io.Discard, part)
			if e != nil {
				return in, errors.New("Invalid file part")
			}
			size := n + int64(len(header))
			if size > limit {
				return in, &http.MaxBytesError{Limit: limit}
			}
			in.units = deepSeekUploadUnits(tool, part.FileName(), header, size)
			if in.units == 0 {
				return in, errors.New("Unsupported file format")
			}
		default:
			return in, errors.New("Unexpected multipart field")
		}
	}
	if !seen["file"] || (tool == "ocr" && !seen["purpose"]) {
		return in, errors.New("Missing required multipart field")
	}
	return in, nil
}

// Identify supported containers without trusting the part MIME header or allocating
// a second upload-sized buffer. The provider performs full document/audio decoding.
func deepSeekUploadUnits(tool, name string, h []byte, size int64) int {
	if tool == "asr" {
		if len(h) >= 28 && string(h[:4]) == "OggS" && int(h[26])+27+8 <= len(h) && string(h[27+int(h[26]):27+int(h[26])+8]) == "OpusHead" {
			return 120
		}
		if len(h) < 36 || string(h[:4]) != "RIFF" || string(h[8:12]) != "WAVE" {
			return 0
		}
		for off := 12; off+8 <= len(h); {
			k := string(h[off : off+4])
			n := int(binary.LittleEndian.Uint32(h[off+4:]))
			off += 8
			if n > len(h)-off {
				break
			}
			if k == "fmt " && n >= 16 && binary.LittleEndian.Uint16(h[off:]) == 1 && binary.LittleEndian.Uint16(h[off+14:]) == 16 {
				return 120
			}
			off += n + n%2
		}
		return 0
	}
	mt := http.DetectContentType(h)
	// net/http does not sniff classic TIFF in either byte order.
	if len(h) >= 8 && (bytes.HasPrefix(h, []byte("II\x2a\x00")) || bytes.HasPrefix(h, []byte("MM\x00\x2a"))) {
		return 1
	}
	switch mt {
	case "image/jpeg", "image/png", "image/gif", "image/bmp", "image/webp":
		return 1
	}
	ext := strings.ToLower(filepath.Ext(name))
	office := (ext == ".docx" || ext == ".pptx") && bytes.HasPrefix(h, []byte("PK\x03\x04")) || (ext == ".doc" || ext == ".ppt") && bytes.HasPrefix(h, []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"))
	if office || mt == "application/pdf" {
		return int(min(1000, (size+(100<<10)-1)/(100<<10)))
	}
	return 0
}
