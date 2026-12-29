//go:build integration

package admin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestGC320N05AnnouncementDetailsFromUpstream(t *testing.T) {
	for _, kind := range []service.UpMonChannelType{service.UpMonTypeNewAPI, service.UpMonTypeSub2API} {
		t.Run(string(kind), func(t *testing.T) {
			f := newGC320UpMailFixture(t)
			defer f.db.Close()
			ctx := context.Background()
			f.resetNotifyState(t)
			f.seedGlobalSettings(t)
			f.usePlaintextSMTP(t)
			publishedAt := "2026-12-23T15:30:00Z"
			updatedAt := "2026-12-23T16:05:00Z"
			title := "周末维护 <b>更新</b>"
			content := "<p>维护第一段 &amp; 公告说明</p><ul><li>停止写入</li><li>恢复查询</li></ul>" +
				"<img src='https://tracking.example.invalid/pixel' onerror='runTracking()'>" +
				"<script>hiddenScript()</script><style>hiddenStyle</style>\n\n" +
				"## 调整计划\n- **周六凌晨**\n- [阅读摘要](https://tracking.example.invalid/path?token=private-link)\n\n" +
				"1. 测试任务\n2. 恢复线上\n\n" +
				"联系 hidden&#64;example.invalid，password = 'private-password'。\n" +
				"会话：known<span>session</span>value。\n\n" + strings.Repeat("长文内容", 4_000) + "不应到达的末尾"
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var response any
				switch r.URL.Path {
				case "/api/user/self":
					response = map[string]any{"success": true, "data": map[string]any{"id": 7, "quota": 200000}}
				case "/api/v1/auth/me":
					response = map[string]any{"code": 0, "data": map[string]any{"id": 7, "balance": 100}}
				case "/api/status":
					response = map[string]any{"success": true, "data": map[string]any{
						"announcements": []map[string]any{{"id": 71, "title": title, "content": content, "publishDate": publishedAt, "updated_at": updatedAt}},
					}}
				case "/api/notice":
					response = map[string]any{"success": true, "data": "通知板首行\n第二行"}
				case "/api/v1/announcements":
					response = map[string]any{"code": 0, "data": []map[string]any{
						{"id": 72, "title": title, "content": content, "starts_at": publishedAt, "updated_at": updatedAt},
					}}
				default:
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(response)
			}))
			defer upstream.Close()
			ch, err := f.repo.CreateChannel(ctx, repository.UpmonChannelInput{
				StableKey: "announcement-body", Name: "上游渠道", Type: string(kind),
				SiteURL: upstream.URL, Username: "7", MonitorEnabled: true,
			})
			require.NoError(t, err)
			f.seedRule(t, map[string]any{
				"name": "公告收件人", "recipients": []string{"reader@example.invalid"},
				"mode": "all", "events": []string{service.UpMonNotifyEventAnnouncement}, "enabled": true,
				"channel_ids": []int64{ch.ID},
			})
			encryptor, err := repository.NewAESEncryptor(&config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("12", 32)}})
			require.NoError(t, err)
			_, err = repository.NewUpMonAdminOpsAdapter(f.repo, encryptor).StoreCredential(ctx, ch.ID, "token", "knownsessionvalue")
			require.NoError(t, err)
			want := 1
			if kind == service.UpMonTypeNewAPI {
				want = 2
			}
			var summary service.UpMonNotifyCycleSummary
			refresh := &service.UpMonRefreshService{
				Store: repository.NewUpMonRefreshStore(f.repo, nil, encryptor), Lease: repository.NewUpMonRepoLease(f.repo),
				Results: service.NewUpMonRefreshResultsHook(service.UpMonRefreshResultsSinkFunc(func(ctx context.Context, results []*service.UpMonRefreshResult) error {
					var err error
					summary, err = f.notify.OnRefreshResults(ctx, results)
					return err
				})),
			}
			for _, expected := range []int{want, 0} {
				result, attempted, err := refresh.RefreshChannel(ctx, uint(ch.ID))
				require.NoError(t, err)
				require.True(t, attempted)
				require.True(t, result.Applied)
				require.Len(t, result.Announcements, want)
				require.Nil(t, result.Session, "token mode does not expose a polling session on refresh results")
				require.Equal(t, expected, summary.MailsEnqueued)
			}
			outbox, err := f.store.ListNotifyMail(ctx, "pending")
			require.NoError(t, err)
			require.Len(t, outbox, want)
			storedBody, _ := outbox[0].TemplateVars["announcement_body"].(string)
			require.Contains(t, storedBody, "维护第一段")
			for _, private := range []string{"hidden@example.invalid", "private-password", "knownsessionvalue", "tracking.example.invalid"} {
				require.NotContains(t, storedBody, private)
			}

			f.notify.Mailer = &gc320FlakyMailer{inner: f.email, failTo: map[string]int{"reader@example.invalid": want}}
			f.notify.RetryBackoff = time.Millisecond
			delivery, err := f.notify.DeliverDue(ctx)
			require.NoError(t, err)
			require.Equal(t, want, delivery.Failed)
			require.Zero(t, f.smtp.Len())
			require.Eventually(t, func() bool {
				_, err := f.notify.DeliverDue(ctx)
				return err == nil && f.smtp.Len() == want
			}, time.Second, 5*time.Millisecond)

			bySubject := map[string]string{}
			for _, m := range f.smtp.Mails() {
				bySubject[gc320DecodeSubject(m.Subject)] = gc320DecodeBody(m.Raw)
			}
			body := bySubject[ch.Name+" 上游新公告｜周末维护 更新"]
			require.True(t, utf8.ValidString(body))
			for _, visible := range []string{"公告标题", "发布时间</td><td>2026-12-23 23:30:00 (UTC+8)", "更新时间</td><td>2026-12-24 00:05:00 (UTC+8)",
				"<p>维护第一段 &amp; 公告说明</p>", "<ul><li>停止写入</li><li>恢复查询</li></ul>", "调整计划", "<ul><li>周六凌晨</li><li>阅读摘要</li></ul>", "公告正文较长，邮件仅展示前 12,000 字"} {
				require.Contains(t, body, visible)
			}
			require.Contains(t, body, "<ol start=\"1\"><li>测试任务</li><li>恢复线上</li></ol>")
			for _, hidden := range []string{"hidden@example.invalid", "private-password", "knownsessionvalue", "tracking.example.invalid", "private-link", "hiddenScript", "hiddenStyle", "<img", "onerror", "请在上游监控查看", "不应到达的末尾"} {
				require.NotContains(t, body, hidden)
			}
			if want == 2 {
				notice := bySubject[ch.Name+" 上游新公告｜公告"]
				require.Contains(t, notice, "通知板首行<br>")
				require.Contains(t, notice, "第二行")
				require.NotContains(t, notice, "发布时间")
			}
		})
	}
}

