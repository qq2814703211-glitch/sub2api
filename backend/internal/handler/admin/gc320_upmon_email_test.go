//go:build integration

package admin_test

// N 段（lane up-mail）验收：上游监控订阅规则与刷新/登录失败邮件。
//
// 隔离要求（本卡独占）：
//   - PostgreSQL：默认 upmail 库（GC320_UPMAIL_DSN 可覆盖），由测试自己跑迁移；
//   - SMTP：测试内起在 127.0.0.1 随机端口，纯明文，只在本进程内收信，绝不外发。
//
// 运行：
//   go test -tags=integration -count=1 -v -run '^TestGC320N0[1-5]' ./internal/handler/admin

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

const gc320UpmailDefaultDSN = "postgres://gc320@127.0.0.1:55451/upmail?sslmode=disable"

// ---------------------------------------------------------------------------
// 隔离夹具
// ---------------------------------------------------------------------------

type gc320UpMailFixture struct {
	t      *testing.T
	db     *sql.DB
	repo   *repository.UpstreamMonitorRepository
	store  service.UpMonNotifyStore
	notify *service.UpMonNotifyService
	email  *service.EmailService
	engine *gin.Engine
	smtp   *gc320CaptureSMTP
	// seededRules 保存本测试已通过 PUT 写入的明文规则，供后续 seedRule 追加时
	// 整份回传。绝不能拿 GET 的脱敏回读当写输入——那样会把先前的明文收件人清空。
	seededRules []map[string]any
}

func newGC320UpMailFixture(t *testing.T) *gc320UpMailFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)

	dsn := strings.TrimSpace(os.Getenv("GC320_UPMAIL_DSN"))
	if dsn == "" {
		dsn = gc320UpmailDefaultDSN
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	require.NoError(t, db.PingContext(ctx), "connect to isolated upmail PG (never production)")
	require.NoError(t, repository.ApplyMigrations(ctx, db), "apply migrations on isolated upmail db")

	repo := repository.NewUpstreamMonitorRepository(db)
	store := service.UpMonNotifyStore(repository.NewUpstreamMonitorNotifyStore(repo))
	smtp := newGC320CaptureSMTP(t)
	// 用真实 EmailService + 真实 buildSMTPMessage，只是 SMTP 端点指向本进程捕获器。
	settings := &gc320DBSettings{db: db, smtpHost: "127.0.0.1", smtpPort: fmt.Sprint(smtp.Port())}
	emailSvc := service.NewEmailService(settings, nil)
	notify := &service.UpMonNotifyService{Store: store, Mailer: emailSvc, SiteURL: "http://127.0.0.1:9"}

	h := &handler.Handlers{
		Admin: &handler.AdminHandlers{
			UpstreamMonitorEmail: adminhandler.NewUpstreamMonitorEmailHandler(notify),
		},
	}
	engine := gin.New()
	engine.Use(gin.Recovery())
	v1 := engine.Group("/api/v1")
	routes.RegisterAdminUpstreamMonitorEmailRoutesForTest(v1, h)

	return &gc320UpMailFixture{
		t: t, db: db, repo: repo, store: store, notify: notify,
		email: emailSvc, engine: engine, smtp: smtp,
	}
}

func (f *gc320UpMailFixture) do(method, path, body string) (int, map[string]any) {
	f.t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, req)
	payload := map[string]any{}
	if w.Body.Len() > 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &payload)
	}
	return w.Code, payload
}

// ---------------------------------------------------------------------------
// 捕获 SMTP（只在本进程，明文，不外发）
// ---------------------------------------------------------------------------

type gc320CapturedMail struct {
	From    string
	To      []string
	Raw     string
	Subject string
}

type gc320CaptureSMTP struct {
	t        *testing.T
	listener net.Listener
	mu       sync.Mutex
	mails    []gc320CapturedMail
	wg       sync.WaitGroup
}

func newGC320CaptureSMTP(t *testing.T) *gc320CaptureSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &gc320CaptureSMTP{t: t, listener: ln}
	t.Cleanup(func() {
		_ = ln.Close()
		s.wg.Wait()
	})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
				s.serve(conn)
			}()
		}
	}()
	return s
}

func (s *gc320CaptureSMTP) Port() int { return s.listener.Addr().(*net.TCPAddr).Port }

func (s *gc320CaptureSMTP) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.mails)
}

func (s *gc320CaptureSMTP) Mails() []gc320CapturedMail {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]gc320CapturedMail, len(s.mails))
	copy(out, s.mails)
	return out
}

func (s *gc320CaptureSMTP) serve(conn net.Conn) {
	rw := newLineRW(conn)
	if _, err := rw.WriteString("220 capture.test ESMTP\r\n"); err != nil {
		return
	}
	var cur gc320CapturedMail
	for {
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		rawLine := strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			_, _ = rw.WriteString("250-capture.test\r\n250-AUTH PLAIN LOGIN\r\n250 8BITMIME\r\n")
		case strings.HasPrefix(upper, "AUTH"):
			// 收下凭据但不落盘：捕获器只关心信封与正文。
			_, _ = rw.WriteString("235 2.7.0 ok\r\n")
		case strings.HasPrefix(upper, "MAIL FROM:"):
			cur.From = strings.Trim(strings.TrimSpace(rawLine[strings.Index(strings.ToUpper(rawLine), ":")+1:]), "<>")
			_, _ = rw.WriteString("250 ok\r\n")
		case strings.HasPrefix(upper, "RCPT TO:"):
			to := strings.Trim(strings.TrimSpace(rawLine[strings.Index(strings.ToUpper(rawLine), ":")+1:]), "<>")
			cur.To = append(cur.To, to)
			_, _ = rw.WriteString("250 ok\r\n")
		case upper == "DATA":
			_, _ = rw.WriteString("354 go ahead\r\n")
			var b strings.Builder
			for {
				dl, err := rw.ReadString('\n')
				if err != nil {
					return
				}
				if strings.TrimRight(dl, "\r\n") == "." {
					break
				}
				b.WriteString(dl)
			}
			cur.Raw = b.String()
			cur.Subject = gc320HeaderSubject(cur.Raw)
			s.mu.Lock()
			s.mails = append(s.mails, cur)
			s.mu.Unlock()
			cur = gc320CapturedMail{}
			_, _ = rw.WriteString("250 message accepted\r\n")
		case upper == "QUIT":
			_, _ = rw.WriteString("221 bye\r\n")
			return
		case upper == "RSET":
			cur = gc320CapturedMail{}
			_, _ = rw.WriteString("250 ok\r\n")
		default:
			_, _ = rw.WriteString("250 ok\r\n")
		}
	}
}

func gc320HeaderSubject(raw string) string {
	for _, line := range strings.Split(raw, "\r\n") {
		if strings.HasPrefix(strings.ToLower(line), "subject:") {
			return strings.TrimSpace(line[len("subject:"):])
		}
	}
	return ""
}

// gc320DBSettings 是由隔离库 settings 表驱动的 SettingRepository：
// 读 SMTP 键走真实表，测试删掉 smtp_* 行就等于部署里没配 SMTP。
// 端口由捕获器注入（127.0.0.1 的随机端口无法预写进种子数据）。
type gc320DBSettings struct {
	db       *sql.DB
	smtpHost string
	smtpPort string
}

func (s *gc320DBSettings) smtp(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM settings WHERE key LIKE 'smtp_%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	// 端点指向本进程捕获器；但只要 settings 里没有 smtp_host 行，就仍然
	// 视为"没配 SMTP"（不凭空注入），这样 NoSMTP 场景是真实缺失。
	if _, ok := out["smtp_host"]; ok && s.smtpHost != "" {
		out["smtp_host"] = s.smtpHost
		out["smtp_port"] = s.smtpPort
	}
	return out, rows.Err()
}

func (s *gc320DBSettings) Get(ctx context.Context, key string) (*service.Setting, error) {
	v, err := s.GetValue(ctx, key)
	if err != nil {
		return nil, err
	}
	return &service.Setting{Key: key, Value: v}, nil
}

func (s *gc320DBSettings) GetValue(ctx context.Context, key string) (string, error) {
	all, err := s.GetMultiple(ctx, []string{key})
	if err != nil {
		return "", err
	}
	if v, ok := all[key]; ok {
		return v, nil
	}
	return "", service.ErrSettingNotFound
}

func (s *gc320DBSettings) Set(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings (key,value) VALUES ($1,$2)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=NOW()`, key, value)
	return err
}

func (s *gc320DBSettings) GetMultiple(ctx context.Context, keys []string) (map[string]string, error) {
	all, err := s.smtp(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, k := range keys {
		if v, ok := all[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}

func (s *gc320DBSettings) SetMultiple(ctx context.Context, settings map[string]string) error {
	for k, v := range settings {
		if err := s.Set(ctx, k, v); err != nil {
			return err
		}
	}
	return nil
}

func (s *gc320DBSettings) GetAll(ctx context.Context) (map[string]string, error) {
	return s.smtp(ctx)
}

func (s *gc320DBSettings) Delete(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key=$1`, key)
	return err
}

// gc320StaticSettings 是最小 SettingRepository 实现（只读 SMTP 键）。
type gc320StaticSettings struct{ m map[string]string }

