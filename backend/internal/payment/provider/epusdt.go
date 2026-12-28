package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/payment"
)

const (
	epusdtStatusPath      = "/pay/check-status/"
	epusdtHTTPTimeout     = 12 * time.Second
	epusdtMaxResponseSize = 1 << 20
)

type EPUSDT struct {
	config     map[string]string
	httpClient *http.Client
}

type epusdtEnvelope struct {
	StatusCode int             `json:"status_code"`
	Message    string          `json:"message"`
	Data       json.RawMessage `json:"data"`
}

type epusdtStatusData struct {
	TradeID string `json:"trade_id"`
	Status  int    `json:"status"`
}

func NewEPUSDT(_ string, config map[string]string) (*EPUSDT, error) {
	cfg := cloneStringMap(config)
	for _, key := range []string{"pid", "secretKey", "apiBase"} {
		if strings.TrimSpace(cfg[key]) == "" {
			return nil, fmt.Errorf("epusdt config missing required key: %s", key)
		}
	}

	base, err := normalizeEPUSDTURL(cfg["apiBase"], "apiBase")
	if err != nil {
		return nil, err
	}
	token := strings.ToUpper(strings.TrimSpace(cfg["token"]))
	if token == "" {
		token = "USDT"
	}
	network := strings.ToLower(strings.TrimSpace(cfg["network"]))
	currencyConfig := strings.TrimSpace(cfg["currency"])
	if currencyConfig == "" {
		currencyConfig = "USD"
	}
	currency, err := payment.NormalizePaymentCurrency(currencyConfig)
	if err != nil {
		return nil, fmt.Errorf("epusdt config currency: %w", err)
	}
	if !strings.EqualFold(token, "USDT") {
		return nil, fmt.Errorf("epusdt token must be USDT")
	}
	if !strings.EqualFold(currency, "USD") && !strings.EqualFold(currency, "CNY") {
		return nil, fmt.Errorf("epusdt currency must be USD or CNY")
	}

	pid := strings.TrimSpace(cfg["pid"])
	if len(pid) > 64 {
		return nil, fmt.Errorf("epusdt pid is too long")
	}
	var networks []string
	if network != "" || strings.TrimSpace(cfg["networks"]) != "" {
		networks, err = normalizeEPUSDTNetworks(network, cfg["networks"])
		if err != nil {
			return nil, err
		}
	}

	cfg["apiBase"] = base
	cfg["pid"] = pid
	cfg["token"] = token
	cfg["network"] = network
	cfg["networks"] = strings.Join(networks, ",")
	cfg["currency"] = currency

	return &EPUSDT{
		config:     cfg,
		httpClient: &http.Client{Timeout: epusdtHTTPTimeout},
	}, nil
}

func normalizeEPUSDTNetworks(primary, raw string) ([]string, error) {
	seen := make(map[string]struct{})
	networks := make([]string, 0, 2)
	appendNetwork := func(value string) error {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			return nil
		}
		for _, r := range value {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
				return fmt.Errorf("epusdt network contains invalid characters")
			}
		}
		if _, ok := seen[value]; ok {
			return nil
		}
		seen[value] = struct{}{}
		networks = append(networks, value)
		return nil
	}
	for _, value := range strings.Split(raw, ",") {
		if err := appendNetwork(value); err != nil {
			return nil, err
		}
	}
	if err := appendNetwork(primary); err != nil {
		return nil, err
	}
	if len(networks) == 0 {
		return nil, fmt.Errorf("epusdt network is required")
	}
	return networks, nil
}

func normalizeEPUSDTURL(raw, field string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("epusdt %s must be an HTTPS URL without query or fragment", field)
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	return strings.TrimRight(parsed.String(), "/"), nil
}

func (e *EPUSDT) Name() string { return "EPUSDT" }

func (e *EPUSDT) ProviderKey() string { return payment.TypeEpusdt }

func (e *EPUSDT) SupportedTypes() []payment.PaymentType {
	return []payment.PaymentType{payment.TypeEpusdt}
}