func TestGC320N05PendingLegacyAnnouncementAndRecoveryDetails(t *testing.T) {
	f := newGC320UpMailFixture(t)
	defer f.db.Close()
	ctx := context.Background()
	f.resetNotifyState(t)
	f.seedGlobalSettings(t)
	f.usePlaintextSMTP(t)
	ch := f.seedChannel(t, "old-announcement-body", "历史渠道")
	at := time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC)
	cases := []struct {
		event, suffix, summary string
		payload                map[string]any
	}{
		{event: service.UpMonNotifyEventAnnouncement, suffix: "legacy-content", summary: "旧公告标题", payload: map[string]any{
			"content": "历史库中的未筛选原文", "published_at": at.Format(time.RFC3339),
		}},
		{event: service.UpMonNotifyEventAnnouncement, suffix: "legacy-no-content", summary: "旧标题记录", payload: map[string]any{
			"reason":  "上游发布了新公告，请在上游监控查看。",
			"content": "历史原文存在，但没有重新观测到公告。",
		}},
		{event: service.UpMonNotifyEventLoginRecovered, suffix: "legacy-recovery", summary: "鉴权恢复"},
	}
	for _, c := range cases {
		id, created, _, err := f.store.EnqueueNotifyEvent(ctx, service.UpMonNotifyEvent{
			ChannelID: ch.ID, DedupKey: c.event + ":" + c.suffix, EventType: c.event, OccurredAt: at, Summary: c.summary, Payload: c.payload,
		}, []service.UpMonNotifyMailDraft{{Recipient: "reader@example.invalid", TemplateVars: map[string]any{
			"channel_name": ch.Name, "occurred_at": "2026-12-25 22:30:00", "console_url": "javascript:invalid()",
		}}})
		require.NoError(t, err)
		require.True(t, created)
		require.Positive(t, id)
	}
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{{
		ChannelID: uint(ch.ID), AttemptedAt: at.Add(time.Hour), Applied: true,
		Session: &service.UpMonSession{AccessToken: "legacy-private"},
		Announcements: []service.UpMonAnnouncement{{
			SourceKey: "legacy-content", Title: "旧公告标题 &lt;V2&gt;", PublishedAt: &at,
			Content: "旧公告原文\n- 分条一\n- 分条二\n回显 legacy-\u200bprivate",
		}},
	}})
	require.NoError(t, err)
	require.Zero(t, summary.MailsEnqueued, "backfill preserves the existing pending mail")
	delivery, err := f.notify.DeliverDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, delivery.Sent)
	mails := f.smtp.Mails()
	require.Len(t, mails, 3)
	// ClaimDueMail selects a batch, but UPDATE RETURNING does not order its rows.
	bySubject := make(map[string]string, len(mails))
	for _, mail := range mails {
		bySubject[gc320DecodeSubject(mail.Subject)] = gc320DecodeBody(mail.Raw)
	}
	require.Len(t, bySubject, 3)
	legacy := bySubject[ch.Name+" 上游新公告｜旧公告标题 <V2>"]
	require.Contains(t, legacy, "旧公告标题 &lt;V2&gt;")
	require.Contains(t, legacy, "旧公告原文")
	require.Contains(t, legacy, "<li>分条一</li><li>分条二</li>")
	require.Contains(t, legacy, "发布时间</td><td>2026-12-25 22:30:00 (UTC+8)")
	require.Contains(t, legacy, "检测时间</td><td>2026-12-25 22:30:00")
	require.NotContains(t, legacy, "legacy-private")
	require.NotContains(t, legacy, "legacy-\u200bprivate")
	require.NotContains(t, legacy, "历史库中的未筛选原文")
	missing := bySubject[ch.Name+" 上游新公告"]
	require.Contains(t, missing, "这条历史通知未保存公告正文")
	require.NotContains(t, missing, "请在上游监控查看")
	require.NotContains(t, missing, "历史原文存在，但没有重新观测到公告")
	require.NotContains(t, missing, "javascript:")
	recovery := bySubject[ch.Name+" 上游账号登录已恢复"]
	require.Contains(t, recovery, "恢复时间</td><td>2026-12-25 22:30:00")
	require.Contains(t, recovery, "本次刷新已通过上游账号鉴权")
}

