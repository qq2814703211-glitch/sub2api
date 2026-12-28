package repository

// N 段（lane up-mail）持久化适配器：把 935 已建好的 upmon_events /
// upmon_mail_outbox / upmon_email_rules 包装成 service 侧 UpMonNotifyStore，
// 让规则判定与邮件编排留在 service，绝不复制第二套箱子或第二份 SMTP。
//
// 事件与待投递行在同一事务里写：事件提交成功才可能有邮件行，
// 事务回滚时两者一起消失，避免"有事件无邮件"或"有邮件无事件"。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// UpstreamMonitorNotifyStore 是 service.UpMonNotifyStore 的 PostgreSQL 实现。
type UpstreamMonitorNotifyStore struct {
	repo *UpstreamMonitorRepository
}

func NewUpstreamMonitorNotifyStore(repo *UpstreamMonitorRepository) *UpstreamMonitorNotifyStore {
	return &UpstreamMonitorNotifyStore{repo: repo}
}

func (s *UpstreamMonitorNotifyStore) db() upmonDBTX {
	if s == nil || s.repo == nil {
		return nil
	}
	return s.repo.db
}

// UpMonSharedLoginFailedRuleSource 标记"登录失败共用收件人"那条本地规则，
// 便于 GET/PUT 单份目标邮箱时精确定位，而不去改动全局设置或其他规则。
const (
	UpMonSharedLoginFailedRuleSource    = "local"
	UpMonSharedLoginFailedRuleSourceKey = "login_failed_shared"
	UpMonSharedLoginFailedRuleName      = "上游监控登录失败共用收件人"
)

func toServiceRule(e UpmonEmailRule) service.UpMonNotifyRule {
	thresholds := json.RawMessage(e.Thresholds)
	if len(thresholds) == 0 {
		thresholds = json.RawMessage("{}")
	}
	return service.UpMonNotifyRule{
		ID:         e.ID,
		Name:       e.Name,
		Recipients: append([]string{}, e.Recipients...),
		Mode:       e.Mode,
		Groups:     append([]string{}, e.Groups...),
		Events:     append([]string{}, e.Events...),
		Thresholds: thresholds,
		Enabled:    e.Enabled,
		ChannelIDs: append([]int64{}, e.ChannelIDs...),
		Source:     e.Source,
		SourceKey:  e.SourceKey,
		Revision:   e.Revision,
	}
}

func (s *UpstreamMonitorNotifyStore) ListNotifyRules(ctx context.Context) ([]service.UpMonNotifyRule, error) {
	if s.db() == nil {
		return nil, errors.New("upmon: notify store is not configured")
	}
	rules, err := s.repo.ListEmailRules(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]service.UpMonNotifyRule, 0, len(rules))
	for _, r := range rules {
		out = append(out, toServiceRule(r))
	}
	return out, nil
}