func (s *gc320StaticSettings) Get(context.Context, string) (*service.Setting, error) {
	return nil, service.ErrSettingNotFound
}
func (s *gc320StaticSettings) GetValue(_ context.Context, key string) (string, error) {
	if v, ok := s.m[key]; ok {
		return v, nil
	}
	return "", service.ErrSettingNotFound
}
func (s *gc320StaticSettings) Set(context.Context, string, string) error { return nil }
func (s *gc320StaticSettings) GetMultiple(_ context.Context, keys []string) (map[string]string, error) {
	out := map[string]string{}
	for _, k := range keys {
		if v, ok := s.m[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}
func (s *gc320StaticSettings) SetMultiple(context.Context, map[string]string) error { return nil }
func (s *gc320StaticSettings) GetAll(context.Context) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range s.m {
		out[k] = v
	}
	return out, nil
}
func (s *gc320StaticSettings) Delete(context.Context, string) error { return nil }

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

// gc320LineRW 是捕获器用的最小按行读写封装（bufio）。
type gc320LineRW struct {
	r *bufio.Reader
	w *bufio.Writer
}

func newLineRW(c net.Conn) *gc320LineRW {
	return &gc320LineRW{r: bufio.NewReader(c), w: bufio.NewWriter(c)}
}

func (l *gc320LineRW) ReadString(delim byte) (string, error) { return l.r.ReadString(delim) }

func (l *gc320LineRW) WriteString(s string) (int, error) {
	n, err := l.w.WriteString(s)
	if err != nil {
		return n, err
	}
	return n, l.w.Flush()
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

var _ = http.MethodGet

// ---------------------------------------------------------------------------
// N01 · 设+路：独立子路由规则/收件人读写，不动全局设置
// ---------------------------------------------------------------------------

// A removed target must not make other subscriptions uneditable. Keeping its
// ID must preserve the original scope, since an empty set means all channels.
func TestGC320N01DeletedChannelRuleRemainsScoped(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	old := f.seedChannel(t, "n01-old", "retired")
	live := f.seedChannel(t, "n01-live", "active")
	f.seedRule(t, map[string]any{"name": "old", "enabled": true, "recipients": []string{"monitor@example.test"}, "channel_ids": []int64{old.ID}, "events": []string{"rate_changed"}})
	require.NoError(t, f.repo.DeleteChannel(ctx, old.ID))
	view, err := f.notify.ReadRules(ctx)
	require.NoError(t, err)
	require.Len(t, view.Rules, 1)
	current := view.Rules[0]
	const path = "/api/v1/admin/settings/upstream-monitor-email"
	body := fmt.Sprintf(`{"collection_version":"%s","rules":[{"id":%d,"revision":%d,"name":"old","channel_ids":[%d],"events":["rate_changed"]},{"name":"live","recipients":["live@example.test"],"channel_ids":[%d],"events":["rate_changed"]}]}`, view.CollectionVersion, current.ID, current.Revision, old.ID, live.ID)
	code, _ := f.do(http.MethodPut, path, body)
	require.Equal(t, http.StatusOK, code)
	rules, err := f.store.ListNotifyRules(ctx)
	require.NoError(t, err)
	require.Len(t, rules, 2)
	seen := map[string][]int64{}
	for _, r := range rules {
		seen[r.Name] = r.ChannelIDs
	}
	require.Equal(t, []int64{old.ID}, seen["old"])
	require.Equal(t, []int64{live.ID}, seen["live"])
	code, _ = f.do(http.MethodPut, path, fmt.Sprintf(`{"rules":[{"name":"bad","recipients":["monitor@example.test"],"channel_ids":[%d]}]}`, old.ID))
	require.Equal(t, http.StatusBadRequest, code)
}

// TestGC320N01SettingsSubresource 验证：
//  1. PUT/GET 只走 /admin/settings/upstream-monitor-email，保存后回读一致；
//  2. 共用收件人与规则可在同一次 PUT 里落库；
//  3. 全局设置与 SMTP 键在读写本子资源前后逐字节不变（不清空、不改写）；
//  4. 回读的收件人是脱敏的，明文只出现在请求体里。
func TestGC320N01SettingsSubresource(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)

	// 预置全局 SMTP 与其他设置，作为"不应该被碰"的对照组。
	before := f.seedGlobalSettings(t)
	ch := f.seedChannel(t, "n01-channel", "N01 渠道")

	body := fmt.Sprintf(`{
		"shared_recipients": ["Ops@Example.COM", "oncall@example.com"],
		"rules": [{
			"name": "全部渠道-登录失败以外",
			"recipients": ["rules@example.com"],
			"mode": "all",
			"events": ["balance_low", "rate_changed"],
			"enabled": true,
			"channel_ids": [%d]
		}]
	}`, ch.ID)
	code, payload := f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", body)
	require.Equal(t, http.StatusOK, code, "PUT must succeed: %v", payload)

	code, payload = f.do(http.MethodGet, "/api/v1/admin/settings/upstream-monitor-email", "")
	require.Equal(t, http.StatusOK, code, "GET must succeed: %v", payload)
	data, _ := payload["data"].(map[string]any)
	require.NotNil(t, data, "GET payload must carry data: %v", payload)

	shared, _ := data["shared_recipients"].([]any)
	require.Len(t, shared, 2, "shared recipients must round-trip")
	for _, raw := range shared {
		s, _ := raw.(string)
		require.Contains(t, s, "***", "recipients must be masked on read, got %q", s)
		require.NotContains(t, strings.ToLower(s), "ops@example.com")
	}
	require.Equal(t, []any{"o***s@example.com", "o***l@example.com"}, shared, "masking keeps first/last local chars")

	rules, _ := data["rules"].([]any)
	require.Len(t, rules, 1)
	rule, _ := rules[0].(map[string]any)
	require.Equal(t, "全部渠道-登录失败以外", rule["name"])
	require.Equal(t, "all", rule["mode"])
	require.Equal(t, []any{"balance_low", "rate_changed"}, rule["events"])
	require.Equal(t, true, rule["enabled"])
	maskedRuleRecipients, _ := rule["recipients_masked"].([]any)
	require.Equal(t, []any{"r***s@example.com"}, maskedRuleRecipients)
	require.EqualValues(t, 1, rule["recipient_count"])
	require.EqualValues(t, ch.ID, rule["channel_ids"].([]any)[0].(float64))

	// 落库明文与回读脱敏必须分开：库里是明文，接口只回脱敏。
	var storedRaw string
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT recipients::text FROM upmon_email_rules WHERE source='local' AND source_key='login_failed_shared' AND enabled`).
		Scan(&storedRaw))
	require.Contains(t, storedRaw, "ops@example.com", "normalized lowercase must be persisted: %s", storedRaw)

	// 全局设置逐键不变。
	after := f.readGlobalSettings(t)
	require.Equal(t, before, after, "sub-resource writes must not touch global settings")
	require.Equal(t, "smtp.example.test", after["smtp_host"])
	require.Equal(t, "587", after["smtp_port"])
	require.Equal(t, "smtp-secret-value", after["smtp_password"])

	// 空的 shared_recipients 表示清空，仍然不碰全局设置；显式保持已存规则。
	code, payload = f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", `{"shared_recipients": []}`)
	require.Equal(t, http.StatusOK, code, "clear shared recipients must succeed: %v", payload)
	code, payload = f.do(http.MethodGet, "/api/v1/admin/settings/upstream-monitor-email", "")
	require.Equal(t, http.StatusOK, code)
	data, _ = payload["data"].(map[string]any)
	sharedAfterClear, _ := data["shared_recipients"].([]any)
	require.Empty(t, sharedAfterClear, "explicit [] must clear shared recipients")
	require.Len(t, data["rules"].([]any), 1, "omitting rules must keep stored rules")
	require.Equal(t, before, f.readGlobalSettings(t))
}

// TestGC320N01RejectsInvalidRecipient 验证服务端校验：
// 非法邮箱、未知渠道、未支持的勾选事件都必须被拒，且不写库。
func TestGC320N01RejectsInvalidRecipient(t *testing.T) {
	f := newGC320UpMailFixture(t)
	f.resetNotifyState(t)

	cases := []struct {
		name string
		body string
		want int
	}{
		{"bad email", `{"shared_recipients":["not-an-email"]}`, http.StatusBadRequest},
		{"unknown channel", `{"rules":[{"name":"r","recipients":["a@example.com"],"events":["login_failed"],"channel_ids":[999999]}]}`, http.StatusBadRequest},
		{"unsupported event", `{"rules":[{"name":"r","recipients":["a@example.com"],"events":["telegram_only"]}]}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		code, payload := f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", tc.body)
		require.Equal(t, tc.want, code, "%s: %v", tc.name, payload)
	}
	var n int
	require.NoError(t, f.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM upmon_email_rules WHERE source='local' AND source_key='login_failed_shared' AND enabled`).Scan(&n))
	require.Zero(t, n, "rejected writes must not persist anything")
}

// ---------------------------------------------------------------------------
// 夹具辅助
// ---------------------------------------------------------------------------

// gc320DeliveryStatus 从管理员 HTTP 响应里取出 delivery_status 对象（N04 读数的唯一出口）。
func mustJSON(t *testing.T, payload map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return raw
}

func gc320DeliveryStatus(t *testing.T, payload map[string]any) map[string]any {
	t.Helper()
	data, ok := payload["data"].(map[string]any)
	require.True(t, ok, "response must carry data object: %v", payload)
	st, ok := data["delivery_status"].(map[string]any)
	require.True(t, ok, "GET/PUT must expose delivery_status: %v", data)
	return st
}

func (f *gc320UpMailFixture) resetNotifyState(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		`DELETE FROM upmon_mail_outbox`,
		`DELETE FROM upmon_events`,
		`DELETE FROM upmon_email_rules`,
		`DELETE FROM upmon_groups`,
		`DELETE FROM upmon_bindings`,
		`DELETE FROM upmon_channels`,
		`DELETE FROM settings WHERE key NOT LIKE 'smtp_%'`,
	} {
		_, err := f.db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
}

// seedGlobalSettings 预置一整套全局设置（含 SMTP），返回快照。
func (f *gc320UpMailFixture) seedGlobalSettings(t *testing.T) map[string]string {
	t.Helper()
	ctx := context.Background()
	seed := map[string]string{
		"smtp_host":                   "smtp.example.test",
		"smtp_port":                   "587",
		"smtp_username":               "smtp-user",
		"smtp_password":               "smtp-secret-value",
		"smtp_from":                   "noreply@example.test",
		"smtp_from_name":              "GloryCode",
		"smtp_use_tls":                "true",
		"site_name":                   "GloryCode",
		"account_quota_notify_emails": `[{"email":"legacy@example.com","disabled":false}]`,
	}
	for k, v := range seed {
		_, err := f.db.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES ($1,$2)
			ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=NOW()`, k, v)
		require.NoError(t, err)
	}
	return f.readGlobalSettings(t)
}

func (f *gc320UpMailFixture) readGlobalSettings(t *testing.T) map[string]string {
	t.Helper()
	rows, err := f.db.QueryContext(context.Background(), `SELECT key, value FROM settings ORDER BY key`)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		require.NoError(t, rows.Scan(&k, &v))
		out[k] = v
	}
	require.NoError(t, rows.Err())
	return out
}

func (f *gc320UpMailFixture) seedChannel(t *testing.T, stableKey, name string) *repository.UpmonChannel {
	t.Helper()
	ch, err := f.repo.CreateChannel(context.Background(), repository.UpmonChannelInput{
		StableKey: stableKey,
		Name:      name,
		Type:      "sub2api",
		SiteURL:   "https://" + stableKey + ".example.test",
		Username:  "operator-" + stableKey,
	})
	require.NoError(t, err)
	return ch
}

// usePlaintextSMTP 把 smtp_use_tls 关掉：捕获器在 127.0.0.1 明文收信，
// 本进程无法往 EmailService 的信任链里注入自签 CA（smtpTestRootCAs 是 service 包私有），
// 所以验收走明文提交路径；真实的 TLS 分支由 service 包既有单测覆盖。
// 这里显式写库而不是靠调用方默认值，避免"没选中"的假通过。
func (f *gc320UpMailFixture) usePlaintextSMTP(t *testing.T) {
	t.Helper()
	_, err := f.db.ExecContext(context.Background(),
		`UPDATE settings SET value='false', updated_at=NOW() WHERE key='smtp_use_tls'`)
	require.NoError(t, err)
	var v string
	require.NoError(t, f.db.QueryRowContext(context.Background(),
		`SELECT value FROM settings WHERE key='smtp_use_tls'`).Scan(&v))
	require.Equal(t, "false", v, "plaintext capture SMTP requires smtp_use_tls=false")
}

// restoreSMTP 把 resetNotifyState / 无 SMTP 场景删掉的 smtp_* 行补回（仍然
// 指向本进程捕获器的明文配置），用于验证"配好 SMTP 后未送达读数回 0"。
func (f *gc320UpMailFixture) restoreSMTP(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	seed := map[string]string{
		"smtp_host":      "smtp.example.test",
		"smtp_port":      "587",
		"smtp_username":  "smtp-user",
		"smtp_password":  "smtp-secret-value",
		"smtp_from":      "noreply@example.test",
		"smtp_from_name": "GloryCode",
		"smtp_use_tls":   "false",
	}
	for k, v := range seed {
		_, err := f.db.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES ($1,$2)
			ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=NOW()`, k, v)
		require.NoError(t, err)
	}
	var n int
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM settings WHERE key='smtp_host' AND value<>''`).Scan(&n))
	require.Equal(t, 1, n, "smtp_host must be persisted before delivery")
}

// seedSharedRecipients 通过真实 PUT 子资源写入共用收件人（走生产同一条校验路径）。
func (f *gc320UpMailFixture) seedSharedRecipients(t *testing.T, recipients []string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"shared_recipients": recipients})
	require.NoError(t, err)
	code, payload := f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", string(body))
	require.Equal(t, http.StatusOK, code, "seed shared recipients: %v", payload)
}

// seedRule 通过真实 PUT 追加一条规则（与已有规则一起整体保存）。
//
// PUT 是"整份替换"语义（handler 收 UpstreamMonitorEmailRuleRequest.Recipients
// 明文），而 GET 回读只有脱敏的 recipients_masked，所以不能拿 GET 结果拼下一次
// 写请求——那会把先前的明文收件人覆盖成掩码串再被校验丢弃。这里在内存里保留
// 明文规则集合，整份回传。
func (f *gc320UpMailFixture) seedRule(t *testing.T, rule map[string]any) {
	t.Helper()
	f.seededRules = append(f.seededRules, rule)
	body, err := json.Marshal(map[string]any{"rules": f.seededRules})
	require.NoError(t, err)
	code, payload := f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", string(body))
	require.Equal(t, http.StatusOK, code, "seed rule: %v", payload)
}

// seedGroup 写入一个远端分组（稳定键 rid:<id> 与解析层一致）。
func (f *gc320UpMailFixture) seedGroup(t *testing.T, channelID int64, stableKey, name string) *repository.UpmonGroup {
	t.Helper()
	var rid int64
	if strings.HasPrefix(stableKey, "rid:") {
		fmt.Sscanf(strings.TrimPrefix(stableKey, "rid:"), "%d", &rid)
	}
	var remoteID *int64
	if rid > 0 {
		remoteID = &rid
	}
	g, err := f.repo.UpsertRemoteGroup(context.Background(), repository.UpmonGroupUpsert{
		ChannelID:     channelID,
		RemoteGroupID: remoteID,
		Name:          name,
		ObservedAt:    time.Now().UTC(),
	})
	require.NoError(t, err)
	return g
}

// setChannelAlerting 打开该渠道的告警前置条件：
//   - balanceThreshold 是渠道级余额阈值（空字符串表示不改）；
//   - subscriptionEnabled 打开订阅窗口判定。
//
// 生产里这两个字段由渠道设置页维护（UpmonChannelPatch），测试必须走同一条
// 仓库路径写库，而不是直接 UPDATE 绕开 revision 语义。
func (f *gc320UpMailFixture) setChannelAlerting(t *testing.T, channelID int64, balanceThreshold string, subscriptionEnabled bool) *repository.UpmonChannel {
	t.Helper()
	patch := repository.UpmonChannelPatch{SubscriptionEnabled: &subscriptionEnabled}
	if strings.TrimSpace(balanceThreshold) != "" {
		dec, err := decimal.NewFromString(balanceThreshold)
		require.NoError(t, err)
		decPtr := &dec
		patch.BalanceThreshold = &decPtr
	}
	ch, err := f.repo.UpdateChannel(context.Background(), channelID, 0, patch)
	require.NoError(t, err)
	// 回读确认真的落库，不靠入参自证。
	var thresh *string
	require.NoError(t, f.db.QueryRowContext(context.Background(),
		`SELECT balance_threshold::text, subscription_enabled FROM upmon_channels WHERE id=$1`, channelID).
		Scan(&thresh, &ch.SubscriptionEnabled))
	if patch.BalanceThreshold != nil {
		require.NotNil(t, thresh, "balance_threshold must be persisted")
		require.Equal(t, balanceThreshold, strings.TrimSpace(*thresh))
	}
	return ch
}

