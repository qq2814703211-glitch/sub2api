package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/typesafe"
	"github.com/tidwall/gjson"
)

// ChannelMonitorV3GatewayProber sends one inference request through the site's gateway.
type ChannelMonitorV3GatewayProber struct {
	client  *http.Client
	gateway string
}

func NewChannelMonitorV3Prober() *ChannelMonitorV3GatewayProber {
	return &ChannelMonitorV3GatewayProber{client: &http.Client{
		Transport:     &http.Transport{},
		Timeout:       probeFirstTokenTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// BindGateway is called during startup. The actual listener address keeps
// credentials inside this process, including when the configured port is 0.
func (p *ChannelMonitorV3GatewayProber) BindGateway(address *net.TCPAddr) {
	host := address.IP.String()
	if len(address.IP) == 0 || address.IP.Equal(net.IPv4zero) {
		host = "127.0.0.1"
	} else if address.IP.IsUnspecified() {
		host = "::1"
	} else if address.Zone != "" {
		host += "%" + address.Zone
	}
	p.gateway = (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(address.Port))}).String()
}

// System One resolves Composite models with DetectModelPlatform. Use the same
// platform decision for the probe request and response decoder.
func usesSystemOneProbe(platform, model string) bool {
	if platform == PlatformTypeSafe {
		return true
	}
	if platform != PlatformComposite {
		return false
	}
	targetPlatform, ok := DetectModelPlatform(model)
	return ok && targetPlatform == PlatformTypeSafe
}

func (p *ChannelMonitorV3GatewayProber) ProbeGroup(ctx context.Context, key ChannelMonitorV3ProbeCredential, model string) (*int, error) {
	if p.gateway == "" {
		return nil, errors.New("local gateway listener is unavailable")
	}
	if key.Key == "" {
		return nil, ErrChannelMonitorMissingAPIKey
	}
	req, err := p.request(ctx, key, model)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("local gateway returned HTTP %d", resp.StatusCode)
	}
	if usesSystemOneProbe(key.Platform, model) {
		result, err := typesafe.DecodeSystemOneResponse(resp.Body)
		if err != nil || !gjson.GetBytes(result.Body, "answers.probe").Exists() {
			return nil, errors.New("System One probe produced no answer")
		}
		return nil, nil
	}
	parse := firstTokenFromSSELine
	if key.Platform == PlatformGemini || key.Platform == PlatformAntigravity {
		parse = firstGeminiProbeToken
	}
	elapsed, err := readMonitorSSEDelta(io.LimitReader(resp.Body, 1<<20), start, parse)
	if err != nil {
		return nil, err
	}
	if elapsed == nil {
		return nil, errors.New("local gateway returned no streamed model output")
	}
	ms := int(*elapsed / time.Millisecond)
	return &ms, nil
}

func (p *ChannelMonitorV3GatewayProber) request(ctx context.Context, key ChannelMonitorV3ProbeCredential, model string) (*http.Request, error) {
	var path string
	var body []byte
	var headers map[string]string
	var err error
	switch platform := key.Platform; {
	case usesSystemOneProbe(platform, model):
		path = typesafe.SystemOnePath
		body, err = json.Marshal(map[string]any{
			"model": model, "state": "1", "questions": map[string]any{
				"probe": map[string]string{"type": "noul", "instructions": "Is this the digit 1?"},
			},
		})
		headers = providerOpenAIChatAdapter.buildHeaders(key.Key)
	case platform == PlatformGemini || platform == PlatformAntigravity:
		path = "/v1beta/models/" + url.PathEscape(strings.TrimPrefix(model, "models/")) + ":streamGenerateContent?alt=sse"
		if platform == PlatformAntigravity {
			path = "/antigravity" + path
		}
		adapter := providerAdapters[MonitorProviderGemini]
		body, err = adapter.buildBody(model, probeFirstTokenPattern)
		headers = adapter.buildHeaders(key.Key)
	default:
		provider := MonitorProviderOpenAI
		if platform == PlatformAnthropic {
			provider = MonitorProviderAnthropic
		} else if !domain.UsesOpenAIGateway(platform) && platform != PlatformComposite {
			return nil, fmt.Errorf("unsupported channel monitor v3 group platform %q", platform)
		}
		adapter := providerAdapters[provider]
		path = adapter.buildPath(model)
		body, err = buildStreamingProbeBody(adapter, provider, MonitorAPIModeChatCompletions, model)
		headers = adapter.buildHeaders(key.Key)
	}
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.gateway+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", ProbeUserAgent)
	if usesSystemOneProbe(key.Platform, model) {
		req.Header.Set("Accept", "application/json")
	} else {
		req.Header.Set("Accept", "text/event-stream")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	return req, nil
}

func firstGeminiProbeToken(line string, start time.Time) (time.Duration, bool) {
	data, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return 0, false
	}
	for _, candidate := range gjson.Get(strings.TrimSpace(data), "candidates").Array() {
		for _, part := range candidate.Get("content.parts").Array() {
			if part.Get("text").String() != "" {
				return time.Since(start), true
			}
		}
	}
	return 0, false
}
