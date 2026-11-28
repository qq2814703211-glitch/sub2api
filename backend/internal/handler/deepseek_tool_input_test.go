package handler

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeepSeekToolTTSAdmission(t *testing.T) {
	body := `{"text":"` + strings.Repeat("好", 5_000) + `"}`
	in, err := validateDeepSeekInput("tts", "application/json", []byte(body))
	require.NoError(t, err)
	require.Equal(t, 10_000, in.units)
	for _, bad := range []string{
		`{"text":"` + strings.Repeat("好", 5_001) + `"}`, `{"text":" "}`, `{"text":5}`, `{"text":"a","Text":"b"}`,
		`{"text":"a","format":"zip"}`, `{"text":"a","filter_markdown":1}`, `{"text":"a","voice_id":"unknown"}`,
	} {
		_, err = validateDeepSeekInput("tts", "application/json", []byte(bad))
		require.Error(t, err)
	}
	_, err = validateDeepSeekInput("tts", "application/json", []byte(body+strings.Repeat(" ", 64<<10)))
	require.ErrorAs(t, err, new(*http.MaxBytesError))
}

func TestDeepSeekToolUploadAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, tool, purpose, file string
		extra                     bool
	}{
		{"unknown container", "asr", "", "not a WAV", false},
		{"unsupported purpose", "ocr", "rich_layout_recognition", "%PDF-1.4", false},
		{"extra parameter", "ocr", "text_recognition", "%PDF-1.4", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body bytes.Buffer
			w := multipart.NewWriter(&body)
			if tc.purpose != "" {
				require.NoError(t, w.WriteField("purpose", tc.purpose))
			}
			part, err := w.CreateFormFile("file", "upload")
			require.NoError(t, err)
			_, err = part.Write([]byte(tc.file))
			require.NoError(t, err)
			if tc.extra {
				require.NoError(t, w.WriteField("extra", "x"))
			}
			require.NoError(t, w.Close())
			_, err = validateDeepSeekInput(tc.tool, w.FormDataContentType(), body.Bytes())
			require.Error(t, err)
		})
	}
}