// ---------------------------------------------------------------------------
// N03 · 规：登录失败统一触发、按故障周期去重、恢复后再失败可重发
// ---------------------------------------------------------------------------

// gc320LoginFailedResult 构造"成功采用的真登录失败"结果。
func gc320LoginFailedResult(channelID uint, kind service.UpMonErrorKind, msg string, at time.Time) *service.UpMonRefreshResult {
	return &service.UpMonRefreshResult{
		ChannelID:          channelID,
		ChannelType:        "sub2api",
		Generation:         3,
		AttemptedAt:        at,
		SessionStageFailed: true,
		SessionErrorKind:   kind,
		SessionError:       msg,
		LoginFailed:        true,
		Applied:            true,
		StoredGeneration:   4,
	}
}

// gc320HealthyResult 构造"成功采用且鉴权健康"的结果。
func gc320HealthyResult(channelID uint, at time.Time) *service.UpMonRefreshResult {
	bal := 123.45
	return &service.UpMonRefreshResult{
		ChannelID:        channelID,
		ChannelType:      "sub2api",
		Generation:       4,
		AttemptedAt:      at,
		SessionVerified:  true,
		Balance:          &service.UpMonBalanceResult{Balance: &bal, Currency: "USD", SampledAt: at},
		Applied:          true,
		StoredGeneration: 5,
	}
}

// TestGC320N03LoginFailedCycle 是 N03 的核心：
// 一次真失败 → 同周期重复失败 → 恢复 → 再次失败，四步精确对应 4 次投递机会中的 2 封。
// 用手动刷新与周期刷新两种触发方式各走一遍，证明二者命中同一份共用收件人。
func TestGC320N03LoginFailedCycle(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	ch := f.seedChannel(t, "n03-cycle", "N03 周期渠道")
	f.seedSharedRecipients(t, []string{"shared1@example.com", "shared2@example.com"})

	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// ① 真登录失败（手动刷新入口的同一结果类型）→ 1 封，两个共用收件人各一行。
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", base),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.EventsCreated, "first real failure must create one event")
	require.Equal(t, 2, summary.MailsEnqueued, "shared recipients both enqueued")

	// ② 同周期重复失败（周期刷新入口）→ 去重，不新增事件也不新增邮件。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", base.Add(5*time.Minute)),
	})
	require.NoError(t, err)
	require.Zero(t, summary.EventsCreated, "same fault cycle must not create a second event")
	require.Zero(t, summary.MailsEnqueued, "same fault cycle must not enqueue a second mail")
	require.Equal(t, 1, summary.Deduped)

	// ③ 恢复（鉴权健康）→ 只写恢复事件，不发"恢复"邮件之外的任何失败邮件。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320HealthyResult(uint(ch.ID), base.Add(10*time.Minute)),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.Recovered)
	require.Zero(t, summary.MailsEnqueued, "recovery must not enqueue mail")

	// ④ 恢复后再失败 → 新周期，再次通知。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrSessionInvalid, "session expired", base.Add(20*time.Minute)),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.EventsCreated, "failure after recovery is a new cycle")
	require.Equal(t, 2, summary.MailsEnqueued)

	// ④' 新周期内再重复 → 仍然去重。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrSessionInvalid, "session expired", base.Add(25*time.Minute)),
	})
	require.NoError(t, err)
	require.Zero(t, summary.EventsCreated)
	require.Zero(t, summary.MailsEnqueued)

	// 库内事件账本：2 条 login_failed + 1 条 login_recovered，共 4 行 outbox。
	var failedCount, recoveredCount int
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM upmon_events WHERE channel_id=$1 AND event_type='login_failed'`, ch.ID).Scan(&failedCount))
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM upmon_events WHERE channel_id=$1 AND event_type='login_recovered'`, ch.ID).Scan(&recoveredCount))
	require.Equal(t, 2, failedCount)
	require.Equal(t, 1, recoveredCount)
	outbox, err := f.store.ListNotifyMail(ctx, "")
	require.NoError(t, err)
	require.Len(t, outbox, 4, "2 cycles x 2 shared recipients")
	recipients := map[string]int{}
	for _, m := range outbox {
		recipients[m.Recipient]++
		require.Equal(t, service.UpMonNotifyMailType, m.MailType)
	}
	require.Equal(t, map[string]int{"shared1@example.com": 2, "shared2@example.com": 2}, recipients)
	require.Zero(t, f.smtp.Len(), "no mail is sent before DeliverDue")
}

// TestGC320N03NonAdoptedResultsNeverNotify 复现父卡 #2046 的反例：
// 取消、未采用代次、限流、上游 5xx、网络超时都不得创建登录失败邮件，
// 也不得把已存在的失败周期误判成恢复。
func TestGC320N03NonAdoptedResultsNeverNotify(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	ch := f.seedChannel(t, "n03-nonadopt", "N03 反例渠道")
	f.seedSharedRecipients(t, []string{"shared@example.com"})

	base := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)

	// 先建立真实失败周期（1 封）。
	if _, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", base),
	}); err != nil {
		t.Fatal(err)
	}

	canceled := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", base.Add(1*time.Minute))
	canceled.Canceled = true
	canceled.Applied = false
	canceled.PersistError = "refresh canceled; result not persisted: context canceled"
	canceled.LoginFailed = false

	stale := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrSessionInvalid, "session expired", base.Add(2*time.Minute))
	stale.Applied = false // 代次过期：PersistRefresh 未采用
	stale.LoginFailed = false

	rateLimited := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrRateLimited, "429 too many requests", base.Add(3*time.Minute))
	rateLimited.LoginFailed = false // 分类器不会把它标成登录失败
	upstream5xx := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrUpstream5xx, "502 bad gateway", base.Add(4*time.Minute))
	upstream5xx.LoginFailed = false
	network := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrNetwork, "dial tcp: i/o timeout", base.Add(5*time.Minute))
	network.LoginFailed = false

	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{canceled, stale, rateLimited, upstream5xx, network})
	require.NoError(t, err)
	// canceled/stale 根本没被采用（Applied=false）；限流/5xx/网络虽然落库被采用，
	// 但它们不是登录失败，也不能开新周期或制造恢复。
	require.Equal(t, 3, summary.Adopted, "only rate_limited/upstream_5xx/network were persisted")
	require.Equal(t, 2, summary.Skipped, "canceled + stale generation are not adopted")
	require.Zero(t, summary.EventsCreated, "no login_failed event may come from these rounds")
	require.Zero(t, summary.MailsEnqueued)
	require.Zero(t, summary.Recovered, "a canceled/fault round must not be read as recovery")

	// 已采用的网络/限流/5xx 轮次：被采用但不改周期状态。
	adoptedNet := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrNetwork, "dial tcp: i/o timeout", base.Add(6*time.Minute))
	adoptedNet.Applied = true
	adoptedNet.LoginFailed = false
	adoptedRL := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrRateLimited, "429", base.Add(7*time.Minute))
	adoptedRL.Applied = true
	adoptedRL.LoginFailed = false
	adopted5xx := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrUpstream5xx, "502", base.Add(8*time.Minute))
	adopted5xx.Applied = true
	adopted5xx.LoginFailed = false

	uncertain := &service.UpMonRefreshResult{
		ChannelID: uint(ch.ID), Applied: true, AttemptedAt: base.Add(9 * time.Minute),
		RatesKind: service.UpMonErrSessionInvalid, CostsKind: service.UpMonErrRateLimited,
	}
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{adoptedNet, adoptedRL, adopted5xx, uncertain})
	require.NoError(t, err)
	require.Equal(t, 4, summary.Adopted)
	require.Equal(t, 4, summary.NonLoginErrors, "inconclusive sessions leave the fault cycle open")
	require.Zero(t, summary.EventsCreated, "network/rate-limit/5xx must not create login_failed events")
	require.Zero(t, summary.MailsEnqueued)
	require.Zero(t, summary.Recovered, "a fault round must not be read as recovery")

	// 周期仍只发过 1 封；再过一次真的健康轮才写恢复。
	outbox, err := f.store.ListNotifyMail(ctx, "")
	require.NoError(t, err)
	require.Len(t, outbox, 1, "only the real failure notified")

	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320HealthyResult(uint(ch.ID), base.Add(10*time.Minute)),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.Recovered, "real healthy round closes the cycle")
}

// TestGC320N03OneMailPerCycleAcrossComponents 验证：同一轮里多个分项失败
// （分项错误 + 鉴权失败）只产生一封登录失败邮件，不按分项数量放大。
func TestGC320N03OneMailPerCycleAcrossComponents(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	ch := f.seedChannel(t, "n03-multi", "N03 多分项渠道")
	f.seedSharedRecipients(t, []string{"one@example.com"})

	at := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	r := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", at)
	r.BalanceError = "balance unavailable"
	r.BalanceKind = service.UpMonErrUpstream5xx
	r.RatesError = "rates unavailable"
	r.RatesKind = service.UpMonErrNetwork
	r.CostsError = "costs unavailable"
	r.CostsKind = service.UpMonErrRateLimited

	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{r})
	require.NoError(t, err)
	require.Equal(t, 1, summary.EventsCreated, "one event for the whole round")
	require.Equal(t, 1, summary.MailsEnqueued, "one mail per recipient per round, regardless of component count")
}

// TestGC320N03RecipientsSharedAcrossTriggers 验证手动与周期刷新共用同一批收件人：
// 规则里只勾了别的渠道/事件，登录失败仍走共用收件人。
func TestGC320N03RecipientsSharedAcrossTriggers(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	ch := f.seedChannel(t, "n03-shared", "N03 共用渠道")
	other := f.seedChannel(t, "n03-other", "N03 其他渠道")
	f.seedSharedRecipients(t, []string{"oncall@example.com"})

	// 一条只看别处的规则，故意不覆盖本渠道也不包含 login_failed。
	_, err := f.store.UpsertNotifyRules(ctx, service.UpMonNotifyRulesWrite{
		Rules: []service.UpMonNotifyRuleWrite{{
			Name: "只在其他渠道看余额", Recipients: []string{"balanceonly@example.com"},
			Mode: "all", Events: []string{service.UpMonNotifyEventBalanceLow},
			ChannelIDs: []int64{other.ID}, Enabled: true,
			Thresholds: json.RawMessage("{}"),
		}},
	})
	require.NoError(t, err)

	at := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", at),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.MailsEnqueued)

	outbox, err := f.store.ListNotifyMail(ctx, "")
	require.NoError(t, err)
	require.Len(t, outbox, 1)
	require.Equal(t, "oncall@example.com", outbox[0].Recipient, "login_failed always uses the shared recipients")
}