// UpsertNotifyRules 在单事务里写"共用收件人规则"和其余订阅规则，并可按 id 删除。
// 只动 upmon_email_rules，绝不触碰 settings 表里的全局 SMTP 配置。
//
// ReplaceRules replaces every editable rule, retaining the shared recipients row.
func (s *UpstreamMonitorNotifyStore) UpsertNotifyRules(ctx context.Context, in service.UpMonNotifyRulesWrite) ([]service.UpMonNotifyRule, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("upmon: notify store is not configured")
	}
	tx, err := upmonBeginTx(ctx, db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	txRepo := s.repo.withDB(tx)
	// Row locks alone miss concurrent inserts and an empty rule set. Serialize
	// this small configuration table with imports and legacy writers too.
	if _, err := tx.ExecContext(ctx, "LOCK TABLE upmon_email_rules IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	if in.CollectionVersion != "" {
		current, err := NewUpstreamMonitorNotifyStore(txRepo).ListNotifyRules(ctx)
		if err != nil {
			return nil, err
		}
		if service.UpMonRuleCollectionVersion(current) != in.CollectionVersion {
			return nil, service.ErrUpMonNotifyRevisionConflict
		}
	}

	if in.SharedRecipients != nil {
		// 单份共用收件人只有一行：存在则更新（含禁用），不存在且非空才新建。
		var existingID int64
		var existingRev int64
		err := tx.QueryRowContext(ctx, `SELECT id, revision FROM upmon_email_rules
			WHERE source=$1 AND source_key=$2 ORDER BY id ASC LIMIT 1`,
			UpMonSharedLoginFailedRuleSource, UpMonSharedLoginFailedRuleSourceKey).Scan(&existingID, &existingRev)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if len(*in.SharedRecipients) > 0 {
				thresholds := json.RawMessage("{}")
				if _, err := txRepo.CreateEmailRule(ctx, UpmonEmailRuleInput{
					Name:       UpMonSharedLoginFailedRuleName,
					Recipients: append([]string{}, *in.SharedRecipients...),
					Mode:       "all",
					Events:     []string{service.UpMonNotifyEventLoginFailed},
					Thresholds: thresholds,
					Enabled:    true,
					Source:     UpMonSharedLoginFailedRuleSource,
					SourceKey:  UpMonSharedLoginFailedRuleSourceKey,
				}); err != nil {
					return nil, err
				}
			}
		case err != nil:
			return nil, err
		default:
			recipients := append([]string{}, *in.SharedRecipients...)
			enabled := len(recipients) > 0
			name := UpMonSharedLoginFailedRuleName
			mode := "all"
			events := []string{service.UpMonNotifyEventLoginFailed}
			var thresholds any = json.RawMessage("{}")
			if _, err := txRepo.UpdateEmailRule(ctx, existingID, existingRev, UpmonEmailRulePatch{
				Name:       &name,
				Recipients: &recipients,
				Mode:       &mode,
				Events:     &events,
				Thresholds: &thresholds,
				Enabled:    &enabled,
			}); err != nil {
				return nil, err
			}
		}
	}

	for _, id := range in.DeleteRuleIDs {
		// 共用收件人行只能通过 shared_recipients 清空，不能按 id 删；
		// 其余规则（含迁移来源 upstream_ops / glorycode_existing）都可按 id 删除。
		if _, err := tx.ExecContext(ctx, `DELETE FROM upmon_email_rules
			WHERE id=$1 AND NOT (source=$2 AND source_key=$3)`,
			id, UpMonSharedLoginFailedRuleSource, UpMonSharedLoginFailedRuleSourceKey); err != nil {
			return nil, err
		}
	}

	// 整份替换：请求里没有的既有规则删除（只保留共用收件人行）。
	// 所有会出现在 GET rules 里的行（任何 source）都受同一语义管理：
	// 请求里没带它就会被删，避免"删了但库里还在"的静默偏差。
	if in.ReplaceRules {
		keep := make([]int64, 0, len(in.Rules))
		for _, w := range in.Rules {
			if w.ID > 0 {
				keep = append(keep, w.ID)
			}
		}
		if len(keep) == 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM upmon_email_rules
				WHERE NOT (source=$1 AND source_key=$2)`,
				UpMonSharedLoginFailedRuleSource, UpMonSharedLoginFailedRuleSourceKey); err != nil {
				return nil, err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM upmon_email_rules
				WHERE NOT (source=$1 AND source_key=$2) AND NOT (id = ANY($3))`,
				UpMonSharedLoginFailedRuleSource, UpMonSharedLoginFailedRuleSourceKey, pq.Array(keep)); err != nil {
				return nil, err
			}
		}
	}

	for _, w := range in.Rules {
		if strings.TrimSpace(w.Name) == "" {
			return nil, errors.New("upmon: email rule name is required")
		}
		mode := strings.TrimSpace(w.Mode)
		if mode == "" {
			mode = "all"
		}
		in2 := UpmonEmailRuleInput{
			Name:       strings.TrimSpace(w.Name),
			Recipients: append([]string{}, w.Recipients...),
			Mode:       mode,
			Groups:     append([]string{}, w.Groups...),
			Events:     append([]string{}, w.Events...),
			Thresholds: w.Thresholds,
			Enabled:    w.Enabled,
			ChannelIDs: append([]int64{}, w.ChannelIDs...),
		}
		if w.ID > 0 {
			if _, err := txRepo.UpdateEmailRule(ctx, w.ID, w.Revision, UpmonEmailRulePatch{
				Name:       &in2.Name,
				Recipients: &in2.Recipients,
				Mode:       &in2.Mode,
				Groups:     &in2.Groups,
				Events:     &in2.Events,
				Thresholds: &in2.Thresholds,
				Enabled:    &in2.Enabled,
				ChannelIDs: &in2.ChannelIDs,
			}); err != nil {
				// 仓储层的版本冲突哨兵翻译成 service 侧哨兵，让 handler 能映射 409。
				if errors.Is(err, ErrUpmonRevisionConflict) {
					return nil, fmt.Errorf("%w: %v", service.ErrUpMonNotifyRevisionConflict, err)
				}
				return nil, err
			}
			continue
		}
		in2.Source = "local"
		if _, err := txRepo.CreateEmailRule(ctx, in2); err != nil {
			if errors.Is(err, ErrUpmonRevisionConflict) {
				return nil, fmt.Errorf("%w: %v", service.ErrUpMonNotifyRevisionConflict, err)
			}
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.ListNotifyRules(ctx)
}

func (s *UpstreamMonitorNotifyStore) GetNotifyChannel(ctx context.Context, channelID int64) (*service.UpMonNotifyChannel, error) {
	if s.db() == nil {
		return nil, errors.New("upmon: notify store is not configured")
	}
	var c service.UpMonNotifyChannel
	var threshold sql.NullString
	var subEnabled, ignoreAnn sql.NullBool
	err := s.db().QueryRowContext(ctx, `SELECT id, name, display_name, type, site_url, username, balance_threshold::text,
		subscription_enabled, ignore_announcements, only_created_key_groups_enabled
		FROM upmon_channels WHERE id=$1`, channelID).Scan(
		&c.ID, &c.Name, &c.DisplayName, &c.Type, &c.SiteURL, &c.Username, &threshold, &subEnabled, &ignoreAnn, &c.OnlyCreatedKeyGroups)
	c.SubscriptionEnabled = subEnabled.Valid && subEnabled.Bool
	c.IgnoreAnnouncements = ignoreAnn.Valid && ignoreAnn.Bool
	if threshold.Valid {
		// NULL 阈值表示"未设阈值"，绝不当成 0 触发告警。
		c.BalanceThresholdText = threshold.String
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrUpMonNotifyNotFound
		}
		return nil, err
	}
	return &c, nil
}