func (e *EPUSDT) MerchantIdentityMetadata() map[string]string {
	return map[string]string{
		"pid":                 e.config["pid"],
		"token":               e.config["token"],
		"network":             e.config["network"],
		"configured_networks": e.config["networks"],
		"currency":            e.config["currency"],
	}
}

// CreatePayment satisfies the Provider interface for the retired gateway.
func (e *EPUSDT) CreatePayment(context.Context, payment.CreatePaymentRequest) (*payment.CreatePaymentResponse, error) {
	return nil, fmt.Errorf("epusdt no longer accepts new payments")
}

func (e *EPUSDT) QueryOrder(ctx context.Context, tradeNo string) (*payment.QueryOrderResponse, error) {
	tradeNo = strings.TrimSpace(tradeNo)
	if tradeNo == "" {
		return nil, fmt.Errorf("epusdt query order: missing trade number")
	}

	var data epusdtStatusData
	if err := e.getJSON(ctx, epusdtStatusPath+url.PathEscape(tradeNo), &data); err != nil {
		return nil, fmt.Errorf("epusdt query order: %w", err)
	}

	var status string
	switch data.Status {
	case 1, 4:
		status = payment.ProviderStatusPending
	case 2:
		status = payment.ProviderStatusPaid
	case 3:
		status = payment.ProviderStatusFailed
	default:
		return nil, fmt.Errorf("epusdt query order: unsupported status %d", data.Status)
	}
	data.TradeID = strings.TrimSpace(data.TradeID)
	if data.TradeID == "" {
		data.TradeID = tradeNo
	}
	return &payment.QueryOrderResponse{TradeNo: data.TradeID, Status: status}, nil
}

func (e *EPUSDT) VerifyNotification(_ context.Context, rawBody string, _ map[string]string) (*payment.PaymentNotification, error) {
	var raw map[string]json.RawMessage
	decoder := json.NewDecoder(strings.NewReader(rawBody))
	if err := decoder.Decode(&raw); err != nil || raw == nil {
		return nil, fmt.Errorf("epusdt webhook: invalid JSON")
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return nil, fmt.Errorf("epusdt webhook: invalid JSON")
	}

	signature := rawString(raw, "signature")
	if len(signature) != sha256.Size*2 {
		return nil, fmt.Errorf("epusdt webhook: missing or invalid signature")
	}
	if _, err := hex.DecodeString(signature); err != nil {
		return nil, fmt.Errorf("epusdt webhook: invalid signature")
	}
	if rawString(raw, "pid") != e.config["pid"] {
		return nil, fmt.Errorf("epusdt webhook: pid mismatch")
	}

	values := make(map[string]any, len(raw))
	for key, value := range raw {
		if key == "signature" {
			continue
		}
		var decoded any
		fieldDecoder := json.NewDecoder(bytes.NewReader(value))
		fieldDecoder.UseNumber()
		if err := fieldDecoder.Decode(&decoded); err != nil {
			return nil, fmt.Errorf("epusdt webhook: invalid field")
		}
		values[key] = decoded
	}
	expected := epusdtSign(values, e.config["secretKey"])
	if !hmac.Equal([]byte(strings.ToLower(signature)), []byte(expected)) {
		return nil, fmt.Errorf("epusdt webhook: signature mismatch")
	}

	orderID := rawString(raw, "order_id")
	tradeID := rawString(raw, "trade_id")
	if orderID == "" || tradeID == "" {
		return nil, fmt.Errorf("epusdt webhook: missing order or trade id")
	}
	amount, err := rawFloat(raw, "amount")
	if err != nil || !isFinitePositive(amount) {
		return nil, fmt.Errorf("epusdt webhook: invalid amount")
	}
	actualAmount, err := rawFloat(raw, "actual_amount")
	if err != nil || !isFinitePositive(actualAmount) {
		return nil, fmt.Errorf("epusdt webhook: invalid actual amount")
	}
	if !strings.EqualFold(rawString(raw, "token"), "USDT") {
		return nil, fmt.Errorf("epusdt webhook: token must be USDT")
	}
	upstreamStatus := rawInt(raw, "status")
	status := payment.ProviderStatusFailed
	if upstreamStatus == 2 {
		// A valid GMPay signature is the authoritative merchant callback proof.
		// It is not described as an independent network verification.
		status = payment.NotificationStatusSuccess
	}

	// Keep webhook audit data minimal: signatures and wallet addresses are not persisted.
	return &payment.PaymentNotification{
		TradeNo: tradeID,
		OrderID: orderID,
		Amount:  amount,
		Status:  status,
		RawData: fmt.Sprintf(`{"order_id":%q,"trade_id":%q,"status":%d}`, orderID, tradeID, upstreamStatus),
		Metadata: map[string]string{
			"pid":                  e.config["pid"],
			"token":                rawString(raw, "token"),
			"actual_amount":        strconv.FormatFloat(actualAmount, 'f', -1, 64),
			"block_transaction_id": rawString(raw, "block_transaction_id"),
			"network_verification": "gateway_signed",
			"configured_networks":  e.config["networks"],
		},
	}, nil
}