// TestGC320N03TwoChannelsSameSharedRecipient 是 #2173 的反例：
//
// 两个不同渠道共用同一个收件人地址时，各自的首次登录失败必须各成 1 个事件、
// 各成 1 行归属正确的 outbox、各收 1 封独立邮件。upmon_mail_outbox.dedup_key
// 全表唯一，而事件去重键只在渠道内唯一——若投递键只拼"事件键+邮箱"就会撞键，
// 第二封被 DO NOTHING 丢掉且 enqueued 计数虚增。这里核实际 inserted 计数与
// 事件→投递唯一性（含渠道身份）。
func TestGC320N03TwoChannelsSameSharedRecipient(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)

	chA := f.seedChannel(t, "n03-two-a", "N03 渠道甲")
	chB := f.seedChannel(t, "n03-two-b", "N03 渠道乙")
	shared := "shared-dup@example.com"
	f.seedSharedRecipients(t, []string{shared})

	base := time.Date(2026, 12, 24, 21, 0, 0, 0, time.UTC)

	// ① 两个渠道各自首次失败（同一轮里）→ 2 个事件、2 行 outbox、2 封邮件。
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(chA.ID), service.UpMonErrLoginFailed, "invalid credentials", base),
		gc320LoginFailedResult(uint(chB.ID), service.UpMonErrLoginFailed, "invalid credentials", base),
	})
	require.NoError(t, err)
	require.Equal(t, 2, summary.EventsCreated, "each channel's first failure is its own event")
	require.Equal(t, 2, summary.MailsEnqueued, "both channels enqueue to the same shared address (counted from real inserted)")

	outbox, err := f.store.ListNotifyMail(ctx, "")
	require.NoError(t, err)
	require.Len(t, outbox, 2, "two distinct outbox rows must exist, not one dropped by a colliding dedup_key")

	byChannel := map[int64]service.UpMonNotifyMail{}
	for _, m := range outbox {
		require.Equal(t, shared, m.Recipient)
		require.Equal(t, service.UpMonNotifyEventLoginFailed, m.TemplateKey)
		_, dup := byChannel[m.ChannelID]
		require.False(t, dup, "outbox rows must be attributed to distinct channels, got duplicate channel %d", m.ChannelID)
		byChannel[m.ChannelID] = m
	}
	require.Contains(t, byChannel, chA.ID)
	require.Contains(t, byChannel, chB.ID)
	require.NotEqual(t, byChannel[chA.ID].DedupKey, byChannel[chB.ID].DedupKey, "dedup_key must carry channel identity")
	require.NotEqual(t, byChannel[chA.ID].EventID, byChannel[chB.ID].EventID, "each row links to its own event")

	// 事件表里也应是 2 条（按 (channel_id,dedup_key) 唯一，不互相撞）。
	var eventCount int
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM upmon_events WHERE event_type=$1 AND channel_id IN ($2,$3)`,
		service.UpMonNotifyEventLoginFailed, chA.ID, chB.ID).Scan(&eventCount))
	require.Equal(t, 2, eventCount, "two channels must have two login_failed events")

	// ② 两个渠道各重复一次 → 不新增任何事件或邮件。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(chA.ID), service.UpMonErrLoginFailed, "invalid credentials", base.Add(time.Minute)),
		gc320LoginFailedResult(uint(chB.ID), service.UpMonErrLoginFailed, "invalid credentials", base.Add(time.Minute)),
	})
	require.NoError(t, err)
	require.Zero(t, summary.EventsCreated, "repeat failures in the same cycle must dedup")
	require.Zero(t, summary.MailsEnqueued)
	outbox, err = f.store.ListNotifyMail(ctx, "")
	require.NoError(t, err)
	require.Len(t, outbox, 2, "repeats must not add outbox rows")

	// ③ 只恢复甲 → 只有甲进下一周期；乙仍在旧周期。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320HealthyResult(uint(chA.ID), base.Add(2*time.Minute)),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.Recovered)
	require.Zero(t, summary.MailsEnqueued)

	// ④ 甲恢复后再失败 → 只新增甲的一封，乙不重复发。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(chA.ID), service.UpMonErrLoginFailed, "invalid credentials", base.Add(3*time.Minute)),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.EventsCreated, "only the recovered channel opens a new cycle")
	require.Equal(t, 1, summary.MailsEnqueued, "only that channel enqueues one new mail")

	outbox, err = f.store.ListNotifyMail(ctx, "")
	require.NoError(t, err)
	require.Len(t, outbox, 3, "two initial + one from 甲's second cycle")
	perChannel := map[int64]int{}
	for _, m := range outbox {
		perChannel[m.ChannelID]++
	}
	require.Equal(t, map[int64]int{chA.ID: 2, chB.ID: 1}, perChannel,
		"甲 2 封（两个周期）、乙 1 封（原周期未变）")

	// ⑤ 隔离 SMTP 实收：3 封，每封主题/正文标明所属渠道，不串台。
	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, delivery.Claimed)
	require.Equal(t, 3, delivery.Sent)

	mails := f.smtp.Mails()
	require.Len(t, mails, 3, "isolated SMTP must receive three independent messages")
	subjects := map[string]int{}
	for _, m := range mails {
		require.Len(t, m.To, 1)
		require.Equal(t, shared, m.To[0])
		subjects[gc320DecodeSubject(m.Subject)]++
	}
	subjectA, subjectB := 0, 0
	for subj, n := range subjects {
		switch {
		case strings.Contains(subj, "N03 渠道甲"):
			subjectA += n
		case strings.Contains(subj, "N03 渠道乙"):
			subjectB += n
		default:
			t.Fatalf("unexpected subject without channel name: %q", subj)
		}
	}
	require.Equal(t, 2, subjectA, "甲 的两封独立邮件")
	require.Equal(t, 1, subjectB, "乙 的一封独立邮件")

	// 全部 outbox 行已 sent，再跑 DeliverDue 不再发。
	delivery, err = f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Zero(t, delivery.Claimed)
	require.Len(t, f.smtp.Mails(), 3)
}

// ---------------------------------------------------------------------------
// N04 · 箱+送：事务后入队、隔离 SMTP 实收真实 MIME、部分收件人失败重试
// ---------------------------------------------------------------------------

// TestGC320N04DeliversRealMimeToIsolatedSMTP 验证：
//   - 事件与 outbox 行同事务落库（本轮只入队、不发信）；
//   - DeliverDue 后用现有 EmailService 发出真实 MIME（From/To/Subject/MIME 头齐全）；
//   - 收件人只有共用收件人，且主题指明渠道与"登录失败"。
func TestGC320N04DeliversRealMimeToIsolatedSMTP(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)
	ch := f.seedChannel(t, "n04-deliver", "N04 投递渠道")
	f.seedSharedRecipients(t, []string{"mime1@example.com", "mime2@example.com"})

	at := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", at),
	})
	require.NoError(t, err)
	require.Equal(t, 2, summary.MailsEnqueued)
	require.Zero(t, f.smtp.Len(), "mail must not be sent inside the event transaction")

	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, delivery.Claimed)
	require.Equal(t, 2, delivery.Sent, "both recipients delivered")
	require.Zero(t, delivery.Failed)

	mails := f.smtp.Mails()
	require.Len(t, mails, 2, "isolated SMTP must have received exactly two messages")
	got := map[string]bool{}
	for _, m := range mails {
		require.Len(t, m.To, 1)
		got[m.To[0]] = true
		raw := m.Raw
		for _, want := range []string{"From: ", "To: ", "Message-ID: ", "MIME-Version: 1.0", "Content-Type: text/html; charset=UTF-8", "Content-Transfer-Encoding: quoted-printable"} {
			require.Contains(t, raw, want, "real MIME header missing: %s", want)
		}
		// 主题是 RFC2047 编码的中文，解码后必须指示"登录失败"。
		require.Contains(t, gc320DecodeSubject(m.Subject), "登录失败", "subject must state login failure, got %q", m.Subject)
		require.Contains(t, gc320DecodeBody(raw), "N04 投递渠道", "body must name the channel")
		require.Contains(t, gc320DecodeBody(raw), "账号凭据被上游拒绝")
		require.Contains(t, gc320DecodeBody(raw), "invalid credentials")
	}
	require.Equal(t, map[string]bool{"mime1@example.com": true, "mime2@example.com": true}, got)

	// outbox 全部 sent，且重复 DeliverDue 不会再发。
	outbox, err := f.store.ListNotifyMail(ctx, "sent")
	require.NoError(t, err)
	require.Len(t, outbox, 2)
	delivery, err = f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Zero(t, delivery.Claimed, "sent rows are not claimed again")
	require.Len(t, f.smtp.Mails(), 2, "no duplicate delivery for already-sent recipients")
}

// TestGC320N04PartialRecipientFailureRetriesOnlyFailed 验证部分收件人失败：
// 失败行重试，已成功收件人不重复投递。
func TestGC320N04PartialRecipientFailureRetriesOnlyFailed(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)
	ch := f.seedChannel(t, "n04-partial", "N04 部分失败渠道")
	f.seedSharedRecipients(t, []string{"good@example.com", "bad@example.com"})

	at := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	_, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", at),
	})
	require.NoError(t, err)

	flaky := &gc320FlakyMailer{inner: f.email, failTo: map[string]int{"bad@example.com": 1}}
	f.notify.Mailer = flaky
	f.notify.RetryBackoff = time.Millisecond

	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, delivery.Claimed)
	require.Equal(t, 1, delivery.Sent)
	require.Equal(t, 1, delivery.Failed)

	// 失败行重试一次即成功；成功行不被再次领取。
	time.Sleep(5 * time.Millisecond)
	delivery, err = f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, delivery.Claimed, "only the failed recipient is retried")
	require.Equal(t, 1, delivery.Sent)

	sent, err := f.store.ListNotifyMail(ctx, "sent")
	require.NoError(t, err)
	require.Len(t, sent, 2)
	perRecipient := map[string]int{}
	for _, m := range sent {
		perRecipient[m.Recipient]++
	}
	require.Equal(t, map[string]int{"good@example.com": 1, "bad@example.com": 1}, perRecipient,
		"already-sent recipient must not be re-sent")
	attempts := map[string]int{}
	for _, call := range flaky.Calls() {
		attempts[call]++
	}
	require.Equal(t, 1, attempts["good@example.com"], "good recipient attempted once")
	require.Equal(t, 2, attempts["bad@example.com"], "bad recipient attempted twice")
}

type gc320UpMonMailerFunc func(context.Context, string, string, string) error

func (f gc320UpMonMailerFunc) SendEmail(ctx context.Context, to, subject, body string) error {
	return f(ctx, to, subject, body)
}

func TestGC320N04ConcurrentMailClaimsAndRetryCutoff(t *testing.T) {
	f := newGC320UpMailFixture(t)
	defer f.db.Close()
	ctx := context.Background()
	f.resetNotifyState(t)
	channel := f.seedChannel(t, "n04-concurrent-mail", "Concurrent delivery")
	at := time.Now().UTC()
	_, _, count, err := f.store.EnqueueNotifyEvent(ctx, service.UpMonNotifyEvent{
		ChannelID: channel.ID, DedupKey: "concurrent-mail", EventType: service.UpMonNotifyEventLoginFailed, OccurredAt: at,
	}, []service.UpMonNotifyMailDraft{
		{Recipient: "first@example.invalid", NextAttemptAt: &at},
		{Recipient: "retry@example.invalid", NextAttemptAt: &at},
		{Recipient: "third@example.invalid", NextAttemptAt: &at},
	})
	require.NoError(t, err)
	require.Equal(t, 3, count)

	entered := make(chan string, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	first := &service.UpMonNotifyService{Store: f.store, Owner: "shared-prefix", Now: func() time.Time { return at }, BatchSize: 1}
	first.Mailer = gc320UpMonMailerFunc(func(_ context.Context, to, _, _ string) error {
		entered <- to
		<-release
		return nil
	})
	firstCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type deliveryResult struct {
		summary service.UpMonNotifyDeliverySummary
		err     error
	}
	firstDone := make(chan deliveryResult, 1)
	go func() {
		summary, err := first.DeliverDue(firstCtx)
		firstDone <- deliveryResult{summary, err}
	}()
	select {
	case to := <-entered:
		require.Equal(t, "first@example.invalid", to)
	case result := <-firstDone:
		t.Fatalf("first worker exited before sending: %+v, %v", result.summary, result.err)
	}

	clock := at.Add(10 * time.Second)
	calls := []string{}
	second := &service.UpMonNotifyService{
		Store: f.store, Owner: "shared-prefix", Now: func() time.Time { return clock }, BatchSize: 5, RetryBackoff: time.Second,
	}
	second.Mailer = gc320UpMonMailerFunc(func(_ context.Context, to, _, _ string) error {
		calls = append(calls, to)
		clock = clock.Add(2 * time.Second)
		if to == "retry@example.invalid" && len(calls) == 1 {
			return errors.New("temporary SMTP error")
		}
		return nil
	})
	secondResult, err := second.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, service.UpMonNotifyDeliverySummary{Claimed: 2, Sent: 1, Failed: 1}, secondResult)
	require.Equal(t, []string{"retry@example.invalid", "third@example.invalid"}, calls)
	cancel()
	unblock()
	firstResult := <-firstDone
	require.NoError(t, firstResult.err, "a confirmed SMTP send survives delivery shutdown")
	require.Equal(t, service.UpMonNotifyDeliverySummary{Claimed: 1, Sent: 1}, firstResult.summary)

	secondResult, err = second.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, service.UpMonNotifyDeliverySummary{Claimed: 1, Sent: 1}, secondResult)
	require.Equal(t, []string{"retry@example.invalid", "third@example.invalid", "retry@example.invalid"}, calls)
	rows, err := f.store.ListNotifyMail(ctx, "sent")
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, 1, rows[0].AttemptCount)
	require.Equal(t, 2, rows[1].AttemptCount)
	require.Equal(t, 1, rows[2].AttemptCount)
}

func TestGC320N04ExpiredOwnerCannotMarkNewLease(t *testing.T) {
	f := newGC320UpMailFixture(t)
	defer f.db.Close()
	ctx := context.Background()
	f.resetNotifyState(t)
	ch := f.seedChannel(t, "n04-mail-lease", "Mail lease")
	at := time.Now().UTC()
	_, _, _, err := f.store.EnqueueNotifyEvent(ctx, service.UpMonNotifyEvent{
		ChannelID: ch.ID, DedupKey: "stale-lease", EventType: service.UpMonNotifyEventLoginFailed, OccurredAt: at,
	}, []service.UpMonNotifyMailDraft{{Recipient: "reader@example.invalid", NextAttemptAt: &at}})
	require.NoError(t, err)
	first, err := f.store.ClaimDueNotifyMail(ctx, "worker:first", 1, time.Second, at, at)
	require.NoError(t, err)
	require.Len(t, first, 1)
	second, err := f.store.ClaimDueNotifyMail(ctx, "worker:second", 1, time.Second, at, at.Add(2*time.Second))
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Equal(t, first[0].ID, second[0].ID)
	require.ErrorIs(t, f.store.MarkNotifyMailResult(ctx, first[0].ID, "worker:first", true, "", nil), repository.ErrUpmonMailLeaseLost)
	require.NoError(t, f.store.MarkNotifyMailResult(ctx, second[0].ID, "worker:second", true, "", nil))
}

// TestGC320N04NoSMTPStillKeepsMonitorWorking 验证没有 SMTP 配置时：
// 管理员 HTTP GET 直接显示未送达（pending=1 + 脱敏 last_error，state=undelivered_pending）；
// 配好 SMTP 后投递成功，GET 回到 0/空；监控本身始终可用。
func TestGC320N04NoSMTPStillKeepsMonitorWorking(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	ch := f.seedChannel(t, "n04-nosmtp", "N04 无 SMTP 渠道")
	f.seedSharedRecipients(t, []string{"nosmtp@example.com"})

	// 把 SMTP 配置整体删掉（模拟"没配 SMTP"的部署）。
	_, err := f.db.ExecContext(ctx, `DELETE FROM settings WHERE key LIKE 'smtp_%'`)
	require.NoError(t, err)

	at := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", at),
	})
	require.NoError(t, err, "monitoring must keep working without SMTP")
	require.Equal(t, 1, summary.EventsCreated)
	require.Zero(t, summary.Undelivered, "row is enqueued; only the delivery is missing")

	f.notify.RetryBackoff = time.Millisecond
	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, delivery.Failed)
	require.Zero(t, f.smtp.Len())

	// 管理员 HTTP 回读：pending=1 + 脱敏 last_error，state 体现"未送达/待重试"。
	code, payload := f.do(http.MethodGet, "/api/v1/admin/settings/upstream-monitor-email", "")
	require.Equal(t, http.StatusOK, code, "%v", payload)
	st := gc320DeliveryStatus(t, payload)
	require.Equal(t, "pending", st["state"])
	require.EqualValues(t, 1, st["pending"], "GET must expose pending undelivered rows")
	require.EqualValues(t, 0, st["dead"])
	require.EqualValues(t, 0, st["undelivered"], "recipients exist; this is the SMTP branch")
	lastErr, _ := st["last_error"].(string)
	require.Contains(t, lastErr, "EMAIL_NOT_CONFIGURED", "GET last_error must carry the real sanitized error")
	require.Contains(t, lastErr, "not configured")
	require.NotContains(t, lastErr, "nosmtp@example.com")
	raw, _ := json.Marshal(payload)
	require.NotContains(t, string(raw), "nosmtp@example.com", "GET must never echo plaintext recipients")

	// 配好 SMTP 后投递成功 → GET 读数回到 0/空。
	f.restoreSMTP(t)
	// Advance past the retry watermark independently of the HTTP round-trip latency.
	f.notify.Now = func() time.Time { return time.Now().Add(f.notify.RetryBackoff) }
	delivery, err = f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, delivery.Sent)
	require.Len(t, f.smtp.Mails(), 1)
	require.Equal(t, []string{"nosmtp@example.com"}, f.smtp.Mails()[0].To)

	code, payload = f.do(http.MethodGet, "/api/v1/admin/settings/upstream-monitor-email", "")
	require.Equal(t, http.StatusOK, code, "%v", payload)
	st = gc320DeliveryStatus(t, payload)
	require.EqualValues(t, 0, st["pending"], "delivered row leaves pending")
	require.EqualValues(t, 0, st["dead"])
	require.Equal(t, "", st["last_error"], "successful delivery clears last_error in GET")
	require.Equal(t, "ok", st["state"])
	require.EqualValues(t, 1, st["sent"])

	// 投递失败的 last_error 常带收件人地址：HTTP 回读必须脱敏，不能把明文地址泄给设置页。
	ch2 := f.seedChannel(t, "n04-nosmtp-mask", "N04 无 SMTP 脱敏渠道")
	f.seedSharedRecipients(t, []string{"someone@example.com"})
	f.notify.Mailer = &gc320FlakyMailer{inner: f.email, failTo: map[string]int{"someone@example.com": 1}}
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch2.ID), service.UpMonErrLoginFailed, "invalid credentials", at.Add(time.Minute)),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.MailsEnqueued)
	delivery, err = f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, delivery.Failed)
	code, payload = f.do(http.MethodGet, "/api/v1/admin/settings/upstream-monitor-email", "")
	require.Equal(t, http.StatusOK, code, "%v", payload)
	st = gc320DeliveryStatus(t, payload)
	require.EqualValues(t, 1, st["pending"])
	maskedErr, _ := st["last_error"].(string)
	require.Contains(t, maskedErr, "s***e@example.com", "last_error must mask embedded addresses: %s", maskedErr)
	require.NotContains(t, maskedErr, "someone@example.com", "GET last_error must never leak plaintext address")
}

// N05 · 规+箱：邮件只含渠道/脱敏账号/时间/原因/本站入口，无凭据
// ---------------------------------------------------------------------------

// TestGC320N05NoCredentialsInMailOrOutbox 验证：
//   - outbox 的 template_vars 与实收邮件里都没有密码/Key/Cookie/Authorization；
//   - 账号是脱敏的，正文不含第三方通知链接；
//   - 网络超时的原因文本不冒充"密码失效"。
func TestGC320N05NoCredentialsInMailOrOutbox(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)
	ch := f.seedChannel(t, "n05-secret", "N05 凭据渠道")
	f.seedSharedRecipients(t, []string{"secret@example.com"})

	// 把"敏感"内容塞进上游错误原文与会话字段，验证不会被带进邮件。
	result := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed,
		"invalid credentials password=hunter2 token=sk-live-abc123 Authorization: Bearer eyJhbGciOi", time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC))
	result.Session = &service.UpMonSession{
		UserID:       "42",
		AccessToken:  "sk-live-abc123",
		RefreshToken: "rt-secret-xyz",
		Cookie:       "sessionid=cookie-secret",
	}
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{result})
	require.NoError(t, err)
	require.Equal(t, 1, summary.EventsCreated)

	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT 1`).Scan(new(int)))
	rows, err := f.db.QueryContext(ctx, `SELECT template_vars::text, dedup_key, recipient FROM upmon_mail_outbox`)
	require.NoError(t, err)
	var snapshot []string
	for rows.Next() {
		var vars, dedup, recipient string
		require.NoError(t, rows.Scan(&vars, &dedup, &recipient))
		snapshot = append(snapshot, vars)
	}
	rows.Close()
	require.Len(t, snapshot, 1)

	secrets := []string{"hunter2", "sk-live-abc123", "rt-secret-xyz", "cookie-secret", "eyJhbGciOi", "sessionid="}
	for _, blob := range snapshot {
		for _, bad := range secrets {
			require.NotContains(t, blob, bad, "outbox template_vars must not persist credentials")
		}
		require.Contains(t, blob, "***", "account must be masked in outbox")
		require.NotContains(t, strings.ToLower(blob), "telegram")
		require.NotContains(t, strings.ToLower(blob), "webhook")
	}

	// 事件 payload 同样不得含凭据。
	events, err := f.repo.ListEventsByChannel(ctx, ch.ID, 10)
	require.NoError(t, err)
	require.Len(t, events, 1)
	for _, bad := range secrets {
		require.NotContains(t, string(events[0].Payload), bad)
	}

	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, delivery.Sent)

	mails := f.smtp.Mails()
	require.Len(t, mails, 1)
	body := gc320DecodeBody(mails[0].Raw)
	for _, bad := range secrets {
		require.NotContains(t, body, bad, "delivered mail must not contain credentials")
		require.NotContains(t, mails[0].Raw, bad)
	}
	require.NotContains(t, strings.ToLower(body), "t.me/")
	require.NotContains(t, strings.ToLower(body), "hooks.slack")
	require.NotContains(t, strings.ToLower(body), "webhook")
	// 本站入口存在，且是本站域名。
	require.Contains(t, body, "打开上游监控")
	require.Contains(t, body, "http://127.0.0.1:9/admin/upstream-monitor")
	// 脱敏账号：只留首尾各 1 字符。
	require.Contains(t, body, "o***t", "account must be masked to first/last char")
	require.NotContains(t, body, "operator-n05-secret")
}