func (s *UpstreamMonitorNotifyStore) ListNotifyGroups(ctx context.Context, channelID int64) ([]service.UpMonNotifyGroup, error) {
	if s.db() == nil {
		return nil, errors.New("upmon: notify store is not configured")
	}
	rows, err := s.db().QueryContext(ctx, `SELECT id, stable_key, name, status, effective_base_ratio::text
		FROM upmon_groups WHERE channel_id=$1 ORDER BY id ASC`, channelID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []service.UpMonNotifyGroup{}
	for rows.Next() {
		var g service.UpMonNotifyGroup
		var ratio sql.NullString
		if err := rows.Scan(&g.ID, &g.StableKey, &g.Name, &g.Status, &ratio); err != nil {
			return nil, err
		}
		if ratio.Valid {
			g.EffectiveBaseRatioText = ratio.String
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ListAllGroupNames 返回任意渠道下的组名（"全部渠道"规则做组归属校验时用）。
func (s *UpstreamMonitorNotifyStore) ListAllGroupNames(ctx context.Context) ([]service.UpMonNotifyGroup, error) {
	if s.db() == nil {
		return nil, errors.New("upmon: notify store is not configured")
	}
	rows, err := s.db().QueryContext(ctx, `SELECT id, channel_id, stable_key, name, status, effective_base_ratio::text
		FROM upmon_groups ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []service.UpMonNotifyGroup{}
	for rows.Next() {
		var g service.UpMonNotifyGroup
		var ratio sql.NullString
		if err := rows.Scan(&g.ID, &g.ChannelID, &g.StableKey, &g.Name, &g.Status, &ratio); err != nil {
			return nil, err
		}
		if ratio.Valid {
			g.EffectiveBaseRatioText = ratio.String
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *UpstreamMonitorNotifyStore) CountNotifyEvents(ctx context.Context, channelID int64, eventType string) (int64, error) {
	if s.db() == nil {
		return 0, errors.New("upmon: notify store is not configured")
	}
	var n int64
	err := s.db().QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_events WHERE channel_id=$1 AND event_type=$2`,
		channelID, eventType).Scan(&n)
	return n, err
}

// NotifyEventExists 返回 (channel_id, dedup_key) 事件是否已存在。
func (s *UpstreamMonitorNotifyStore) NotifyEventExists(ctx context.Context, channelID int64, dedupKey string) (bool, error) {
	if s.db() == nil {
		return false, errors.New("upmon: notify store is not configured")
	}
	var id int64
	err := s.db().QueryRowContext(ctx, `SELECT id FROM upmon_events WHERE channel_id=$1 AND dedup_key=$2`,
		channelID, dedupKey).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// CountUndeliveredNotifyEvents 统计「已落库但没有任何投递行」的通知事件数。
//
// 这是 N04「没有地址时显示未送达」的可查询出口：没有收件人时事件照常落库
// （payload.delivery_status=undelivered_no_recipients），outbox 里没有行，
// 界面靠这个计数与事件 payload 显示未送达，而不是把事件静默吞掉。
func (s *UpstreamMonitorNotifyStore) CountUndeliveredNotifyEvents(ctx context.Context) (int, error) {
	if s.db() == nil {
		return 0, errors.New("upmon: notify store is not configured")
	}
	var n int
	err := s.db().QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_events e
		WHERE e.source='upmon_notify'
		  AND e.payload->>'delivery_status'='undelivered_no_recipients'
		  AND NOT EXISTS (SELECT 1 FROM upmon_mail_outbox o WHERE o.event_id=e.id)`).Scan(&n)
	return n, err
}

// ListUndeliveredNotifyEventIDs 返回上述未送达事件的 id（升序，最多 limit 条），
// 供管理员设置响应的 delivery_status 回读用；与 CountUndeliveredNotifyEvents 同一口径。
func (s *UpstreamMonitorNotifyStore) ListUndeliveredNotifyEventIDs(ctx context.Context, limit int) ([]int64, error) {
	if s.db() == nil {
		return nil, errors.New("upmon: notify store is not configured")
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db().QueryContext(ctx, `SELECT e.id FROM upmon_events e
		WHERE e.source='upmon_notify'
		  AND e.payload->>'delivery_status'='undelivered_no_recipients'
		  AND NOT EXISTS (SELECT 1 FROM upmon_mail_outbox o WHERE o.event_id=e.id)
		ORDER BY e.id ASC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// EnqueueNotifyEvent 单事务写事件与其收件人行。
//
// 事件已存在（去重命中）时不新增事件；但若该事件此前没有任何投递行
// （例如首次失败时没有任何收件人，事件以"未送达"落库），本次补齐了收件人，
// 就把投递行补进同一事件（payload.delivery_status 从 undelivered_no_recipients
// 改为 enqueued），保证同一故障周期补齐配置后能送达且不重复发。
func (s *UpstreamMonitorNotifyStore) EnqueueNotifyEvent(ctx context.Context, in service.UpMonNotifyEvent, mails []service.UpMonNotifyMailDraft) (int64, bool, int, error) {
	db := s.db()
	if db == nil {
		return 0, false, 0, errors.New("upmon: notify store is not configured")
	}
	tx, err := upmonBeginTx(ctx, db)
	if err != nil {
		return 0, false, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	txRepo := s.repo.withDB(tx)

	payload := in.Payload
	if payload == nil {
		payload = map[string]any{}
	}
	var groupID *int64
	if in.GroupID > 0 {
		gid := in.GroupID
		groupID = &gid
	}
	eventID, created, err := txRepo.UpsertEvent(ctx, UpmonEventInput{
		ChannelID:  in.ChannelID,
		DedupKey:   in.DedupKey,
		EventType:  in.EventType,
		GroupID:    groupID,
		OccurredAt: in.OccurredAt,
		Summary:    in.Summary,
		Payload:    payload,
		Severity:   in.Severity,
		Source:     "upmon_notify",
	})
	if err != nil {
		return 0, false, 0, err
	}
	if !created {
		// Live observations may have created the history row before the hook.
		// Never turn imported history into a fresh notification.
		var source string
		if err := tx.QueryRowContext(ctx, `SELECT source FROM upmon_events WHERE id=$1 FOR UPDATE`, eventID).Scan(&source); err != nil {
			return 0, false, 0, err
		}
		if source != "upstream_refresh" && source != "upmon_notify" {
			return eventID, false, 0, tx.Commit()
		}
		var existingRows int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_mail_outbox WHERE event_id=$1`, eventID).Scan(&existingRows); err != nil {
			return 0, false, 0, err
		}
		if existingRows > 0 && in.EventType == service.UpMonNotifyEventAnnouncement && in.AnnouncementSnapshot != nil {
			// Only a current, sanitized observation may upgrade an old draft.
			// Leave claimed, sent and dead rows alone.
			snapshot, err := json.Marshal(sanitizeTemplateVars(in.AnnouncementSnapshot))
			if err != nil {
				return 0, false, 0, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE upmon_mail_outbox SET template_vars = template_vars || $2::jsonb, updated_at = NOW()
				WHERE event_id = $1 AND template_key = 'announcement' AND mail_type = 'upstream_monitor'
				AND status = 'pending' AND (lease_owner = '' OR lease_until < NOW())
				AND NOT (template_vars ? 'announcement_body')`, eventID, string(snapshot)); err != nil {
				return 0, false, 0, err
			}
		}
		if existingRows == 0 && len(mails) == 0 && source == "upstream_refresh" {
			if _, err := tx.ExecContext(ctx, `UPDATE upmon_events SET payload = payload || '{"delivery_status":"undelivered_no_recipients"}'::jsonb WHERE id=$1`, eventID); err != nil {
				return 0, false, 0, err
			}
		}
		if existingRows > 0 || len(mails) == 0 {
			if err := tx.Commit(); err != nil {
				return 0, false, 0, err
			}
			return eventID, false, 0, nil
		}
	}
	enqueued := 0
	seen := map[string]struct{}{}
	for _, m := range mails {
		recipient := strings.TrimSpace(strings.ToLower(m.Recipient))
		if recipient == "" {
			continue
		}
		if _, dup := seen[recipient]; dup {
			continue
		}
		seen[recipient] = struct{}{}
		// 每个收件人一行：单收件人失败重试不会重发给已成功的其他人。
		// 去重键必须带渠道身份：upmon_mail_outbox.dedup_key 全表唯一，
		// 而事件去重键只在渠道内唯一；两个渠道共用同一收件人时若只拼
		// "事件键+邮箱" 会撞键，第二封被 DO NOTHING 丢掉且计数虚增。
		dedup := fmt.Sprintf("%s|ch:%d|%s", in.DedupKey, in.ChannelID, recipient)
		next := m.NextAttemptAt
		_, inserted, err := txRepo.EnqueueMail(ctx, UpmonMailInput{
			DedupKey:      dedup,
			EventID:       &eventID,
			ChannelID:     &in.ChannelID,
			Recipient:     recipient,
			MailType:      service.UpMonNotifyMailType,
			TemplateKey:   in.EventType,
			TemplateVars:  m.TemplateVars,
			MaxAttempts:   m.MaxAttempts,
			NextAttemptAt: next,
		})
		if err != nil {
			return 0, false, 0, err
		}
		if inserted {
			enqueued++
		}
	}
	if !created && enqueued > 0 {
		// 补投成功：清掉"未送达"标记，避免同一条事件既算未送达又算已入箱。
		if _, err := tx.ExecContext(ctx, `UPDATE upmon_events SET
			payload = payload || '{"delivery_status":"enqueued"}'::jsonb, updated_at=NOW()
			WHERE id=$1`, eventID); err != nil {
			return 0, false, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, false, 0, err
	}
	return eventID, created, enqueued, nil
}

func (s *UpstreamMonitorNotifyStore) ClaimDueNotifyMail(ctx context.Context, owner string, limit int, leaseTTL time.Duration, now time.Time) ([]service.UpMonNotifyMail, error) {
	if s.db() == nil {
		return nil, errors.New("upmon: notify store is not configured")
	}
	rows, err := s.repo.ClaimDueMail(ctx, owner, limit, leaseTTL, now)
	if err != nil {
		return nil, err
	}
	out := make([]service.UpMonNotifyMail, 0, len(rows))
	for _, m := range rows {
		out = append(out, toServiceMail(m))
	}
	return out, nil
}

func (s *UpstreamMonitorNotifyStore) MarkNotifyMailResult(ctx context.Context, id int64, owner string, success bool, errText string, nextAttemptAt *time.Time) error {
	if s.db() == nil {
		return errors.New("upmon: notify store is not configured")
	}
	return s.repo.MarkMailResult(ctx, id, owner, success, errText, nextAttemptAt)
}

func (s *UpstreamMonitorNotifyStore) ListNotifyMail(ctx context.Context, status string) ([]service.UpMonNotifyMail, error) {
	if s.db() == nil {
		return nil, errors.New("upmon: notify store is not configured")
	}
	rows, err := s.repo.ListMailOutbox(ctx, status)
	if err != nil {
		return nil, err
	}
	out := make([]service.UpMonNotifyMail, 0, len(rows))
	for _, m := range rows {
		out = append(out, toServiceMail(m))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func toServiceMail(m UpmonMailOutbox) service.UpMonNotifyMail {
	vars := map[string]any{}
	if len(m.TemplateVars) > 0 {
		_ = json.Unmarshal(m.TemplateVars, &vars)
	}
	out := service.UpMonNotifyMail{
		ID:           m.ID,
		DedupKey:     m.DedupKey,
		Recipient:    m.Recipient,
		MailType:     m.MailType,
		TemplateKey:  m.TemplateKey,
		TemplateVars: vars,
		Status:       m.Status,
		AttemptCount: m.AttemptCount,
		MaxAttempts:  m.MaxAttempts,
		LastError:    m.LastError,
		CreatedAt:    m.CreatedAt,
	}
	if m.ChannelID != nil {
		out.ChannelID = *m.ChannelID
	}
	if m.EventID != nil {
		out.EventID = *m.EventID
	}

	return out
}
