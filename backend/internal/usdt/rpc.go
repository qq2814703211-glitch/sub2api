package usdt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// RPCClient is a minimal JSON-RPC 2.0 client used by every chain adapter.
// It never retries into a different chain: one client is bound to one URL.
type RPCClient struct {
	URL  string
	HTTP *http.Client
	// Timeout bounds one request. Zero selects 20s.
	Timeout time.Duration
	// RetryOn429, when > 0, retries a request that comes back with HTTP 429
	// (public endpoint rate limiting) up to this many times with exponential
	// backoff. Zero keeps the default single-attempt behaviour: a 429 is
	// always surfaced as an error and never treated as an empty result.
	RetryOn429 int
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// RPCMethodError is a JSON-RPC level error returned by the node.
type RPCMethodError struct {
	Code    int
	Message string
}

func (e *RPCMethodError) Error() string {
	return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
}

// IsNotFound reports a method error the adapter treats as "no such object"
// (null result or a node-specific not-found code).
func IsNotFound(err error) bool {
	var m *RPCMethodError
	if errors.As(err, &m) {
		return m.Code == -32000 || m.Code == -32602
	}
	return false
}

// do performs one HTTP request, applying the optional 429 backoff.
func (c *RPCClient) do(method string, build func() (*http.Request, error)) (*http.Response, error) {
	attempts := 1
	if c.RetryOn429 > 0 {
		attempts = c.RetryOn429 + 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(2<<uint(attempt-1)) * time.Second
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			time.Sleep(backoff)
		}
		req, err := build()
		if err != nil {
			return nil, err
		}
		resp, err := c.doOnce(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt+1 < attempts {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("%s: http status 429", method)
			continue
		}
		return resp, nil
	}
	return nil, lastErr
}

func (c *RPCClient) doOnce(req *http.Request) (*http.Response, error) {
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	return client.Do(req)
}

// Call performs one JSON-RPC call and decodes the result into out when out is
// non-nil. A null result leaves out untouched and returns nil.
func (c *RPCClient) Call(ctx context.Context, method string, params any, out any) error {
	if c == nil || strings.TrimSpace(c.URL) == "" {
		return errors.New("usdt rpc: endpoint url is required")
	}
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: 1, Method: method, Params: params})
	if err != nil {
		return err
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.do("usdt rpc "+method, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(callCtx, http.MethodPost, c.URL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return fmt.Errorf("usdt rpc %s: %w", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_ = client
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("usdt rpc %s: read body: %w", method, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("usdt rpc %s: http status %d", method, resp.StatusCode)
	}
	var decoded rpcResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return fmt.Errorf("usdt rpc %s: decode response: %w", method, err)
	}
	if decoded.Error != nil {
		return &RPCMethodError{Code: decoded.Error.Code, Message: decoded.Error.Message}
	}
	if out == nil {
		return nil
	}
	if len(decoded.Result) == 0 || bytes.Equal(bytes.TrimSpace(decoded.Result), []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(decoded.Result, out); err != nil {
		return fmt.Errorf("usdt rpc %s: decode result: %w", method, err)
	}
	return nil
}

// RESTPost performs a plain POST for REST-style node APIs (TronGrid wallet/
// walletsolidity endpoints take a JSON body at a path, not a JSON-RPC envelope).
func (c *RPCClient) RESTPost(ctx context.Context, path string, body any, out any) error {
	if c == nil || strings.TrimSpace(c.URL) == "" {
		return errors.New("usdt rest: endpoint url is required")
	}
	u := strings.TrimRight(c.URL, "/") + path
	var payload []byte
	var err error
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.do("usdt restpost "+path, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(callCtx, http.MethodPost, u, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return fmt.Errorf("usdt restpost %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_ = client
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("usdt restpost %s: read body: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("usdt restpost %s: http status %d", path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("usdt restpost %s: decode: %w", path, err)
	}
	return nil
}

// RESTGet performs a plain GET for REST-style explorers (TRON v1 event API,
// TON Center v3, Aptos REST) and decodes JSON into out.
func (c *RPCClient) RESTGet(ctx context.Context, path string, query map[string]string, out any) error {
	if c == nil || strings.TrimSpace(c.URL) == "" {
		return errors.New("usdt rest: endpoint url is required")
	}
	u := strings.TrimRight(c.URL, "/") + path
	if len(query) > 0 {
		parts := make([]string, 0, len(query))
		for k, v := range query {
			parts = append(parts, k+"="+urlQueryEscape(v))
		}
		u += "?" + strings.Join(parts, "&")
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.do("usdt rest "+path, func() (*http.Request, error) {
		return http.NewRequestWithContext(callCtx, http.MethodGet, u, nil)
	})
	if err != nil {
		return fmt.Errorf("usdt rest %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_ = client
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("usdt rest %s: read body: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("usdt rest %s: http status %d", path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("usdt rest %s: decode: %w", path, err)
	}
	return nil
}

func urlQueryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9', ch == '-', ch == '_', ch == '.', ch == '~':
			_ = b.WriteByte(ch)
		default:
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func obIsHexString(value string) bool {
	if value == "" {
		return false
	}
	for _, ch := range value {
		switch {
		case ch >= '0' && ch <= '9', ch >= 'a' && ch <= 'f', ch >= 'A' && ch <= 'F':
		default:
			return false
		}
	}
	return true
}