// TestGC320N05NetworkTimeoutNotReportedAsPassword 验证网络超时不会被写成密码失效。
func TestGC320N05NetworkTimeoutNotReportedAsPassword(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	ch := f.seedChannel(t, "n05-timeout", "N05 超时渠道")
	f.seedSharedRecipients(t, []string{"timeout@example.com"})

	// 分类器把超时归 network 且 LoginFailed=false：不得产生登录失败邮件。
	timeout := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrNetwork, "dial tcp 10.0.0.1:443: i/o timeout",
		time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC))
	timeout.LoginFailed = false
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{timeout})
	require.NoError(t, err)
	require.Zero(t, summary.EventsCreated)
	require.Zero(t, summary.MailsEnqueued)

	outbox, err := f.store.ListNotifyMail(ctx, "")
	require.NoError(t, err)
	require.Empty(t, outbox)

	// 即便分类器误标（LoginFailed=true）但类别是 network，也不得当成登录失败。
	misclassified := gc320LoginFailedResult(uint(ch.ID), service.UpMonErrNetwork, "i/o timeout",
		time.Date(2026, 12, 24, 18, 5, 0, 0, time.UTC))
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{misclassified})
	require.NoError(t, err)
	require.Zero(t, summary.EventsCreated, "network kind must never become login_failed")
	outbox, err = f.store.ListNotifyMail(ctx, "")
	require.NoError(t, err)
	require.Empty(t, outbox)
}

// ---------------------------------------------------------------------------
// 投递辅助
// ---------------------------------------------------------------------------

// TestGC320N04DeliveryLoopIsTheOnlyTimerConsumer 验证 upmon_mail_outbox 有一个
// 独立的定时消费者：告警只由它发信，刷新路径不直接发信；循环幂等启动、可停止，
// 且落库但未投递的行能在下一轮被领走（进程重启/刷新失败后补发）。
func TestGC320N04DeliveryLoopIsTheOnlyTimerConsumer(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)

	ch := f.seedChannel(t, "n04-loop", "N04 定时消费渠道")
	f.seedSharedRecipients(t, []string{"loop@example.com"})

	// ① 写事件后刷新路径绝不自己发信：SMTP 里此时必须仍然 0 封。
	at := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", at),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.EventsCreated)
	require.Equal(t, 1, summary.MailsEnqueued)
	require.Empty(t, f.smtp.Mails(), "OnRefreshResults must only enqueue, never send")

	// 事件已落库、投递行待发（pending）。
	outbox, err := f.store.ListNotifyMail(ctx, "pending")
	require.NoError(t, err)
	require.Len(t, outbox, 1, "outbox row must be persisted before any send")

	// ② 启动唯一消费者；捞到临时地址时立刻投递。
	f.notify.SetDeliverInterval(20 * time.Millisecond)
	loopCtx, cancel := context.WithCancel(ctx)
	f.notify.StartDelivery(loopCtx)
	t.Cleanup(func() {
		cancel()
		f.notify.StopDelivery()
	})
	require.True(t, f.notify.DeliveryRunning())
	// 幂等：再启动一次不会起第二个循环，也不会重复发。
	f.notify.StartDelivery(loopCtx)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && len(f.smtp.Mails()) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	require.Len(t, f.smtp.Mails(), 1, "the delivery loop must send exactly one mail")

	// 再观察几轮，不得重复投递。
	time.Sleep(200 * time.Millisecond)
	require.Len(t, f.smtp.Mails(), 1, "sent rows must never be re-sent")

	// ③ 停止循环后不再投递；停止是幂等的，且停止后重启仍能补发新行。
	f.notify.StopDelivery()
	require.False(t, f.notify.DeliveryRunning())
	f.notify.StopDelivery()

	// 停掉循环后在库里留一条待投递行（模拟进程停机期间产生告警）。
	// 先让该渠道恢复（恢复事件不带邮件，只推进故障周期号），
	// 再失败一次 → 新周期会生成一封新告警，此时没有消费者在跑，只能躺在箱子里。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320HealthyResult(uint(ch.ID), at.Add(time.Hour)),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.Recovered, "recovery advances the fault cycle")

	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", at.Add(2*time.Hour)),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.EventsCreated, "a new failure cycle opens after recovery")
	require.Equal(t, 1, summary.MailsEnqueued)
	pendingAfterStop, err := f.store.ListNotifyMail(ctx, "pending")
	require.NoError(t, err)
	require.NotEmpty(t, pendingAfterStop, "alerts must sit in the outbox while no consumer runs")
	require.Len(t, f.smtp.Mails(), 1, "no consumer running means no send")

	// 重启消费者 → 补发。
	f.notify.StartDelivery(loopCtx)
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && len(f.storeListPending(t, ctx)) > 0 {
		time.Sleep(20 * time.Millisecond)
	}
	require.Empty(t, f.storeListPending(t, ctx), "restarted consumer must drain rows left behind")
	require.Len(t, f.smtp.Mails(), 2, "the row left behind must be delivered exactly once on restart")
}

