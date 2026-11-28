package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// ForwardDeepSeekTool forwards the native body unchanged. Only a complete,
// successful response with positive units yields a result for settlement.
func (s *OpenAIGatewayService) ForwardDeepSeekTool(ctx context.Context, c *gin.Context, account *Account, tool string, body []byte) (*OpenAIForwardResult, error) {
	if s == nil || s.httpUpstream == nil || ctx == nil || c == nil || c.Request == nil || account == nil || account.Platform != PlatformDeepseek || account.Type != AccountTypeAPIKey {
		return nil, errors.New("deepseek tools: DeepSeek API key account and gateway required")
	}
	var timeout time.Duration
	switch tool {
	case "search", "fetch":
	case "ocr":
		timeout = 180 * time.Second
	case "asr":
		timeout = 12 * time.Minute
	case "tts":
		timeout = 32 * time.Minute
	default:
		return nil, errors.New("deepseek tools: unsupported tool")
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	credential := strings.TrimSpace(account.GetCNAPIKey())
	base, err := s.validateUpstreamBaseURL(account.GetOpenAIBaseURL())
	if err != nil || credential == "" {
		return nil, errors.New("deepseek tools: invalid account connection settings")
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.User != nil || parsed.Fragment != "" {
		return nil, errors.New("deepseek tools: invalid account URL")
	}
	path := "/v1/tools/" + tool
	req, err := http.NewRequestWithContext(WithHTTPUpstreamRedirectsDisabled(ctx), http.MethodPost, buildOpenAIEndpointURL(base, path), bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("deepseek tools: invalid upstream request")
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	ct := c.GetHeader("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Accept", "application/json")
	if tool == "tts" {
		req.Header.Set("Accept", "audio/*, application/octet-stream, application/json")
	}
	SetActualOpenAIUpstreamEndpoint(c, path)
	started := time.Now()
	resp, err := s.doOpenAIUpstream(req, resolveAccountProxyURL(account), account)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("deepseek tools: upstream request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Neither the provider's diagnostics nor proxy headers are public API data.
		status := resp.StatusCode
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		deepSeekToolError(c, status)
		return nil, nil
	}
	c.Status(resp.StatusCode)
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusResetContent {
		return nil, nil
	}
	result := &OpenAIForwardResult{
		RequestID: strings.TrimSpace(resp.Header.Get("X-Request-ID")), UpstreamHeaders: resp.Header,
		Model: "deepseek-tools-" + tool, UpstreamEndpoint: path, Stream: tool == "tts" || tool == "ocr",
	}
	if result.RequestID != "" {
		c.Header("X-Request-ID", result.RequestID)
	}
	var units int
	if tool == "tts" && resp.StatusCode == http.StatusOK {
		mediaType, _, parseErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if parseErr != nil || (!strings.HasPrefix(mediaType, "audio/") && mediaType != "application/octet-stream") {
			deepSeekToolError(c, http.StatusBadGateway)
			return nil, nil
		}
		c.Header("Content-Type", mediaType)
		c.Header("X-Accel-Buffering", "no")
		if resp.ContentLength >= 0 {
			c.Header("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
		}
		n, err := io.Copy(deepSeekToolFlushWriter{c.Writer}, resp.Body)
		if err != nil {
			return nil, errors.New("deepseek tools: audio stream interrupted")
		}
		if n > 0 {
			units = deepSeekToolTTSUnits(body)
		}
	} else {
		c.Header("Content-Type", "application/json")
		limit := resolveUpstreamResponseReadLimit(s.cfg)
		var data []byte
		if tool == "ocr" {
			c.Header("X-Accel-Buffering", "no")
			data, err = readDeepSeekToolOCR(c, resp.Body, min(limit, 64<<20))
		} else {
			data, err = readUpstreamResponseBodyLimited(resp.Body, limit)
		}
		if err != nil || !json.Valid(data) || !gjson.ParseBytes(data).IsObject() || gjson.GetBytes(data, "error").Exists() {
			deepSeekToolError(c, http.StatusBadGateway)
			return nil, nil
		}
		units = deepSeekToolJSONUnits(tool, data)
		if _, err = c.Writer.Write(data); err != nil {
			return nil, errors.New("deepseek tools: client write failed")
		}
	}
	if resp.StatusCode != http.StatusOK || units <= 0 {
		return nil, nil
	}
	result.DeepSeekToolUnits = units
	result.Duration = time.Since(started)
	return result, nil
}

func deepSeekToolError(c *gin.Context, status int) {
	setOpsUpstreamError(c, status, "DeepSeek tool request failed", "")
	// OCR whitespace may already have committed a 200. The final JSON envelope
	// still communicates failure to the client and suppresses settlement.
	if c.Writer.Written() {
		status = c.Writer.Status()
	}
	c.JSON(status, gin.H{"error": gin.H{"type": "upstream_error", "message": "DeepSeek tool request failed"}})
}

// Forward only JSON whitespace eagerly. Buffer the envelope until validated so
// an error after several keepalives never exposes private upstream diagnostics.
func readDeepSeekToolOCR(c *gin.Context, body io.Reader, limit int64) ([]byte, error) {
	r := bufio.NewReader(body)
	for {
		if _, err := r.Peek(1); err != nil {
			return nil, err
		}
		chunk, _ := r.Peek(r.Buffered())
		whitespace := len(chunk) - len(bytes.TrimLeft(chunk, " \t\r\n"))
		if int64(whitespace) > limit {
			return nil, ErrUpstreamResponseBodyTooLarge
		}
		if whitespace > 0 {
			if _, err := c.Writer.Write(chunk[:whitespace]); err != nil {
				return nil, err
			}
			c.Writer.Flush()
			_, _ = r.Discard(whitespace)
			limit -= int64(whitespace)
		}
		if limit == 0 {
			return nil, ErrUpstreamResponseBodyTooLarge
		}
		if whitespace < len(chunk) {
			return readUpstreamResponseBodyLimited(r, limit)
		}
	}
}

type deepSeekToolFlushWriter struct{ writer gin.ResponseWriter }

func (w deepSeekToolFlushWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if err == nil {
		w.writer.Flush()
	}
	return n, err
}

func deepSeekToolTTSUnits(body []byte) int {
	text := gjson.GetBytes(body, "text")
	if text.Type != gjson.String || !json.Valid(body) {
		return 0
	}
	units := 0
	for _, r := range text.String() {
		units++
		if unicode.Is(unicode.Han, r) {
			units++
		}
	}
	return units
}

func deepSeekToolJSONUnits(tool string, data []byte) int {
	switch tool {
	case "search":
		results := gjson.GetBytes(data, "results")
		if !results.IsArray() {
			return 0
		}
		found := false
		results.ForEach(func(_, item gjson.Result) bool {
			if item.IsObject() {
				item.ForEach(func(_, _ gjson.Result) bool { found = true; return false })
			}
			return !found
		})
		if found {
			return 1
		}
	case "fetch":
		content := gjson.GetBytes(data, "content")
		if content.Type == gjson.String && strings.TrimSpace(content.String()) != "" {
			return 1
		}
	case "ocr":
		value := gjson.GetBytes(data, "page_count")
		if value.Type == gjson.Number {
			if n, err := strconv.Atoi(value.Raw); err == nil && n > 0 {
				return n
			}
		}
	case "asr":
		text := gjson.GetBytes(data, "text")
		duration := gjson.GetBytes(data, "duration_ms")
		if text.Type == gjson.String && strings.TrimSpace(text.String()) != "" && duration.Type == gjson.Number {
			seconds := math.Ceil(duration.Float() / 1000)
			if seconds > 0 && seconds < float64(math.MaxInt) {
				return int(seconds)
			}
		}
	}
	return 0
}