func (e *EPUSDT) Refund(context.Context, payment.RefundRequest) (*payment.RefundResponse, error) {
	return nil, fmt.Errorf("epusdt refunds are not supported")
}

func (e *EPUSDT) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.config["apiBase"]+path, nil)
	if err != nil {
		return err
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	limited := io.LimitReader(resp.Body, epusdtMaxResponseSize+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if len(data) > epusdtMaxResponseSize {
		return fmt.Errorf("response too large")
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("upstream HTTP %d", resp.StatusCode)
	}

	var envelope epusdtEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return fmt.Errorf("invalid response")
	}
	if envelope.StatusCode != http.StatusOK {
		return fmt.Errorf("upstream status %d: %s", envelope.StatusCode, strings.TrimSpace(envelope.Message))
	}
	if len(envelope.Data) == 0 || bytes.Equal(envelope.Data, []byte("null")) {
		return fmt.Errorf("missing response data")
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return fmt.Errorf("invalid response data")
	}
	return nil
}

func epusdtSign(values map[string]any, secret string) string {
	keys := make([]string, 0, len(values))
	for key, value := range values {
		if key == "signature" || value == nil {
			continue
		}
		formatted, ok := epusdtValue(value)
		if !ok || formatted == "" {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		formatted, _ := epusdtValue(values[key])
		parts = append(parts, key+"="+formatted)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strings.Join(parts, "&")))
	return hex.EncodeToString(mac.Sum(nil))
}

func epusdtValue(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		return typed, true
	case json.Number:
		parsed, err := strconv.ParseFloat(string(typed), 64)
		if err != nil || !isFinite(parsed) {
			return "", false
		}
		return strconv.FormatFloat(parsed, 'f', -1, 64), true
	case float64:
		if !isFinite(typed) {
			return "", false
		}
		return strconv.FormatFloat(typed, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(typed), true
	default:
		return "", false
	}
}

func isFinite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func isFinitePositive(value float64) bool {
	return isFinite(value) && value > 0
}

func rawString(raw map[string]json.RawMessage, key string) string {
	value, ok := raw[key]
	if !ok {
		return ""
	}
	var text string
	if err := json.Unmarshal(value, &text); err == nil {
		return strings.TrimSpace(text)
	}
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	if err := decoder.Decode(&number); err == nil {
		return strings.TrimSpace(string(number))
	}
	return ""
}

func rawFloat(raw map[string]json.RawMessage, key string) (float64, error) {
	value, ok := raw[key]
	if !ok {
		return 0, fmt.Errorf("missing field")
	}
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	if err := decoder.Decode(&number); err != nil {
		return 0, err
	}
	return strconv.ParseFloat(string(number), 64)
}

func rawInt(raw map[string]json.RawMessage, key string) int {
	value, ok := raw[key]
	if !ok {
		return 0
	}
	var result int
	_ = json.Unmarshal(value, &result)
	return result
}