// storeListPending 是 pending 行的小包装（避免测试里重复写 ListNotifyMail）。
func (f *gc320UpMailFixture) storeListPending(t *testing.T, ctx context.Context) []service.UpMonNotifyMail {
	t.Helper()
	rows, err := f.store.ListNotifyMail(ctx, "pending")
	require.NoError(t, err)
	return rows
}

// gc320FlakyMailer 模拟"部分收件人投递失败"的外发通道。
type gc320FlakyMailer struct {
	inner  service.UpMonNotifyMailer
	failTo map[string]int
	mu     sync.Mutex
	calls  []string
}

func (m *gc320FlakyMailer) SendEmail(ctx context.Context, to, subject, body string) error {
	m.mu.Lock()
	m.calls = append(m.calls, to)
	remaining, shouldFail := m.failTo[to]
	if shouldFail && remaining > 0 {
		m.failTo[to] = remaining - 1
	}
	m.mu.Unlock()
	if shouldFail && remaining > 0 {
		// 真实 SMTP 拒收错误常带收件人地址；故意保留，验证 HTTP last_error 会脱敏。
		return fmt.Errorf("smtp rcpt %s: 550 mailbox unavailable", to)
	}
	return m.inner.SendEmail(ctx, to, subject, body)
}

func (m *gc320FlakyMailer) Calls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.calls))
	copy(out, m.calls)
	return out
}

func gc320DecodeSubject(encoded string) string {
	dec := new(mime.WordDecoder)
	out, err := dec.DecodeHeader(encoded)
	if err != nil {
		return encoded
	}
	return out
}

// gc320DecodeBody 解码 quoted-printable 正文（够用的最小实现，便于断言可读文本）。
func gc320DecodeBody(raw string) string {
	idx := strings.Index(raw, "\r\n\r\n")
	if idx < 0 {
		return raw
	}
	body := raw[idx+4:]
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
	if err != nil {
		return body
	}
	return string(decoded)
}

// ---------------------------------------------------------------------------
// N02 · 规：事件映射与规则命中（渠道/组/事件三维）
// ---------------------------------------------------------------------------

// TestGC320N02EventMappingAndRuleMatching 验证：
//   - 余额低于阈值 → balance_low，只投命中"该渠道 + balance_low"的规则；
//   - 同一事件在命中规则的收件人集合内去重（不重复发同一个邮箱）；
//   - groups 模式只对命中分组的渠道生效；
//   - 规则点选的事件之外，绝不产生邮件。
func TestGC320N02EventMappingAndRuleMatching(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)

	ch := f.seedChannel(t, "n02-event", "N02 事件渠道")
	other := f.seedChannel(t, "n02-other", "N02 别处渠道")
	grp := f.seedGroup(t, ch.ID, "rid:1001", "主要分组")
	// 余额告警是渠道级阈值：没有它 upMonNotifyApplySubscriptions 不会判定 balance_low。
	f.setChannelAlerting(t, ch.ID, "5", false)

	// 规则一：本渠道 all + balance_low → a、b；规则二：同事件重复收件人 b、c → 合计 a,b,c。
	f.seedRule(t, map[string]any{
		"name": "本渠道余额", "recipients": []string{"a@example.com", "b@example.com"},
		"mode": "all", "events": []string{"balance_low"}, "enabled": true,
		"channel_ids": []int64{ch.ID},
	})
	f.seedRule(t, map[string]any{
		"name": "重复收件人", "recipients": []string{"b@example.com", "C@Example.com"},
		"mode": "all", "events": []string{"balance_low"}, "enabled": true,
		"channel_ids": []int64{ch.ID},
	})
	// 规则三：groups 模式，命中"主要分组"；这条渠道该分组存在。
	f.seedRule(t, map[string]any{
		"name": "分组命中", "recipients": []string{"group@example.com"},
		"mode": "groups", "groups": []string{grp.StableKey}, "events": []string{"balance_low"},
		"enabled": true, "channel_ids": []int64{ch.ID},
	})
	// 规则四：只看别处渠道 → 不应命中本次事件。
	f.seedRule(t, map[string]any{
		"name": "别处余额", "recipients": []string{"otheronly@example.com"},
		"mode": "all", "events": []string{"balance_low"}, "enabled": true,
		"channel_ids": []int64{other.ID},
	})
	// 规则五：本渠道但事件列表不含 balance_low → 不应命中。
	f.seedRule(t, map[string]any{
		"name": "只报公告", "recipients": []string{"announce@example.com"},
		"mode": "all", "events": []string{"announcement"}, "enabled": true,
		"channel_ids": []int64{ch.ID},
	})
	// 规则六：禁用 → 不应命中。
	f.seedRule(t, map[string]any{
		"name": "已禁用", "recipients": []string{"disabled@example.com"},
		"mode": "all", "events": []string{"balance_low"}, "enabled": false,
		"channel_ids": []int64{ch.ID},
	})

	at := time.Date(2026, 12, 24, 19, 0, 0, 0, time.UTC)
	bal := 3.5
	result := &service.UpMonRefreshResult{
		ChannelID:        uint(ch.ID),
		ChannelType:      "sub2api",
		Generation:       5,
		AttemptedAt:      at,
		Balance:          &service.UpMonBalanceResult{Balance: &bal, Currency: "USD", SampledAt: at},
		Applied:          true,
		StoredGeneration: 6,
	}
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{result})
	require.NoError(t, err)
	require.Equal(t, 1, summary.EventsCreated, "balance below threshold maps to balance_low")
	// a、b、c（大小写归一后去重）、group 共 4 人。
	require.Equal(t, 4, summary.MailsEnqueued, "命中规则 a,b,c+group，去重 b，排除别处/他事件/禁用")

	outbox, err := f.store.ListNotifyMail(ctx, "")
	require.NoError(t, err)
	got := map[string]bool{}
	for _, m := range outbox {
		got[m.Recipient] = true
		// outbox 的 MailType 归一为 upmon_notify，事件类型落在 TemplateKey
		// （repository/upstream_monitor_outbox.go:361-366 赋值为 in.EventType）。
		require.Equal(t, service.UpMonNotifyEventBalanceLow, m.TemplateKey)
	}
	require.Equal(t, map[string]bool{
		"a@example.com": true, "b@example.com": true, "c@example.com": true, "group@example.com": true,
	}, got)
	require.False(t, got["otheronly@example.com"])
	require.False(t, got["announce@example.com"])
	require.False(t, got["disabled@example.com"])
	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 4, delivery.Sent)
	for _, m := range f.smtp.Mails() {
		require.Contains(t, gc320DecodeSubject(m.Subject), "余额不足")
		require.Contains(t, gc320DecodeBody(m.Raw), "当前余额 3.5 USD，低于阈值 5 USD")
	}

	// 余额高于阈值 → 不产生事件（阈值由渠道/规则决定，不误报）。
	high := 999.0
	result2 := &service.UpMonRefreshResult{
		ChannelID: uint(ch.ID), ChannelType: "sub2api", Generation: 6, AttemptedAt: at.Add(time.Minute),
		Balance: &service.UpMonBalanceResult{Balance: &high, Currency: "USD", SampledAt: at}, Applied: true, StoredGeneration: 7,
	}
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{result2})
	require.NoError(t, err)
	require.Zero(t, summary.EventsCreated, "healthy balance must not alert")
}

// TestGC320N02AnnouncementAndSubscriptionEvents 验证公告与订阅窗口事件的映射。
func TestGC320N02AnnouncementAndSubscriptionEvents(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)

	ch := f.seedChannel(t, "n02-sub", "N02 订阅渠道")
	// 订阅窗口判定只在渠道启用订阅时生效（ch.SubscriptionEnabled）。
	f.setChannelAlerting(t, ch.ID, "", true)
	f.seedRule(t, map[string]any{
		"name": "公告与订阅", "recipients": []string{"sub@example.com"},
		"mode": "all", "enabled": true,
		"events": []string{
			service.UpMonNotifyEventAnnouncement,
			service.UpMonNotifyEventSubDailyLow,
			service.UpMonNotifyEventSubWeeklyLow,
			service.UpMonNotifyEventSubMonthlyLow,
			service.UpMonNotifyEventSubExpiring,
		},
		"thresholds": map[string]any{
			"subscription_daily_remaining_percent":   10,
			"subscription_weekly_remaining_percent":  10,
			"subscription_monthly_remaining_percent": 10,
			"subscription_expiry_hours":              24,
		},
		"channel_ids": []int64{ch.ID},
	})

	at := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)
	resetsAt := at.Add(4 * time.Hour)
	expiresAt := at.Add(2 * time.Hour)
	r := &service.UpMonRefreshResult{
		ChannelID: uint(ch.ID), ChannelType: "sub2api", Generation: 7, AttemptedAt: at,
		Applied: true, StoredGeneration: 8,
		Announcements: []service.UpMonAnnouncement{
			{SourceKey: "n02-ann-1", Title: "维护公告", Content: "今晚维护", PublishedAt: &at},
		},
		Subscriptions: []service.UpMonSubscriptionUsage{
			{
				ID: 1, GroupID: 11, GroupName: "月套餐", Status: "active",
				ExpiresAt: &expiresAt, ExpiresInDays: 0,
				Daily: &service.UpMonSubscriptionWindow{
					LimitUSD: 10, UsedUSD: 9.5, RemainingUSD: 0.5, Percentage: 95, ResetsAt: &resetsAt,
				},
				Weekly:  &service.UpMonSubscriptionWindow{LimitUSD: 50, UsedUSD: 49, RemainingUSD: 1, Percentage: 98},
				Monthly: &service.UpMonSubscriptionWindow{LimitUSD: 120, UsedUSD: 114, RemainingUSD: 6, Percentage: 95},
			},
		},
	}
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{r})
	require.NoError(t, err)
	require.Equal(t, 5, summary.EventsCreated)

	// 同代次重复应用不得再发。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{r})
	require.NoError(t, err)
	require.Zero(t, summary.EventsCreated, "same generation re-applied must dedup")

	var events []string
	rows, err := f.db.QueryContext(ctx, `SELECT DISTINCT event_type FROM upmon_events WHERE channel_id=$1 ORDER BY event_type`, ch.ID)
	require.NoError(t, err)
	for rows.Next() {
		var e string
		require.NoError(t, rows.Scan(&e))
		events = append(events, e)
	}
	rows.Close()
	require.Contains(t, events, service.UpMonNotifyEventAnnouncement)
	for _, e := range events {
		require.NotContains(t, e, "captcha")
		require.NotContains(t, e, "monitor_failed")
	}
	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 5, delivery.Sent)
	bySubject := map[string]string{}
	for _, m := range f.smtp.Mails() {
		bySubject[gc320DecodeSubject(m.Subject)] = gc320DecodeBody(m.Raw)
	}
	require.Contains(t, bySubject[ch.Name+" 上游新公告｜维护公告"], "今晚维护")
	require.Contains(t, bySubject[ch.Name+" 上游订阅每日剩余额度不足"], "月套餐（每日）已用 $9.5000 / $10.0000，剩余 $0.5000（5.0%），提醒阈值 10.0%")
	require.Contains(t, bySubject[ch.Name+" 上游订阅每日剩余额度不足"], "重置时间 2026-12-25 08:00:00 (UTC+8)")
	require.Contains(t, bySubject[ch.Name+" 上游订阅每周剩余额度不足"], "月套餐（每周）已用 $49.0000 / $50.0000，剩余 $1.0000（2.0%）")
	require.Contains(t, bySubject[ch.Name+" 上游订阅每月剩余额度不足"], "月套餐（每月）已用 $114.0000 / $120.0000，剩余 $6.0000（5.0%）")
	require.Contains(t, bySubject[ch.Name+" 上游订阅到期提醒"], "订阅 月套餐 将于 2026-12-25 06:00:00 (UTC+8) 到期")
}

// ---------------------------------------------------------------------------
// 第 1 轮独审返修（B1–B5）
// ---------------------------------------------------------------------------