func TestGC320N04ObservedAnnouncementsWithoutRecipientsAppearInDeliveryStatus(t *testing.T) {
	f := newGC320UpMailFixture(t)
	defer f.db.Close()
	ctx := context.Background()
	f.resetNotifyState(t)
	ch := f.seedChannel(t, "n04-observed-announce", "Observed announcements")
	owner := "observed-announce"
	generation, acquired, err := f.repo.AcquireRefreshLease(ctx, ch.ID, owner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	at := time.Now().UTC()
	result := &service.UpMonRefreshResult{ChannelID: uint(ch.ID), LeaseOwner: owner, Generation: generation, AttemptedAt: at}
	for i := range 21 {
		result.Announcements = append(result.Announcements, service.UpMonAnnouncement{
			SourceKey: fmt.Sprint(i), Title: "Maintenance", Content: "Service is under maintenance.",
		})
	}
	store := repository.NewUpMonRefreshStore(f.repo, nil, nil)
	result.Applied, result.StoredGeneration, err = store.PersistRefresh(ctx, result, generation)
	require.NoError(t, err)
	require.True(t, result.Applied)
	_, err = f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{result})
	require.NoError(t, err)
	view, err := f.notify.ReadRules(ctx)
	require.NoError(t, err)
	require.Equal(t, 21, view.DeliveryStatus.Undelivered)
	require.Len(t, view.DeliveryStatus.UndeliveredEventIDs, 20)
	require.Equal(t, "undelivered_no_recipients", view.DeliveryStatus.State)

	f.seedRule(t, map[string]any{
		"name": "Announcements", "recipients": []string{"reader@example.invalid"},
		"mode": "all", "events": []string{"announcement"}, "enabled": true, "channel_ids": []int64{ch.ID},
	})
	summary, err := f.notify.OnRefreshResults(ctx, []*service.UpMonRefreshResult{result})
	require.NoError(t, err)
	require.Equal(t, 21, summary.MailsBackfilled)
	view, err = f.notify.ReadRules(ctx)
	require.NoError(t, err)
	require.Zero(t, view.DeliveryStatus.Undelivered)
	require.Empty(t, view.DeliveryStatus.UndeliveredEventIDs)
	require.Equal(t, 21, view.DeliveryStatus.Pending)
}