// TestGC320N01ContractMailTypeAndEvents 钉住 GET 契约与 PUT 事件校验（B1）。
// 契约以参考仓 backend/storage/model.go 的事件全集与实现常量为准：
// mail_type=upstream_monitor，9 项可勾选事件（8 个发信事件 + login_failed），
// login_recovered 与 sub_daily_low 这类简称不是合法可勾选项。
func TestGC320N01ContractMailTypeAndEvents(t *testing.T) {
	f := newGC320UpMailFixture(t)
	f.resetNotifyState(t)
	ch := f.seedChannel(t, "n01-contract", "N01 契约渠道")

	code, payload := f.do(http.MethodGet, "/api/v1/admin/settings/upstream-monitor-email", "")
	require.Equal(t, http.StatusOK, code)
	data, _ := payload["data"].(map[string]any)
	require.Equal(t, "upstream_monitor", data["mail_type"], "mail_type must match implementation constant")

	rawEvents, _ := data["supported_events"].([]any)
	got := make([]string, 0, len(rawEvents))
	for _, e := range rawEvents {
		got = append(got, e.(string))
	}
	want := []string{
		"login_failed", "balance_low", "rate_changed", "announcement",
		"subscription_daily_remaining_low", "subscription_weekly_remaining_low",
		"subscription_monthly_remaining_low", "subscription_expiring",
	}
	require.Equal(t, want, got, "supported_events must be the 8 selectable mail events")
	require.NotContains(t, got, "login_recovered", "login_recovered advances the cycle, never sends mail")

	// 每个可勾选事件都必须被 PUT 接受。
	for i, ev := range want {
		body := fmt.Sprintf(`{"rules":[{"name":"r-%d","recipients":["ev@example.com"],"mode":"all","events":[%q],"enabled":true,"channel_ids":[%d]}]}`, i, ev, ch.ID)
		code, payload := f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", body)
		require.Equal(t, http.StatusOK, code, "event %q must be accepted: %v", ev, payload)
	}

	// 简称与恢复事件都不是可勾选项，必须 400 且不落库。
	for _, bad := range []string{"sub_daily_low", "sub_weekly_low", "sub_monthly_low", "sub_expiring", "login_recovered"} {
		body := fmt.Sprintf(`{"rules":[{"name":"bad","recipients":["ev@example.com"],"mode":"all","events":[%q],"enabled":true,"channel_ids":[%d]}]}`, bad, ch.ID)
		code, payload := f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", body)
		require.Equal(t, http.StatusBadRequest, code, "event %q must be rejected: %v", bad, payload)
	}
	var n int
	require.NoError(t, f.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM upmon_email_rules WHERE recipients::text LIKE '%ev@example.com%'`).Scan(&n))
	require.Equal(t, 1, n, "whole-set replace leaves exactly the last accepted rule")
	var storedEvents string
	require.NoError(t, f.db.QueryRowContext(context.Background(),
		`SELECT events::text FROM upmon_email_rules WHERE recipients::text LIKE '%ev@example.com%'`).Scan(&storedEvents))
	require.Contains(t, storedEvents, "subscription_expiring")
	for _, bad := range []string{"sub_daily_low", "login_recovered", "telegram_only"} {
		require.NotContains(t, storedEvents, bad, "rejected events must never reach the db: %s", bad)
	}
}

// TestGC320N01MaskedRecipientBackfillIsRejected 钉住掩码回填安全（B2 + xiao 追加）：
//   - GET 回读的掩码地址回填到 shared_recipients / rules[].recipients 必须 400，
//     库里原值与版本不变，绝不会有 outbox 行指向星号地址；
//   - 「GET 脱敏 → 只改其他字段（省略 recipients）」后真实收件人保留，
//     触发登录失败时隔离 SMTP 仍收到发给真实地址的邮件。
func TestGC320N01MaskedRecipientBackfillIsRejected(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)
	ch := f.seedChannel(t, "n01-masked", "N01 掩码渠道")

	seed := fmt.Sprintf(`{
		"shared_recipients": ["sharedto@example.com"],
		"rules": [{
			"name": "登录失败规则",
			"recipients": ["ruleto@example.com"],
			"mode": "all",
			"events": ["login_failed"],
			"enabled": true,
			"channel_ids": [%d]
		}]
	}`, ch.ID)
	code, payload := f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", seed)
	require.Equal(t, http.StatusOK, code, "seed: %v", payload)

	code, payload = f.do(http.MethodGet, "/api/v1/admin/settings/upstream-monitor-email", "")
	require.Equal(t, http.StatusOK, code)
	data, _ := payload["data"].(map[string]any)
	shared, _ := data["shared_recipients"].([]any)
	require.Equal(t, []any{"s***o@example.com"}, shared)
	rules, _ := data["rules"].([]any)
	require.Len(t, rules, 1)
	rule := rules[0].(map[string]any)
	require.Equal(t, []any{"r***o@example.com"}, rule["recipients_masked"])
	ruleID := int64(rule["id"].(float64))
	ruleRev := int64(rule["revision"].(float64))

	// ① 掩码回填共用收件人 → 400，库内不变。
	code, payload = f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email",
		`{"shared_recipients": ["s***o@example.com"]}`)
	require.Equal(t, http.StatusBadRequest, code, "masked shared recipient must be rejected: %v", payload)
	require.Contains(t, strings.ToLower(fmt.Sprint(payload["message"])), "masked")

	// ② 掩码回填规则收件人 → 400，库内不变。
	badRule := fmt.Sprintf(`{"rules":[{"id":%d,"revision":%d,"name":"登录失败规则","recipients":["r***o@example.com"],"mode":"all","events":["login_failed"],"enabled":true,"channel_ids":[%d]}]}`,
		ruleID, ruleRev, ch.ID)
	code, payload = f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", badRule)
	require.Equal(t, http.StatusBadRequest, code, "masked rule recipient must be rejected: %v", payload)

	// 库里明文与版本逐字未变。
	var sharedRaw, ruleRaw string
	var revAfter int64
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT recipients::text FROM upmon_email_rules WHERE source='local' AND source_key='login_failed_shared'`).Scan(&sharedRaw))
	require.Contains(t, sharedRaw, "sharedto@example.com")
	require.NotContains(t, sharedRaw, "***")
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT recipients::text, revision FROM upmon_email_rules WHERE id=$1`, ruleID).Scan(&ruleRaw, &revAfter))
	require.Contains(t, ruleRaw, "ruleto@example.com")
	require.NotContains(t, ruleRaw, "***")
	require.Equal(t, ruleRev, revAfter, "rejected write must not bump revision")

	// ③ GET 脱敏 → 只改其他字段（省略 recipients）→ 200，真实收件人保留。
	editOther := fmt.Sprintf(`{"rules":[{"id":%d,"revision":%d,"name":"登录失败规则（改名）","mode":"all","events":["login_failed"],"enabled":true,"channel_ids":[%d]}]}`,
		ruleID, ruleRev, ch.ID)
	code, payload = f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", editOther)
	require.Equal(t, http.StatusOK, code, "editing name without recipients must keep stored recipients: %v", payload)
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT recipients::text FROM upmon_email_rules WHERE id=$1`, ruleID).Scan(&ruleRaw))
	require.Contains(t, ruleRaw, "ruleto@example.com", "omitted recipients must keep plaintext")

	// ④ 真登录失败 → 隔离 SMTP 实收两封，收件人都是真实地址，无星号地址。
	at := time.Date(2026, 12, 24, 21, 0, 0, 0, time.UTC)
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", at),
	})
	require.NoError(t, err)
	require.Equal(t, 2, summary.MailsEnqueued, "shared + rule recipient must both be kept")
	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, delivery.Sent)
	require.Equal(t, 0, delivery.Failed)
	gotTo := map[string]bool{}
	for _, m := range f.smtp.Mails() {
		require.Len(t, m.To, 1)
		require.NotContains(t, m.To[0], "***", "must never deliver to a masked address")
		gotTo[m.To[0]] = true
	}
	require.Equal(t, map[string]bool{"sharedto@example.com": true, "ruleto@example.com": true}, gotTo)
}

// TestGC320N01RulesReplaceSemantics 钉住 rules 整份替换与省略区分（B3）：
//   - 省略 rules 字段 → 既有规则保留（只改共用收件人不误删）；
//   - 显式给 rules → 整份替换：不在请求 id 集合里的既有规则被删除；
//   - delete_rule_ids 能删除非共用行（含迁移来源 upstream_ops）。
//   - 零收件人规则 → 400，不落库。
func TestGC320N01RulesReplaceSemantics(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	ch := f.seedChannel(t, "n01-replace", "N01 替换渠道")

	body := fmt.Sprintf(`{"rules":[
		{"name":"规则A","recipients":["a@example.com"],"mode":"all","events":["balance_low"],"enabled":true,"channel_ids":[%d]},
		{"name":"规则B","recipients":["b@example.com"],"mode":"all","events":["announcement"],"enabled":true,"channel_ids":[%d]}
	]}`, ch.ID, ch.ID)
	code, payload := f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", body)
	require.Equal(t, http.StatusOK, code, "seed two rules: %v", payload)

	var ruleAID, ruleBID int64
	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT id FROM upmon_email_rules WHERE name='规则A'`).Scan(&ruleAID))
	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT id FROM upmon_email_rules WHERE name='规则B'`).Scan(&ruleBID))

	// ① 只改共用收件人（省略 rules）→ 两条规则都还在。
	code, payload = f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email",
		`{"shared_recipients":["shared@example.com"]}`)
	require.Equal(t, http.StatusOK, code, "shared-only PUT: %v", payload)
	var count int
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM upmon_email_rules WHERE NOT (source='local' AND source_key='login_failed_shared')`).Scan(&count))
	require.Equal(t, 2, count, "omitting rules must keep both stored rules")

	// ② 显式 rules 只带 A → B 被删除（整份替换）。
	code, payload = f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email",
		fmt.Sprintf(`{"rules":[{"id":%d,"revision":1,"name":"规则A","mode":"all","events":["balance_low"],"enabled":true,"channel_ids":[%d]}]}`, ruleAID, ch.ID))
	require.Equal(t, http.StatusOK, code, "replace rules: %v", payload)
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM upmon_email_rules WHERE NOT (source='local' AND source_key='login_failed_shared')`).Scan(&count))
	require.Equal(t, 1, count, "rules not listed in the PUT body must be deleted")
	var gone int
	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_email_rules WHERE id=$1`, ruleBID).Scan(&gone))
	require.Zero(t, gone, "rule B must be gone after whole-set replace")

	// ③ 迁移来源 upstream_ops 行可被 delete_rule_ids 删除。
	imp, err := f.repo.CreateEmailRule(ctx, repository.UpmonEmailRuleInput{
		Name: "迁移规则", Recipients: []string{"imp@example.com"}, Mode: "all",
		Events: []string{"balance_low"}, Enabled: true, Source: "upstream_ops", SourceKey: "merged_email_subscriptions",
	})
	require.NoError(t, err)
	code, payload = f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email",
		fmt.Sprintf(`{"delete_rule_ids":[%d]}`, imp.ID))
	require.Equal(t, http.StatusOK, code, "delete imported rule: %v", payload)
	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_email_rules WHERE id=$1`, imp.ID).Scan(&gone))
	require.Zero(t, gone, "delete_rule_ids must remove imported rows too")

	// ④ 零收件人规则（显式 []）→ 400。
	code, payload = f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email",
		`{"rules":[{"name":"空收件人","recipients":[],"mode":"all","events":["balance_low"],"enabled":true}]}`)
	require.Equal(t, http.StatusBadRequest, code, "empty recipients must be rejected: %v", payload)
}

// TestGC320N01RevisionConflictReturns409 钉住过期 revision 返回 409（B4）。
func TestGC320N01RevisionConflictReturns409(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	ch := f.seedChannel(t, "n01-409", "N01 冲突渠道")

	code, payload := f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email",
		fmt.Sprintf(`{"rules":[{"name":"冲突规则","recipients":["c@example.com"],"mode":"all","events":["balance_low"],"enabled":true,"channel_ids":[%d]}]}`, ch.ID))
	require.Equal(t, http.StatusOK, code, "seed: %v", payload)
	var id, rev int64
	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT id, revision FROM upmon_email_rules WHERE name='冲突规则'`).Scan(&id, &rev))

	// 先正常改一次，让 revision 前进。
	code, payload = f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email",
		fmt.Sprintf(`{"rules":[{"id":%d,"revision":%d,"name":"冲突规则v2","mode":"all","events":["balance_low"],"enabled":true,"channel_ids":[%d]}]}`, id, rev, ch.ID))
	require.Equal(t, http.StatusOK, code, "first update: %v", payload)

	// 用旧 revision 再写 → 409（不是 500）。
	code, payload = f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email",
		fmt.Sprintf(`{"rules":[{"id":%d,"revision":%d,"name":"过期写","mode":"all","events":["balance_low"],"enabled":true,"channel_ids":[%d]}]}`, id, rev, ch.ID))
	require.Equal(t, http.StatusConflict, code, "stale revision must be 409, got %v", payload)
	require.EqualValues(t, http.StatusConflict, payload["code"])
	require.Contains(t, strings.ToLower(fmt.Sprint(payload["message"])), "revision conflict")

	var name string
	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT name FROM upmon_email_rules WHERE id=$1`, id).Scan(&name))
	require.Equal(t, "冲突规则v2", name, "stale write must not overwrite stored rule")
}

// TestGC320N04NoRecipientsIsVisibleAndBackfilled 钉住零收件人路径的未送达可见性（B5）：
//   - 没有任何收件人时事件照常落库并标 delivery_status=undelivered_no_recipients，
//     outbox 无行；管理员 HTTP GET 的 delivery_status 直接显示未送达计数与事件 id；
//   - 同一故障周期内补齐共用收件人后再来一次鉴权失败 → 补投 1 封（不算新事件、不重复），
//     GET 未送达读数回 0、pending=1；投递成功后 pending=0、state=ok；隔离 SMTP 实收 1 封；
//   - 再重复不增；恢复后再失败才开新周期。
func TestGC320N04NoRecipientsIsVisibleAndBackfilled(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)
	ch := f.seedChannel(t, "n04-no-rcpt", "N04 零收件人渠道")

	base := time.Date(2026, 12, 24, 22, 0, 0, 0, time.UTC)
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", base),
	})
	require.NoError(t, err, "monitoring must keep working with zero recipients")
	require.Equal(t, 1, summary.EventsCreated)
	require.Zero(t, summary.MailsEnqueued)
	require.Equal(t, 1, summary.Undelivered, "undelivered must be visible in the cycle summary")

	var eventID int64
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT id FROM upmon_events WHERE channel_id=$1 AND event_type='login_failed' AND dedup_key='login_failed:cycle:0'`,
		ch.ID).Scan(&eventID))
	var statusRaw string
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT payload->>'delivery_status' FROM upmon_events WHERE id=$1`, eventID).Scan(&statusRaw))
	require.Equal(t, "undelivered_no_recipients", statusRaw)
	outbox, err := f.store.ListNotifyMail(ctx, "")
	require.NoError(t, err)
	require.Empty(t, outbox, "no outbox rows without recipients")
	require.Zero(t, f.smtp.Len())

	// 管理员 HTTP 回读：零收件人必须直接在设置响应里可见（N04「没有地址时显示未送达」）。
	code, payload := f.do(http.MethodGet, "/api/v1/admin/settings/upstream-monitor-email", "")
	require.Equal(t, http.StatusOK, code, "%v", payload)
	st := gc320DeliveryStatus(t, payload)
	require.Equal(t, "undelivered_no_recipients", st["state"])
	require.EqualValues(t, 1, st["undelivered"], "GET must expose undelivered-no-recipient count")
	ids, _ := st["undelivered_event_ids"].([]any)
	require.Len(t, ids, 1)
	require.EqualValues(t, eventID, ids[0], "GET must point at the undelivered event id")
	require.EqualValues(t, 0, st["pending"])
	require.EqualValues(t, 0, st["dead"])
	require.Equal(t, "", st["last_error"])

	// 补齐共用收件人（同故障周期）。PUT 响应与 GET 同一视图，同步带 delivery_status：
	// 此刻还没到下一次刷新，事件仍处于未送达，PUT 回读也应显示 undelivered=1。
	putBody, _ := json.Marshal(map[string]any{"shared_recipients": []string{"late@example.com"}})
	code, payload = f.do(http.MethodPut, "/api/v1/admin/settings/upstream-monitor-email", string(putBody))
	require.Equal(t, http.StatusOK, code, "%v", payload)
	st = gc320DeliveryStatus(t, payload)
	require.EqualValues(t, 1, st["undelivered"], "PUT response must carry the same delivery_status as GET")
	require.Equal(t, "undelivered_no_recipients", st["state"])
	require.Contains(t, string(mustJSON(t, payload)), "l***e@example.com", "PUT response recipients stay masked")
	require.NotContains(t, string(mustJSON(t, payload)), "late@example.com")

	// 再来一次失败 → 补投，不新增事件。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", base.Add(5*time.Minute)),
	})
	require.NoError(t, err)
	require.Zero(t, summary.EventsCreated, "same cycle must not create a new event")
	require.Equal(t, 1, summary.MailsBackfilled, "same-cycle backfill after recipients are added")
	require.Equal(t, 1, summary.MailsEnqueued)

	// 补齐后 HTTP 回读：未送达计数回 0、事件 id 清空；补的投递行尚未发出 → pending=1。
	code, payload = f.do(http.MethodGet, "/api/v1/admin/settings/upstream-monitor-email", "")
	require.Equal(t, http.StatusOK, code, "%v", payload)
	st = gc320DeliveryStatus(t, payload)
	require.EqualValues(t, 0, st["undelivered"], "GET undelivered count must drop after same-cycle backfill")
	require.Empty(t, st["undelivered_event_ids"])
	require.EqualValues(t, 1, st["pending"], "backfilled row is pending until delivered")
	require.Equal(t, "pending", st["state"])
	raw, _ := json.Marshal(payload)
	require.NotContains(t, string(raw), "late@example.com", "GET must never echo plaintext recipients")
	require.Contains(t, string(raw), "l***e@example.com")

	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, delivery.Sent)
	require.Len(t, f.smtp.Mails(), 1)
	require.Equal(t, []string{"late@example.com"}, f.smtp.Mails()[0].To)

	// 投递成功后 HTTP 回读：pending=0、last_error 空、state=ok。
	code, payload = f.do(http.MethodGet, "/api/v1/admin/settings/upstream-monitor-email", "")
	require.Equal(t, http.StatusOK, code, "%v", payload)
	st = gc320DeliveryStatus(t, payload)
	require.EqualValues(t, 0, st["pending"], "delivered row leaves pending")
	require.EqualValues(t, 1, st["sent"])
	require.Equal(t, "", st["last_error"])
	require.Equal(t, "ok", st["state"])

	// 同周期再重复 → 不再补投。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", base.Add(9*time.Minute)),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.Deduped)
	require.Zero(t, summary.MailsEnqueued)

	// 恢复后再失败 → 新周期正常发一封。
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{gc320HealthyResult(uint(ch.ID), base.Add(12*time.Minute))})
	require.NoError(t, err)
	require.Equal(t, 1, summary.Recovered)
	summary, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrSessionInvalid, "session expired", base.Add(15*time.Minute)),
	})
	require.NoError(t, err)
	require.Equal(t, 1, summary.EventsCreated)
	require.Equal(t, 1, summary.MailsEnqueued)
	delivery, err = f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, delivery.Sent)
	require.Len(t, f.smtp.Mails(), 2)
}

// TestGC320N03RestartDoesNotReplayOldFailures 钉住 xiao 首条评论的要求：
//   - 历史 notification_logs / 旧 Telegram 目标 / settings 里的 account_quota_notify_emails
//     都不是待发邮件队列，也不会被当成邮箱收件人；
//   - 同一隔离库"重启"（新建 fixture、新 store、新 SMTP 捕获器）后旧失败事件不重放，
//     只有恢复后再失败才发新一封。
func TestGC320N03RestartDoesNotReplayOldFailures(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)
	ch := f.seedChannel(t, "n03-restart", "N03 重启渠道")
	f.seedSharedRecipients(t, []string{"restart@example.com"})

	base := time.Date(2026, 12, 24, 23, 0, 0, 0, time.UTC)
	_, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", base),
	})
	require.NoError(t, err)
	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, delivery.Sent)
	require.Len(t, f.smtp.Mails(), 1)
	require.Equal(t, []string{"restart@example.com"}, f.smtp.Mails()[0].To)

	// "重启"：同一隔离库上新建整套服务 + 新捕获 SMTP。旧 outbox 行已 sent，
	// 新进程 DeliverDue 不得补发；旧 failure 周期再报同周期失败也不得重发。
	restarted := newGC320UpMailFixture(t)
	restarted.notify.RetryBackoff = time.Millisecond
	delivery, err = restarted.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Zero(t, delivery.Claimed, "already delivered rows must not be replayed after restart")
	require.Zero(t, restarted.smtp.Len())

	summary, err := restarted.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{
		gc320LoginFailedResult(uint(ch.ID), service.UpMonErrLoginFailed, "invalid credentials", base.Add(3*time.Minute)),
	})
	require.NoError(t, err)
	require.Zero(t, summary.EventsCreated, "old failure cycle must not reopen on restart")
	require.Zero(t, summary.MailsEnqueued)

	// 历史 account_quota_notify_emails / TG 目标不被当成收件人。
	var outboxRecipients string
	rows, err := f.db.QueryContext(ctx, `SELECT string_agg(DISTINCT recipient, ',') FROM upmon_mail_outbox`)
	require.NoError(t, err)
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&outboxRecipients))
	rows.Close()
	require.Equal(t, "restart@example.com", outboxRecipients,
		"only the configured shared mailbox may receive mail; legacy notify targets stay out")
}

// Both the history view and the notification hook consume one observation.
// An unchanged follow-up or a retry must not create another mail or event.
func TestGC320IXRateEmail(t *testing.T) {
	f := newGC320UpMailFixture(t)
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)
	ch := f.seedChannel(t, "ix-rate", "IX rate")
	f.seedGroup(t, ch.ID, "rid:72", "standard")
	f.seedRule(t, map[string]any{
		"name": "Price changes", "recipients": []string{"rate@example.invalid"},
		"mode": "groups", "groups": []string{"rid:72"}, "events": []string{"rate_changed"},
		"enabled": true, "channel_ids": []int64{ch.ID},
	})
	store := repository.NewUpMonRefreshStore(f.repo, nil, nil)
	lease := repository.NewUpMonRepoLease(f.repo)
	for i, rate := range []float64{0.25, 0.75, 0.75} {
		owner := fmt.Sprintf("ix-rate-%d", i)
		gen, ok, err := f.repo.AcquireRefreshLease(ctx, ch.ID, owner, time.Minute)
		require.NoError(t, err)
		require.True(t, ok)
		result := &service.UpMonRefreshResult{ChannelID: uint(ch.ID), LeaseOwner: owner, Generation: gen, AttemptedAt: time.Now().UTC(),
			Rates: &service.UpMonGroupRatesResult{Groups: []service.UpMonGroupRate{{RemoteGroupID: 72, Name: "standard", BaseRate: &rate, EffectiveRate: &rate}}},
		}
		result.Applied, result.StoredGeneration, err = store.PersistRefresh(ctx, result, gen)
		require.NoError(t, err)
		require.True(t, result.Applied)
		require.NoError(t, lease.Release(ctx, uint(ch.ID), owner))
		for retry := 0; retry < 2; retry++ {
			_, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{result})
			require.NoError(t, err)
		}
	}
	events, err := f.repo.ListEventsByChannel(ctx, ch.ID, 10)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, "rate_changed", events[0].EventType)
	require.Contains(t, events[0].DedupKey, "rid:72:revision:")
	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, delivery.Sent)
	require.Len(t, f.smtp.Mails(), 1)
	body := gc320DecodeBody(f.smtp.Mails()[0].Raw)
	require.Contains(t, gc320DecodeSubject(f.smtp.Mails()[0].Subject), "分组倍率变化")
	require.Contains(t, body, "分组 standard 倍率由 0.25 变为 0.75")
	require.Equal(t, []string{"rate@example.invalid"}, f.smtp.Mails()[0].To)
	t.Log("0.25 -> 0.75 -> 0.75, one history event and one isolated SMTP delivery")
}

func TestGC320P04ReplaceConcurrentAddition(t *testing.T) {
	f := newGC320UpMailFixture(t)
	f.resetNotifyState(t)
	const path = "/api/v1/admin/settings/upstream-monitor-email"
	ch := f.seedChannel(t, "p04-cas", "CAS")
	code, body := f.do(http.MethodGet, path, "")
	require.Equal(t, http.StatusOK, code)
	original, _ := body["data"].(map[string]any)["collection_version"].(string)
	code, body = f.do(http.MethodPut, path, fmt.Sprintf(`{"collection_version":%q,"rules":[{"name":"new","recipients":["new@example.invalid"],"mode":"all","events":["balance_low"],"enabled":true,"channel_ids":[%d]}]}`, original, ch.ID))
	require.Equal(t, http.StatusOK, code)
	added := body["data"].(map[string]any)
	code, _ = f.do(http.MethodPut, path, fmt.Sprintf(`{"collection_version":%q,"rules":[]}`, original))
	require.Equal(t, http.StatusConflict, code, "stale replacement would remove a concurrent addition")
	require.NotEmpty(t, original)
	require.NotEqual(t, original, added["collection_version"])
	code, body = f.do(http.MethodGet, path, "")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, body["data"].(map[string]any)["rules"], 1)
	code, body = f.do(http.MethodPut, path, fmt.Sprintf(`{"collection_version":%q,"rules":[]}`, added["collection_version"]))
	require.Equal(t, http.StatusOK, code)
	require.Empty(t, body["data"].(map[string]any)["rules"])
}
