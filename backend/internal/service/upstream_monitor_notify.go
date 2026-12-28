package service

// N 段（lane up-mail）订阅规则与邮件投递编排。
//
// 边界（与 up-bind 约定同一 outbox）：
//   - 只消费刷新器"成功采用"的结果：Canceled 或未 Applied 的轮次一律不看；
//   - 登录失败事件按渠道故障周期去重：同周期只发一次，恢复后再失败可重发；
//   - 事件与收件人行同事务落库，投递在事务提交后由 EmailService 逐个收件人执行；
//   - 邮件正文直接展示事件详情，上游自由文本脱敏后转义。
//
// 本文件不实现刷新、不实现绑定、不注册第二套 SMTP，也不引入第三方通知驱动。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// UpMonNotifyEvent* 是保留的邮件事件类型。取值沿用参考实现
// (bejix/upstream-ops storage.EventXxx)，只保留 GloryCode 收边的子集：
// 低余额、倍率变化、公告、订阅阈值/到期、登录失败。不引入 model_eval、
// captcha、webhook、telegram 等其他驱动事件。
const (
	UpMonNotifyEventBalanceLow       = "balance_low"
	UpMonNotifyEventRateChanged      = "rate_changed"
	UpMonNotifyEventAnnouncement     = "announcement"
	UpMonNotifyEventSubDailyLow      = "subscription_daily_remaining_low"
	UpMonNotifyEventSubWeeklyLow     = "subscription_weekly_remaining_low"
	UpMonNotifyEventSubMonthlyLow    = "subscription_monthly_remaining_low"
	UpMonNotifyEventSubExpiring      = "subscription_expiring"
	UpMonNotifyEventLoginFailed      = "login_failed"
	UpMonNotifyEventLoginRecovered   = "login_recovered"
	UpMonNotifyMailType              = "upstream_monitor"
	UpMonNotifyDefaultMaxAttempts    = 5
	UpMonNotifyDefaultRetryBackoff   = 2 * time.Minute
	upMonNotifyMaxRecipientsPerRule  = 50
	upMonNotifyMaxRules              = 50
	upMonNotifyMaxSubjectRunes       = 200
	upMonNotifyGroupAllModeToken     = "all"
	upMonNotifyGroupModeToken        = "groups"
	upMonNotifyMaxAccountDisplaySize = 64
	// upMonUndeliveredNoRecipients 是「事件已落库但没有可投递收件人」的
	// payload.delivery_status 标记，供界面显示未送达（N04）。
	upMonUndeliveredNoRecipients = "undelivered_no_recipients"
)

// UpMonNotifySupportedEvents 是允许在规则里勾选的事件全集（顺序即界面顺序）。
func UpMonNotifySupportedEvents() []string {
	return []string{
		UpMonNotifyEventLoginFailed,
		UpMonNotifyEventBalanceLow,
		UpMonNotifyEventRateChanged,
		UpMonNotifyEventAnnouncement,
		UpMonNotifyEventSubDailyLow,
		UpMonNotifyEventSubWeeklyLow,
		UpMonNotifyEventSubMonthlyLow,
		UpMonNotifyEventSubExpiring,
	}
}

func upMonNotifyEventSupported(event string) bool {
	for _, e := range UpMonNotifySupportedEvents() {
		if e == event {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 规则与 DTO
// ---------------------------------------------------------------------------

// UpMonNotifyRule 是一条邮件订阅规则（整体/定向渠道/定向组）。
type UpMonNotifyRule struct {
	ID         int64
	Name       string
	Recipients []string
	Mode       string // all | groups
	Groups     []string
	Events     []string
	Thresholds json.RawMessage
	Enabled    bool
	ChannelIDs []int64
	Source     string
	SourceKey  string
	Revision   int64
}

// UpMonNotifyRuleWrite 是 PUT 时的单条规则写入意图。ID>0 表示带 revision 更新。
//
// RecipientsSet 区分「请求里没给 recipients 字段」与「显式给了空数组 []」：
//   - RecipientsSet=false 且 ID>0：保留库里已有明文收件人（GET 只回掩码，UI 改
//     其他字段时不该被迫重填收件人，也绝不能把掩码回填）；
//   - RecipientsSet=true（含 []）：整份替换该规则的收件人。
type UpMonNotifyRuleWrite struct {
	ID            int64
	Revision      int64
	Name          string
	Recipients    []string
	RecipientsSet bool
	Mode          string
	Groups        []string
	Events        []string
	Thresholds    json.RawMessage
	Enabled       bool
	ChannelIDs    []int64
}

// UpMonNotifyRulesWrite 是一次 PUT 的完整意图：单份共用收件人、规则集合、删除列表。
type UpMonNotifyRulesWrite struct {
	CollectionVersion string
	// SharedRecipients 为 nil 表示"本次不改共用收件人"，非 nil（含空切片）表示整体替换。
	SharedRecipients *[]string
	Rules            []UpMonNotifyRuleWrite
	DeleteRuleIDs    []int64
	// ReplaceRules 为 true 表示 Rules 是整份替换：库里已有的本地规则（不含共用收件人行、
	// 不含迁移来源 upstream_ops）若不在 Rules 的 ID 集合里，一律删除。为 false 时
	// 只增改不删除（省略 rules 字段的 PUT 不会误删既有规则）。
	ReplaceRules bool
}

// UpMonNotifyChannel 是规则校验与正文所需的最小渠道读模型（不含凭据）。
type UpMonNotifyChannel struct {
	OnlyCreatedKeyGroups bool
	ID                   int64
	Name                 string
	DisplayName          string
	Type                 string
	SiteURL              string
	Username             string
	BalanceThresholdText string
	SubscriptionEnabled  bool
	IgnoreAnnouncements  bool
}

// UpMonNotifyGroup 是组归属校验所需的最小读模型。
type UpMonNotifyGroup struct {
	ID                     int64
	ChannelID              int64
	StableKey              string
	Name                   string
	Status                 string
	EffectiveBaseRatioText string
}

// ---------------------------------------------------------------------------
// 事件与 outbox 抽象
// ---------------------------------------------------------------------------

// UpMonNotifyEvent 是一次待落库的通知事件。
type UpMonNotifyEvent struct {
	ChannelID  int64
	DedupKey   string
	EventType  string
	GroupID    int64
	OccurredAt time.Time
	Summary    string
	Payload    map[string]any
	Severity   string
	// Used to upgrade existing pending rows when the same announcement is observed again.
	AnnouncementSnapshot map[string]any
}

// UpMonNotifyMailDraft 是一个收件人对应的一行投递意图。
type UpMonNotifyMailDraft struct {
	Recipient     string
	TemplateVars  map[string]any
	MaxAttempts   int
	NextAttemptAt *time.Time
}

// UpMonNotifyMail 是 outbox 行的读模型。
type UpMonNotifyMail struct {
	ID           int64
	DedupKey     string
	EventID      int64
	ChannelID    int64
	Recipient    string
	MailType     string
	TemplateKey  string
	TemplateVars map[string]any

	Status       string
	AttemptCount int
	MaxAttempts  int
	LastError    string
	CreatedAt    time.Time
}

// UpMonNotifyStore 是服务对持久化的最小依赖。实现由
// repository.UpstreamMonitorNotifyStore 提供，箱子即 upmon_mail_outbox。
type UpMonNotifyStore interface {
	ListNotifyRules(ctx context.Context) ([]UpMonNotifyRule, error)
	UpsertNotifyRules(ctx context.Context, in UpMonNotifyRulesWrite) ([]UpMonNotifyRule, error)

	GetNotifyChannel(ctx context.Context, channelID int64) (*UpMonNotifyChannel, error)
	ListNotifyGroups(ctx context.Context, channelID int64) ([]UpMonNotifyGroup, error)
	ListAllGroupNames(ctx context.Context) ([]UpMonNotifyGroup, error)

	CountNotifyEvents(ctx context.Context, channelID int64, eventType string) (int64, error)
	NotifyEventExists(ctx context.Context, channelID int64, dedupKey string) (bool, error)
	// CountUndeliveredNotifyEvents 统计「已落库事件但没有任何投递行」的条数
	// （没有收件人时事件照常落库并标 delivery_status，便于界面显示未送达）。
	CountUndeliveredNotifyEvents(ctx context.Context) (int, error)
	// ListUndeliveredNotifyEventIDs 返回未送达事件 id（升序，最多 limit 条），
	// 与 CountUndeliveredNotifyEvents 同一口径，供设置回读展示。
	ListUndeliveredNotifyEventIDs(ctx context.Context, limit int) ([]int64, error)
	EnqueueNotifyEvent(ctx context.Context, in UpMonNotifyEvent, mails []UpMonNotifyMailDraft) (eventID int64, created bool, enqueued int, err error)

	ClaimDueNotifyMail(ctx context.Context, owner string, limit int, leaseTTL time.Duration, now time.Time) ([]UpMonNotifyMail, error)
	MarkNotifyMailResult(ctx context.Context, id int64, owner string, success bool, errText string, nextAttemptAt *time.Time) error
	ListNotifyMail(ctx context.Context, status string) ([]UpMonNotifyMail, error)
}

// UpMonNotifyMailer 是发信侧最小接口（由 EmailService 满足）。
type UpMonNotifyMailer interface {
	SendEmail(ctx context.Context, to, subject, body string) error
}

// ---------------------------------------------------------------------------
// 校验错误
// ---------------------------------------------------------------------------

var (
	ErrUpMonNotifyInvalidRule     = errors.New("upmon notify: invalid rule")
	ErrUpMonNotifyUnknownChannel  = errors.New("upmon notify: unknown channel")
	ErrUpMonNotifyUnknownGroup    = errors.New("upmon notify: unknown group")
	ErrUpMonNotifyTooManyRules    = errors.New("upmon notify: too many rules")
	ErrUpMonNotifyNoRecipients    = errors.New("upmon notify: no recipients")
	ErrUpMonNotifyEmailNotConfig  = errors.New("upmon notify: smtp is not configured")
	ErrUpMonNotifyInvalidEventSet = errors.New("upmon notify: invalid event set")
	// ErrUpMonNotifyMaskedRecipient 表示写入口收到了 GET 回读的掩码地址
	// （如 o***s@example.com）。这是不可投递的占位串，必须拒绝而不是落库。
	ErrUpMonNotifyMaskedRecipient = errors.New("upmon notify: masked recipient is not writable")
	// ErrUpMonNotifyRevisionConflict 表示 PUT 带的是过期 revision（或并发写冲突）。
	// handler 映射为 409，让前端能区分「冲突重载」与「服务异常」。
	ErrUpMonNotifyRevisionConflict = errors.New("upmon notify: revision conflict")
	// ErrUpMonNotifyRuleNotFound 表示按 id 引用的规则不存在。
	ErrUpMonNotifyRuleNotFound = errors.New("upmon notify: rule not found")
)

// upMonNotifyInvalid 构造校验错误。
func upMonNotifyInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUpMonNotifyInvalidRule, fmt.Sprintf(format, args...))
}

// upMonNotifyIsMaskedEmail 判断字符串是否是脱敏回显（含 "***" 占位）。
//
// GET 只回掩码地址，前端「读回 → 改别的字段 → 整份写回」会把掩码当明文带回来。
// mail.ParseAddress 接受含星号的 local part，所以必须在邮箱校验前显式拦掉，
// 否则真实收件人会被静默替换成不可投递的假地址，且第一封投递还会报 sent。
func upMonNotifyIsMaskedEmail(raw string) bool {
	return strings.Contains(strings.TrimSpace(raw), "***")
}

// upMonNotifyNormalizeEmail 校验并规范化单个收件人地址。
// 掩码回显（含 "***"）一律拒绝，要改收件人必须传真实地址。
func upMonNotifyNormalizeEmail(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", upMonNotifyInvalid("empty recipient")
	}
	if upMonNotifyIsMaskedEmail(trimmed) {
		return "", fmt.Errorf("%w: masked recipient is not writable: %q (re-enter the real address)",
			ErrUpMonNotifyMaskedRecipient, trimmed)
	}
	addr, err := mail.ParseAddress(trimmed)
	if err != nil || addr.Address != trimmed {
		return "", upMonNotifyInvalid("invalid email address %q", upMonNotifyMaskEmail(trimmed))
	}
	if strings.Count(addr.Address, "@") != 1 {
		return "", upMonNotifyInvalid("invalid email address")
	}
	local := addr.Address[:strings.Index(addr.Address, "@")]
	if local == "" || strings.ContainsAny(local, " 	\r\n*") {
		return "", upMonNotifyInvalid("invalid email local part %q", upMonNotifyMaskEmail(trimmed))
	}
	domain := addr.Address[strings.Index(addr.Address, "@")+1:]
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", upMonNotifyInvalid("invalid email domain")
	}
	return strings.ToLower(addr.Address), nil
}

// UpMonNotifyMaskEmail 返回脱敏地址（保留首字符与域名），用于 GET 回读与错误信息。
func upMonNotifyMaskEmail(email string) string {
	at := strings.Index(email, "@")
	if at <= 0 {
		if email == "" {
			return ""
		}
		return email[:1] + "***"
	}
	local := email[:at]
	domain := email[at:]
	if len(local) <= 2 {
		return local[:1] + "***" + domain
	}
	return local[:1] + "***" + local[len(local)-1:] + domain
}

// UpMonNotifyMaskRecipients 批量脱敏。
func UpMonNotifyMaskRecipients(in []string) []string {
	out := make([]string, 0, len(in))
	for _, r := range in {
		out = append(out, upMonNotifyMaskEmail(r))
	}
	return out
}

// upMonNotifyNormalizeRule 校验并规范化一条规则：邮箱格式、事件子集、
// 渠道/组归属（组必须属于所声明渠道或全部渠道之一）。
func (s *UpMonNotifyService) upMonNotifyNormalizeRule(ctx context.Context, w UpMonNotifyRuleWrite, previous UpMonNotifyRule) (UpMonNotifyRuleWrite, error) {
	out := w
	out.Name = strings.TrimSpace(w.Name)
	if out.Name == "" {
		return out, upMonNotifyInvalid("rule name is required")
	}
	if len([]rune(out.Name)) > 120 {
		return out, upMonNotifyInvalid("rule name is too long")
	}
	mode := strings.TrimSpace(strings.ToLower(w.Mode))
	if mode == "" {
		mode = upMonNotifyGroupAllModeToken
	}
	if mode != upMonNotifyGroupAllModeToken && mode != upMonNotifyGroupModeToken {
		return out, upMonNotifyInvalid("mode must be all or groups")
	}
	out.Mode = mode

	recipients := make([]string, 0, len(w.Recipients))
	seen := map[string]struct{}{}
	for _, raw := range w.Recipients {
		norm, err := upMonNotifyNormalizeEmail(raw)
		if err != nil {
			return out, err
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		recipients = append(recipients, norm)
	}
	if len(recipients) > upMonNotifyMaxRecipientsPerRule {
		return out, upMonNotifyInvalid("too many recipients (max %d)", upMonNotifyMaxRecipientsPerRule)
	}
	if len(recipients) == 0 {
		// 没有收件人的规则永远不会发信，写入口直接拒掉，避免"幽灵规则"。
		return out, fmt.Errorf("%w: rule %q needs at least one recipient", ErrUpMonNotifyNoRecipients, out.Name)
	}
	out.Recipients = recipients

	events := make([]string, 0, len(w.Events))
	seenEvents := map[string]struct{}{}
	for _, e := range w.Events {
		e = strings.TrimSpace(strings.ToLower(e))
		if e == "" {
			continue
		}
		if !upMonNotifyEventSupported(e) {
			return out, fmt.Errorf("%w: %q", ErrUpMonNotifyInvalidEventSet, e)
		}
		if _, dup := seenEvents[e]; dup {
			continue
		}
		seenEvents[e] = struct{}{}
		events = append(events, e)
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i] < events[j] })
	out.Events = events

	// A retired channel remains a narrow, non-matching target. Losing its ID
	// would turn a scoped rule into an all-channel subscription. Validate every
	// newly requested target, including an old ID copied to a new rule.
	unchangedScope := w.ID > 0 && w.ID == previous.ID && mode == previous.Mode &&
		slices.Equal(w.ChannelIDs, previous.ChannelIDs) && slices.Equal(w.Groups, previous.Groups) &&
		(!w.Enabled || previous.Enabled)
	channelIDs := make([]int64, 0, len(w.ChannelIDs))
	seenCh := map[int64]struct{}{}
	for _, id := range w.ChannelIDs {
		if id <= 0 {
			return out, upMonNotifyInvalid("invalid channel id %d", id)
		}
		if _, dup := seenCh[id]; dup {
			continue
		}
		seenCh[id] = struct{}{}
		if !unchangedScope && s != nil && s.Store != nil {
			if _, err := s.Store.GetNotifyChannel(ctx, id); err != nil {
				if errors.Is(err, ErrUpMonNotifyNotFound) {
					return out, fmt.Errorf("%w: %d", ErrUpMonNotifyUnknownChannel, id)
				}
				return out, err
			}
		}
		channelIDs = append(channelIDs, id)
	}
	sort.SliceStable(channelIDs, func(i, j int) bool { return channelIDs[i] < channelIDs[j] })
	out.ChannelIDs = channelIDs

	groups := make([]string, 0, len(w.Groups))
	seenGroup := map[string]struct{}{}
	for _, g := range w.Groups {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		if _, dup := seenGroup[g]; dup {
			continue
		}
		seenGroup[g] = struct{}{}
		groups = append(groups, g)
	}
	if mode == upMonNotifyGroupModeToken {
		if len(groups) == 0 {
			return out, upMonNotifyInvalid("groups mode requires at least one group")
		}
		if !unchangedScope && s != nil && s.Store != nil {
			allowed, err := s.upMonNotifyAllowedGroupKeys(ctx, channelIDs)
			if err != nil {
				return out, err
			}
			for _, g := range groups {
				if _, ok := allowed[g]; !ok {
					return out, fmt.Errorf("%w: %q", ErrUpMonNotifyUnknownGroup, g)
				}
			}
		}
	} else {
		groups = nil
	}
	out.Groups = groups

	if len(w.Thresholds) == 0 || string(w.Thresholds) == "null" {
		out.Thresholds = json.RawMessage("{}")
	} else {
		var probe map[string]any
		if err := json.Unmarshal(w.Thresholds, &probe); err != nil {
			return out, upMonNotifyInvalid("thresholds must be a JSON object")
		}
		out.Thresholds = w.Thresholds
	}
	return out, nil
}

// upMonNotifyAllowedGroupKeys 汇总"可被规则引用的组稳定键"：
// 指定渠道时取这些渠道的组，未指定渠道时取全部渠道的组。
func (s *UpMonNotifyService) upMonNotifyAllowedGroupKeys(ctx context.Context, channelIDs []int64) (map[string]struct{}, error) {
	allowed := map[string]struct{}{}
	if len(channelIDs) == 0 {
		groups, err := s.Store.ListAllGroupNames(ctx)
		if err != nil {
			return nil, err
		}
		for _, g := range groups {
			allowed[g.StableKey] = struct{}{}
		}
		return allowed, nil
	}
	for _, id := range channelIDs {
		groups, err := s.Store.ListNotifyGroups(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, g := range groups {
			allowed[g.StableKey] = struct{}{}
		}
	}
	return allowed, nil
}

// ReadRules 读取当前全部规则与共用收件人（收件人按脱敏回读）。
func (s *UpMonNotifyService) ReadRules(ctx context.Context) (*UpMonNotifySettingsView, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("upmon notify: store is not configured")
	}
	rules, err := s.Store.ListNotifyRules(ctx)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(rules, func(i, j int) bool { return rules[i].ID < rules[j].ID })
	view := &UpMonNotifySettingsView{
		CollectionVersion: UpMonRuleCollectionVersion(rules),
		SupportedEvents:   UpMonNotifySupportedEvents(),
		MailType:          UpMonNotifyMailType,
		SharedRecipients:  []string{},
		SharedMasked:      []string{},
		Rules:             []UpMonNotifyRuleView{},
	}
	for _, r := range rules {
		if r.Source == "local" && r.SourceKey == "login_failed_shared" {
			// 共用收件人只以 shared_recipients 呈现，绝不混进普通规则列表；
			// 被清空时该行会被禁用（保留一行便于下次原地更新）。
			if r.Enabled {
				view.SharedRecipients = append(view.SharedRecipients, r.Recipients...)
			}
			continue
		}
		view.Rules = append(view.Rules, UpMonNotifyRuleView{
			ID:             r.ID,
			Name:           r.Name,
			Recipients:     UpMonNotifyMaskRecipients(r.Recipients),
			RecipientCount: len(r.Recipients),
			Mode:           r.Mode,
			Groups:         append([]string{}, r.Groups...),
			Events:         append([]string{}, r.Events...),
			Thresholds:     r.Thresholds,
			Enabled:        r.Enabled,
			ChannelIDs:     append([]int64{}, r.ChannelIDs...),
			Source:         r.Source,
			Revision:       r.Revision,
		})
	}
	view.SharedMasked = UpMonNotifyMaskRecipients(view.SharedRecipients)
	view.SharedRecipients = view.SharedMasked
	status, err := s.upMonNotifyDeliveryStatus(ctx)
	if err != nil {
		return nil, err
	}
	view.DeliveryStatus = status
	return view, nil
}

// upMonNotifyDeliveryStatus 汇总 N04 的两条未送达分支，全部读真实库：
//   - 「没有收件人」：CountUndeliveredNotifyEvents / ListUndeliveredNotifyEventIDs；
//   - 「没有 SMTP 或等待重试」：outbox 的 pending/dead 计数 + 未送达行中最近一条脱敏 last_error。
//
// last_error 再做一次清理：upMonNotifySanitizeText 去空白与凭据片段，并把任何
// 邮箱地址换成脱敏形式，保证这个 HTTP 可读字段不含明文收件人或凭据。
func (s *UpMonNotifyService) upMonNotifyDeliveryStatus(ctx context.Context) (UpMonNotifyDeliveryStatusView, error) {
	out := UpMonNotifyDeliveryStatusView{
		State:               upMonNotifyDeliveryStateOK,
		UndeliveredEventIDs: []int64{},
	}
	if s == nil || s.Store == nil {
		return out, errors.New("upmon notify: store is not configured")
	}
	undelivered, err := s.Store.CountUndeliveredNotifyEvents(ctx)
	if err != nil {
		return out, err
	}
	out.Undelivered = undelivered
	if undelivered > 0 {
		ids, err := s.Store.ListUndeliveredNotifyEventIDs(ctx, 20)
		if err != nil {
			return out, err
		}
		if len(ids) > 0 {
			out.UndeliveredEventIDs = ids
		}
	}
	rows, err := s.Store.ListNotifyMail(ctx, "")
	if err != nil {
		return out, err
	}
	var lastErrRow *UpMonNotifyMail
	for i := range rows {
		m := rows[i]
		switch m.Status {
		case "pending":
			out.Pending++
		case "dead":
			out.Dead++
		case "sent":
			out.Sent++
		}
		if m.Status == "pending" || m.Status == "dead" {
			if lastErrRow == nil || upMonNotifyMailNewer(m, *lastErrRow) {
				cp := m
				lastErrRow = &cp
			}
		}
	}
	if lastErrRow != nil && strings.TrimSpace(lastErrRow.LastError) != "" {
		out.LastError = upMonNotifyStatusErrorText(lastErrRow.LastError)
	}
	switch {
	case out.Undelivered > 0:
		out.State = upMonNotifyDeliveryStateUndelivered
	case out.Pending > 0 || out.Dead > 0:
		out.State = upMonNotifyDeliveryStatePending
	default:
		out.State = upMonNotifyDeliveryStateOK
	}
	return out, nil
}

// upMonNotifyDeliveryState* 是 delivery_status.state 的三个取值：
//   - ok：没有任何未送达；
//   - undelivered_no_recipients：有事件落库但没有任何收件人（upmon_mail_outbox 无行），优先级最高；
//   - pending：有 pending / dead 投递行还没送达（可能是刚入箱等下一轮，也可能是没配 SMTP 在重试），
//     此时 last_error 给出最近一条脱敏失败原因。
const (
	upMonNotifyDeliveryStateOK          = "ok"
	upMonNotifyDeliveryStateUndelivered = "undelivered_no_recipients"
	upMonNotifyDeliveryStatePending     = "pending"
)

// upMonNotifyMailNewer 比较两条未送达行谁更"近"：按 CreatedAt，其次 ID。
func upMonNotifyMailNewer(a, b UpMonNotifyMail) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}

// upMonNotifyStatusErrorText 把 outbox.last_error 清理成可安全放进 HTTP 响应的文本：
//   - upMonNotifySanitizeText 去掉换行、压缩空白、砍掉凭据片段；
//   - 再把文本里的任何邮箱地址替换为脱敏形式（本地错误常带 "send to x@y: ..."）；
//   - 截断到 240 个 rune，避免把整段上游原文塞进设置页。
func upMonNotifyStatusErrorText(in string) string {
	text := upMonNotifySanitizeText(in)
	if text == "" {
		return ""
	}
	// 按空白切词，把带 @ 且两侧非空的 token 当作邮箱脱敏；保留标点。
	fields := strings.Fields(text)
	for i, f := range fields {
		trimmed := strings.Trim(f, ".,;:()[]<>\"'")
		if at := strings.Index(trimmed, "@"); at > 0 && at < len(trimmed)-1 {
			masked := upMonNotifyMaskEmail(trimmed)
			fields[i] = strings.Replace(f, trimmed, masked, 1)
		}
	}
	text = strings.Join(fields, " ")
	if len([]rune(text)) > 240 {
		text = string([]rune(text)[:240]) + "…"
	}
	return text
}

// WriteRules 保存规则与单份共用收件人。只写 upmon_email_rules。
//
// 语义（与 UI 契约一致）：
//   - SharedRecipients：nil=不改、[]=清空、数组=整体替换；
//   - Rules：In.ReplaceRules=true 时是整份替换（库里本地规则里不在请求 ID 集合的会被删），
//     false 时只增改不删；
//   - 单条规则：RecipientsSet=false 且 ID>0 时保留库里已有明文收件人（GET 只回掩码，
//     UI 改其他字段不该被迫重填收件人）；RecipientsSet=true（含 []）时整份替换收件人。
//     掩码回显（含 "***"）一律 400 拒绝，绝不落库。
//   - ID>0 的规则必须存在且 revision 匹配，否则 404 / 409。
func (s *UpMonNotifyService) WriteRules(ctx context.Context, in UpMonNotifyRulesWrite) (*UpMonNotifySettingsView, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("upmon notify: store is not configured")
	}
	if len(in.Rules) > upMonNotifyMaxRules {
		return nil, fmt.Errorf("%w: %d > %d", ErrUpMonNotifyTooManyRules, len(in.Rules), upMonNotifyMaxRules)
	}
	existing, err := s.Store.ListNotifyRules(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[int64]UpMonNotifyRule{}
	for _, r := range existing {
		if r.Source == "local" && r.SourceKey == "login_failed_shared" {
			continue
		}
		byID[r.ID] = r
	}
	normalized := make([]UpMonNotifyRuleWrite, 0, len(in.Rules))
	seenIDs := map[int64]struct{}{}
	for _, w := range in.Rules {
		if w.ID > 0 {
			if _, dup := seenIDs[w.ID]; dup {
				return nil, upMonNotifyInvalid("duplicate rule id %d in request", w.ID)
			}
			seenIDs[w.ID] = struct{}{}
			cur, ok := byID[w.ID]
			if !ok {
				return nil, fmt.Errorf("%w: id=%d", ErrUpMonNotifyRuleNotFound, w.ID)
			}
			if w.Revision > 0 && cur.Revision != w.Revision {
				return nil, fmt.Errorf("%w: rule %d revision %d != stored %d",
					ErrUpMonNotifyRevisionConflict, w.ID, w.Revision, cur.Revision)
			}
			if !w.RecipientsSet {
				w.Recipients = append([]string{}, cur.Recipients...)
			}
		} else if !w.RecipientsSet {
			w.Recipients = nil
		}
		n, err := s.upMonNotifyNormalizeRule(ctx, w, byID[w.ID])
		if err != nil {
			return nil, err
		}
		normalized = append(normalized, n)
	}
	write := UpMonNotifyRulesWrite{
		CollectionVersion: in.CollectionVersion,
		Rules:             normalized,
		DeleteRuleIDs:     in.DeleteRuleIDs,
		ReplaceRules:      in.ReplaceRules,
	}
	if in.SharedRecipients != nil {
		list := make([]string, 0, len(*in.SharedRecipients))
		seen := map[string]struct{}{}
		for _, raw := range *in.SharedRecipients {
			norm, err := upMonNotifyNormalizeEmail(raw)
			if err != nil {
				return nil, err
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			list = append(list, norm)
		}
		if len(list) > upMonNotifyMaxRecipientsPerRule {
			return nil, upMonNotifyInvalid("too many shared recipients (max %d)", upMonNotifyMaxRecipientsPerRule)
		}
		write.SharedRecipients = &list
	}
	if _, err := s.Store.UpsertNotifyRules(ctx, write); err != nil {
		return nil, err
	}
	return s.ReadRules(ctx)
}

// ---------------------------------------------------------------------------
// 事件判定：只认"成功采用"的刷新结果
// ---------------------------------------------------------------------------

// upMonNotifyAdopted 判断一轮刷新结果是否"成功采用"，只有它才能开/关故障周期。
//
// 采用条件（任一不满足即不参与事件判定）：
//   - 结果非 nil；
//   - Canceled=false（取消的轮次不写库、也不作为有效快照）；
//   - Applied=true（代次过期未落库的轮次不算采用）；
//   - PersistError 为空。
func upMonNotifyAdopted(r *UpMonRefreshResult) bool {
	if r == nil {
		return false
	}
	if r.Canceled {
		return false
	}
	if !r.Applied {
		return false
	}
	if strings.TrimSpace(r.PersistError) != "" {
		return false
	}
	return true
}

// upMonNotifyLoginFailureKind 判断会话阶段的错误类别是否真的属于"登录失败"。
//
// 明确不算登录失败：network（含超时/取消）、rate_limited、upstream_5xx、
// 2FA/验证码缺失之外的其他未知类别。这些在邮件正文里绝不能写成密码失效。
func upMonNotifyIsLoginFailure(r *UpMonRefreshResult) bool {
	if r == nil || !r.LoginFailed {
		return false
	}
	switch r.SessionErrorKind {
	case UpMonErrLoginFailed, UpMonErrSessionInvalid, UpMonErrForbidden,
		UpMonErrTwoFactorRequired, UpMonErrCaptchaRequired:
		return true
	default:
		return false
	}
}

// upMonNotifyReasonText 生成"为什么失败"的脱敏人类可读原因。
func upMonNotifyReasonText(kind UpMonErrorKind, detail string, secrets []string) string {
	detail = upMonNotifyMailInlineWithSecrets(detail, secrets)
	switch kind {
	case UpMonErrLoginFailed:
		return "账号凭据被上游拒绝，密码或会话登录失败" + upMonNotifyDetailSuffix(detail)
	case UpMonErrSessionInvalid:
		return "上游会话已失效且重新登录未通过" + upMonNotifyDetailSuffix(detail)
	case UpMonErrForbidden:
		return "上游账号被禁止访问" + upMonNotifyDetailSuffix(detail)
	case UpMonErrTwoFactorRequired:
		return "上游要求二次验证，需要人工处理" + upMonNotifyDetailSuffix(detail)
	case UpMonErrCaptchaRequired:
		return "上游要求验证码，需要人工处理" + upMonNotifyDetailSuffix(detail)
	default:
		return "上游鉴权阶段失败" + upMonNotifyDetailSuffix(detail)
	}
}

func upMonNotifyDetailSuffix(detail string) string {
	if detail == "" {
		return ""
	}
	if len([]rune(detail)) > 180 {
		detail = string([]rune(detail)[:180]) + "…"
	}
	return "（上游原文：" + detail + "）"
}

// upMonNotifySanitizeText 去掉换行、压缩空白，并剔除可能出现的凭据片段。
func upMonNotifySanitizeText(in string) string {
	out := strings.Join(strings.Fields(strings.TrimSpace(in)), " ")
	for _, bad := range []string{"password=", "password:", "token=", "token:", "cookie=", "authorization:", "bearer "} {
		lower := strings.ToLower(out)
		for {
			idx := strings.Index(lower, bad)
			if idx < 0 {
				break
			}
			// 截断到出现位置，宁可少给信息也不把凭据带进邮件。
			out = strings.TrimSpace(out[:idx])
			lower = strings.ToLower(out)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 收件人解析：共用收件人 + 规则命中
// ---------------------------------------------------------------------------

// upMonNotifyRuleMatches 判断一条规则是否覆盖 (event, channelID, groupNames)。
//
// 分组过滤只作用于倍率事件（rate_changed）：参考实现
// bejix/upstream-ops backend/notify/subscription.go:84
// `if !isRateEvent(msg.Event) || s.Mode != SubscriptionModeGroups { return true }`
// 明确"非倍率事件仍命中（分组过滤仅对倍率事件起作用）"。余额、公告、
// 订阅阈值/到期、登录失败等事件没有组身份，若也按组过滤会把这些规则
// 静默漏掉。
func upMonNotifyRuleMatches(rule UpMonNotifyRule, event string, channelID int64, groupNames map[string]bool) bool {
	if !rule.Enabled {
		return false
	}
	if len(rule.Events) > 0 {
		hit := false
		for _, e := range rule.Events {
			if e == event {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	if len(rule.ChannelIDs) > 0 {
		hit := false
		for _, id := range rule.ChannelIDs {
			if id == channelID {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	if event == UpMonNotifyEventRateChanged && rule.Mode == upMonNotifyGroupModeToken && len(rule.Groups) > 0 {
		for _, g := range rule.Groups {
			if groupNames[g] {
				return true
			}
		}
		return false
	}
	return true
}

// upMonNotifyResolveRecipients 合并命中规则的收件人。
//
// 登录失败一律并入"共用收件人"，这是 N03 的硬要求：单次手动/周期失败
// 都通知同一批人，不因规则命中差异而漏发。
func (s *UpMonNotifyService) upMonNotifyResolveRecipients(ctx context.Context, event string, channelID int64, groupNames map[string]bool) ([]string, error) {
	rules, err := s.Store.ListNotifyRules(ctx)
	if err != nil {
		return nil, err
	}
	set := []string{}
	seen := map[string]struct{}{}
	add := func(list []string) {
		for _, r := range list {
			norm := strings.ToLower(strings.TrimSpace(r))
			if norm == "" {
				continue
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			set = append(set, norm)
		}
	}
	var shared []string
	for _, rule := range rules {
		if rule.Source == "local" && rule.SourceKey == "login_failed_shared" {
			if rule.Enabled {
				shared = rule.Recipients
			}
			continue
		}
		if upMonNotifyRuleMatches(rule, event, channelID, groupNames) {
			add(rule.Recipients)
		}
	}
	if event == UpMonNotifyEventLoginFailed {
		add(shared)
	}
	sort.Strings(set)
	return set, nil
}

// ---------------------------------------------------------------------------
// Service
// ---------------------------------------------------------------------------

// UpMonNotifyService 承担 N02/N03/N04/N05：规则判定、故障周期去重、
// 事务后入队与逐收件人投递。
type UpMonNotifyService struct {
	Store  UpMonNotifyStore
	Mailer UpMonNotifyMailer
	// Owner 是箱子租约持有者标识；为空取 "upmon-notify"。
	Owner string
	// Now 允许测试固定时间。
	Now func() time.Time
	// RetryBackoff 是投递失败后的重试间隔基准（指数退避）；<=0 取 2 分钟。
	RetryBackoff time.Duration
	// LeaseTTL 是箱子租约时长；<=0 取 2 分钟。
	LeaseTTL time.Duration
	// BatchSize 是单轮最多领取的投递行；<=0 取 20。
	BatchSize int
	// SiteURL 用于邮件里的本站入口（方案要求"本站入口"，不接受第三方链接）。
	SiteURL string

	// deliverMu 保护下面的投递循环状态。
	deliverMu      sync.Mutex
	deliverRunning bool
	deliverCancel  context.CancelFunc
	deliverDone    chan struct{}
	deliverEvery   time.Duration
}

func (s *UpMonNotifyService) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *UpMonNotifyService) owner() string {
	if s != nil && strings.TrimSpace(s.Owner) != "" {
		return s.Owner
	}
	return "upmon-notify"
}

func (s *UpMonNotifyService) retryBackoff() time.Duration {
	if s != nil && s.RetryBackoff > 0 {
		return s.RetryBackoff
	}
	return UpMonNotifyDefaultRetryBackoff
}

func (s *UpMonNotifyService) leaseTTL() time.Duration {
	if s != nil && s.LeaseTTL > 0 {
		return s.LeaseTTL
	}
	return 2 * time.Minute
}

func (s *UpMonNotifyService) batchSize() int {
	if s != nil && s.BatchSize > 0 {
		return s.BatchSize
	}
	return 20
}

// OnRefreshResults 消费一轮刷新的全部结果。
//
// 只有"成功采用"的结果参与事件判定：取消、代次过期（未 Applied）、
// 限流、上游 5xx、网络超时都不会开故障周期，也不会被当成恢复。
func (s *UpMonNotifyService) OnRefreshResults(ctx context.Context, results []*UpMonRefreshResult) (UpMonNotifyCycleSummary, error) {
	var summary UpMonNotifyCycleSummary
	if s == nil || s.Store == nil {
		return summary, errors.New("upmon notify: store is not configured")
	}
	for _, r := range results {
		if !upMonNotifyAdopted(r) {
			summary.Skipped++
			continue
		}
		summary.Adopted++
		if err := s.upMonNotifyApplyLoginState(ctx, r, &summary); err != nil {
			return summary, err
		}
		if err := s.upMonNotifyApplySubscriptions(ctx, r, &summary); err != nil {
			return summary, err
		}
	}
	return summary, nil
}

// upMonNotifyApplyLoginState 按渠道故障周期处理 login_failed / 恢复。
//
// 周期语义：
//   - 周期号 = 该渠道已记录的"恢复"事件数；
//   - 本轮鉴权失败且本周期尚未记录失败事件 → 写事件（同周期重复自动去重）；
//   - 本轮鉴权健康且之前有失败周期、本周期尚未记录恢复 → 写恢复事件，周期号 +1。
func (s *UpMonNotifyService) upMonNotifyApplyLoginState(ctx context.Context, r *UpMonRefreshResult, summary *UpMonNotifyCycleSummary) error {
	channelID := int64(r.ChannelID)
	if channelID <= 0 {
		return nil
	}
	failed := upMonNotifyIsLoginFailure(r)
	sessionOK := !r.SessionStageFailed

	if failed {
		cycle, err := s.Store.CountNotifyEvents(ctx, channelID, UpMonNotifyEventLoginRecovered)
		if err != nil {
			return err
		}
		dedup := fmt.Sprintf("%s:cycle:%d", UpMonNotifyEventLoginFailed, cycle)
		// 先看已有事件：若同周期已记录失败事件，本次只尝试"补投"
		// （首次失败时没有任何收件人 → 事件以未送达落库；补齐收件人后同一周期可补发）。
		exists, err := s.Store.NotifyEventExists(ctx, channelID, dedup)
		if err != nil {
			return err
		}
		ch, err := s.Store.GetNotifyChannel(ctx, channelID)
		if err != nil {
			if errors.Is(err, ErrUpMonNotifyNotFound) {
				// 渠道已被删除：不留悬挂事件。
				summary.Skipped++
				return nil
			}
			return err
		}
		if exists {
			recipients, err := s.upMonNotifyResolveRecipients(ctx, UpMonNotifyEventLoginFailed, channelID, nil)
			if err != nil {
				return err
			}
			if len(recipients) == 0 {
				summary.Deduped++
				return nil
			}
			occurred := r.AttemptedAt
			if occurred.IsZero() {
				occurred = s.now()
			}
			reason := upMonNotifyReasonText(r.SessionErrorKind, r.SessionError, r.upMonNotifySecrets())
			vars := s.upMonNotifyTemplateVars(ch, r, occurred, reason)
			_, _, enqueued, err := s.Store.EnqueueNotifyEvent(ctx, UpMonNotifyEvent{
				ChannelID:  channelID,
				DedupKey:   dedup,
				EventType:  UpMonNotifyEventLoginFailed,
				OccurredAt: occurred,
				Summary:    upMonNotifyMailInlineWithSecrets(ch.Name, r.upMonNotifySecrets()) + " 登录失败：" + reason,
				Payload: map[string]any{
					"session_error_kind": string(r.SessionErrorKind),
					"reason":             reason,
					"attempted_at":       occurred.UTC().Format(time.RFC3339),
					"channel_type":       r.ChannelType,
					"fault_cycle":        cycle,
					"recipients":         len(recipients),
					"delivery_status":    "enqueued",
				},
				Severity: "error",
			}, s.upMonNotifyDrafts(recipients, vars))
			if err != nil {
				return err
			}
			if enqueued > 0 {
				// 同周期补齐收件人后的补投：不算新事件，但要如实计入投递数。
				summary.MailsBackfilled += enqueued
				summary.MailsEnqueued += enqueued
				return nil
			}
			summary.Deduped++
			return nil
		}
		recipients, err := s.upMonNotifyResolveRecipients(ctx, UpMonNotifyEventLoginFailed, channelID, nil)
		if err != nil {
			return err
		}
		occurred := r.AttemptedAt
		if occurred.IsZero() {
			occurred = s.now()
		}
		reason := upMonNotifyReasonText(r.SessionErrorKind, r.SessionError, r.upMonNotifySecrets())
		summaryText := upMonNotifyMailInlineWithSecrets(ch.Name, r.upMonNotifySecrets()) + " 登录失败：" + reason
		vars := s.upMonNotifyTemplateVars(ch, r, occurred, reason)
		deliveryStatus := "enqueued"
		if len(recipients) == 0 {
			deliveryStatus = upMonUndeliveredNoRecipients
		}
		eventID, created, enqueued, err := s.Store.EnqueueNotifyEvent(ctx, UpMonNotifyEvent{
			ChannelID:  channelID,
			DedupKey:   dedup,
			EventType:  UpMonNotifyEventLoginFailed,
			OccurredAt: occurred,
			Summary:    summaryText,
			Payload: map[string]any{
				"session_error_kind": string(r.SessionErrorKind),
				"reason":             reason,
				"attempted_at":       occurred.UTC().Format(time.RFC3339),
				"channel_type":       r.ChannelType,
				"fault_cycle":        cycle,
				"recipients":         len(recipients),
				"delivery_status":    deliveryStatus,
			},
			Severity: "error",
		}, s.upMonNotifyDrafts(recipients, vars))
		if err != nil {
			return err
		}
		summary.EventsCreated++
		summary.MailsEnqueued += enqueued
		if len(recipients) == 0 {
			// 没有收件人：事件照常落库并标未送达，监控本身不受影响；
			// 补齐收件人后同一故障周期会补投（见上面的 exists 分支）。
			summary.Undelivered++
			summary.UndeliveredEventIDs = append(summary.UndeliveredEventIDs, eventID)
		}
		_ = eventID
		if !created {
			summary.Deduped++
		}
		return nil
	}

	if !sessionOK {
		// 非登录失败类（网络/限流/5xx/未知）不改变周期状态：
		// 既不开新的失败周期，也不能把已有失败周期误判成恢复。
		summary.NonLoginErrors++
		return nil
	}

	// 鉴权健康：只有存在未恢复的失败周期时才写恢复事件。
	cycle, err := s.Store.CountNotifyEvents(ctx, channelID, UpMonNotifyEventLoginRecovered)
	if err != nil {
		return err
	}
	failedDedup := fmt.Sprintf("%s:cycle:%d", UpMonNotifyEventLoginFailed, cycle)
	failedExists, err := s.Store.NotifyEventExists(ctx, channelID, failedDedup)
	if err != nil {
		return err
	}
	if !failedExists {
		return nil
	}
	recoverDedup := fmt.Sprintf("%s:cycle:%d", UpMonNotifyEventLoginRecovered, cycle)
	exists, err := s.Store.NotifyEventExists(ctx, channelID, recoverDedup)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	occurred := r.AttemptedAt
	if occurred.IsZero() {
		occurred = s.now()
	}
	_, created, _, err := s.Store.EnqueueNotifyEvent(ctx, UpMonNotifyEvent{
		ChannelID:  channelID,
		DedupKey:   recoverDedup,
		EventType:  UpMonNotifyEventLoginRecovered,
		OccurredAt: occurred,
		Summary:    "上游账号登录已恢复",
		Payload: map[string]any{
			"fault_cycle":  cycle,
			"recovered_at": occurred.UTC().Format(time.RFC3339),
		},
		Severity: "info",
	}, nil)
	if err != nil {
		return err
	}
	if created {
		summary.Recovered++
	}
	return nil
}

// upMonNotifyApplySubscriptions 处理低余额/倍率/公告/订阅阈值事件。
//
// 同一公告、分组倍率变化或订阅窗口按各自的去重键只投递一次。
func (s *UpMonNotifyService) upMonNotifyApplySubscriptions(ctx context.Context, r *UpMonRefreshResult, summary *UpMonNotifyCycleSummary) error {
	channelID := int64(r.ChannelID)
	if channelID <= 0 {
		return nil
	}
	ch, err := s.Store.GetNotifyChannel(ctx, channelID)
	if err != nil {
		if errors.Is(err, ErrUpMonNotifyNotFound) {
			return nil
		}
		return err
	}
	occurred := r.AttemptedAt
	if occurred.IsZero() {
		occurred = s.now()
	}
	dayBucket := occurred.Format("2006-01-02")

	rules, err := s.Store.ListNotifyRules(ctx)
	if err != nil {
		return err
	}
	th := upMonNotifyThresholdsFor(rules, channelID)

	// 低余额：只在余额成功读到且低于渠道阈值时触发。
	if r.Balance != nil && r.Balance.Balance != nil && ch.BalanceThresholdText != "" {
		if threshold, err := strconv.ParseFloat(strings.TrimSpace(ch.BalanceThresholdText), 64); err == nil && threshold > 0 {
			if *r.Balance.Balance < threshold {
				currency := strings.TrimSpace(r.Balance.Currency)
				if currency != "" {
					currency = " " + currency
				}
				reason := fmt.Sprintf("当前余额 %s%s，低于阈值 %s%s", upMonNotifyTrimFloat(*r.Balance.Balance), currency, upMonNotifyTrimFloat(threshold), currency)
				dedup := fmt.Sprintf("%s:%s", UpMonNotifyEventBalanceLow, dayBucket)
				if th.BalanceCooldown > 0 {
					bucket := occurred.UTC().Unix() / int64(th.BalanceCooldown/time.Second)
					dedup = fmt.Sprintf("%s:cd:%d", UpMonNotifyEventBalanceLow, bucket)
				}
				if err := s.upMonNotifyEmitSimple(ctx, channelID, ch, r, UpMonNotifyEventBalanceLow,
					dedup, ch.Name+" 余额不足", reason, "warning", nil, summary); err != nil {
					return err
				}
			}
		}
	}

	// 倍率变化：只对"上次已记录基准倍率且本次有效倍率不同"的分组发事件，
	// 首次观察（无历史值）不算变化，避免初次接入就轰炸。
	if r.Rates != nil && r.RatesError == "" {
		keys := r.KeyGroupSet()
		for _, g := range r.Rates.Groups {
			// The refresh transaction stores history first. Reading the group here
			// would compare its new value with itself and suppress every alert.
			if g.EffectiveRate == nil || g.PreviousEffectiveRate == nil || g.ChangeDedupKey == "" {
				continue
			}
			key := upMonNotifyGroupStableKey(g)
			if ch.OnlyCreatedKeyGroups && keys != nil && !keys[key] {
				continue
			}
			oldRate := *g.PreviousEffectiveRate
			newRate := *g.EffectiveRate
			if upMonNotifySameRate(oldRate, newRate) {
				continue
			}
			if oldRate > 0 && th.MinChangePct > 0 {
				delta := (newRate - oldRate) / oldRate * 100
				if delta < 0 {
					delta = -delta
				}
				if delta < th.MinChangePct {
					continue
				}
			}
			reason := fmt.Sprintf("分组 %s 倍率由 %s 变为 %s", g.Name, upMonNotifyTrimFloat(oldRate), upMonNotifyTrimFloat(newRate))
			dedup := g.ChangeDedupKey
			groupNames := map[string]bool{key: true}
			if err := s.upMonNotifyEmitSimple(ctx, channelID, ch, r, UpMonNotifyEventRateChanged,
				dedup, ch.Name+" 分组倍率变化", reason, "warning", groupNames, summary); err != nil {
				return err
			}
		}
	}

	// 公告：按 source_key 去重；已导入过的公告在 upmon_events 中已有同键事件，
	// 因此导入/启用/重启都不会回放旧公告。
	if len(r.Announcements) > 0 && !ch.IgnoreAnnouncements {
		for _, a := range r.Announcements {
			title := strings.TrimSpace(a.Title)
			if title == "" {
				title = strings.TrimSpace(a.Content)
			}
			if title == "" {
				continue
			}
			key := strings.TrimSpace(a.SourceKey)
			if key == "" {
				sum := sha256.Sum256([]byte(title + "\x00" + a.Content))
				key = "h:" + hex.EncodeToString(sum[:8])
			}
			dedup := "announcement:" + key
			vars := s.upMonNotifyTemplateVars(ch, r, occurred, "")
			vars["announcement_title"] = upMonNotifyLimitText(upMonNotifyMailInlineWithSecrets(a.Title, r.upMonNotifySecrets()), upMonNotifyMaxSubjectRunes, "…")
			vars["announcement_body"] = upMonNotifyAnnouncementText(a.Content, r.upMonNotifySecrets())
			if a.PublishedAt != nil && !a.PublishedAt.IsZero() {
				vars["announcement_published_at"] = upMonNotifyDisplayTime(*a.PublishedAt)
			}
			if a.SourceUpdatedAt != nil && !a.SourceUpdatedAt.IsZero() {
				vars["announcement_updated_at"] = upMonNotifyDisplayTime(*a.SourceUpdatedAt)
			}
			if err := s.upMonNotifyEmit(ctx, channelID, UpMonNotifyEventAnnouncement, dedup,
				upMonNotifyMailInlineWithSecrets(ch.Name, r.upMonNotifySecrets())+" 上游公告", "info", nil, occurred, vars, summary); err != nil {
				return err
			}
		}
	}

	// 订阅阈值/到期：只在渠道启用订阅且规则配置了阈值时判定。
	// UpMonSubscriptionWindow.Percentage 是已用百分比，剩余百分比 = 100 - 已用。
	if ch.SubscriptionEnabled && len(r.Subscriptions) > 0 {
		for _, sub := range r.Subscriptions {
			subKey := upMonNotifySubscriptionKey(sub)
			if th.DailyRemainingPct > 0 {
				if w := sub.Daily; w != nil && w.LimitUSD > 0 {
					remaining := upMonNotifyRemainingPct(w)
					if remaining <= th.DailyRemainingPct {
						dedup := fmt.Sprintf("%s:%s:%s", UpMonNotifyEventSubDailyLow, subKey, upMonNotifyWindowKey(w, dayBucket))
						reason := upMonNotifySubscriptionReason(sub, "每日", w, remaining, th.DailyRemainingPct)
						if err := s.upMonNotifyEmitSimple(ctx, channelID, ch, r, UpMonNotifyEventSubDailyLow,
							dedup, ch.Name+" 订阅每日剩余额度不足", reason, "warning", nil, summary); err != nil {
							return err
						}
					}
				}
			}
			if th.WeeklyRemainingPct > 0 {
				if w := sub.Weekly; w != nil && w.LimitUSD > 0 {
					remaining := upMonNotifyRemainingPct(w)
					if remaining <= th.WeeklyRemainingPct {
						dedup := fmt.Sprintf("%s:%s:%s", UpMonNotifyEventSubWeeklyLow, subKey, upMonNotifyWindowKey(w, dayBucket))
						reason := upMonNotifySubscriptionReason(sub, "每周", w, remaining, th.WeeklyRemainingPct)
						if err := s.upMonNotifyEmitSimple(ctx, channelID, ch, r, UpMonNotifyEventSubWeeklyLow,
							dedup, ch.Name+" 订阅每周剩余额度不足", reason, "warning", nil, summary); err != nil {
							return err
						}
					}
				}
			}
			if th.MonthlyRemainingPct > 0 {
				if w := sub.Monthly; w != nil && w.LimitUSD > 0 {
					remaining := upMonNotifyRemainingPct(w)
					if remaining <= th.MonthlyRemainingPct {
						dedup := fmt.Sprintf("%s:%s:%s", UpMonNotifyEventSubMonthlyLow, subKey, upMonNotifyWindowKey(w, dayBucket))
						reason := upMonNotifySubscriptionReason(sub, "每月", w, remaining, th.MonthlyRemainingPct)
						if err := s.upMonNotifyEmitSimple(ctx, channelID, ch, r, UpMonNotifyEventSubMonthlyLow,
							dedup, ch.Name+" 订阅每月剩余额度不足", reason, "warning", nil, summary); err != nil {
							return err
						}
					}
				}
			}
			if th.ExpiryHours > 0 && sub.ExpiresAt != nil && !sub.ExpiresAt.IsZero() {
				remaining := sub.ExpiresAt.Sub(occurred)
				if remaining <= time.Duration(th.ExpiryHours*float64(time.Hour)) {
					dedup := fmt.Sprintf("%s:%s:%s", UpMonNotifyEventSubExpiring, subKey, sub.ExpiresAt.UTC().Format(time.RFC3339))
					status := "将于"
					if remaining <= 0 {
						status = "已于"
					}
					reason := fmt.Sprintf("订阅 %s %s %s 到期", upMonNotifySubscriptionName(sub), status, upMonNotifyDisplayTime(*sub.ExpiresAt))
					if err := s.upMonNotifyEmitSimple(ctx, channelID, ch, r, UpMonNotifyEventSubExpiring,
						dedup, ch.Name+" 订阅即将到期", reason, "warning", nil, summary); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// upMonNotifyGroupStableKey 与存储层 upmonGroupStableKey 保持同一键格式，
// 规则里的 groups 引用的是本渠道稳定键，绝不跨渠道按组名扩大命中。
func upMonNotifyGroupStableKey(g UpMonGroupRate) string {
	if g.RemoteGroupID > 0 {
		return fmt.Sprintf("rid:%d", g.RemoteGroupID)
	}
	return "name:" + g.Name
}

func upMonNotifySameRate(a, b float64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d < 1e-9
}

func upMonNotifyTrimFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func upMonNotifySubscriptionKey(sub UpMonSubscriptionUsage) string {
	if sub.GroupID > 0 {
		return fmt.Sprintf("g:%d", sub.GroupID)
	}
	if sub.ID > 0 {
		return fmt.Sprintf("s:%d", sub.ID)
	}
	return "g:0"
}

func upMonNotifySubscriptionName(sub UpMonSubscriptionUsage) string {
	if n := strings.TrimSpace(sub.GroupName); n != "" {
		return n
	}
	if sub.GroupID > 0 {
		return fmt.Sprintf("分组 %d", sub.GroupID)
	}
	return fmt.Sprintf("订阅 %d", sub.ID)
}

// upMonNotifyRemainingPct 把"已用百分比"换算成剩余百分比并夹到 [0,100]。
func upMonNotifyRemainingPct(w *UpMonSubscriptionWindow) float64 {
	remaining := 100 - w.Percentage
	if remaining < 0 {
		remaining = 0
	}
	if remaining > 100 {
		remaining = 100
	}
	return remaining
}

func upMonNotifyWindowKey(w *UpMonSubscriptionWindow, dayBucket string) string {
	if w.ResetsAt != nil && !w.ResetsAt.IsZero() {
		return w.ResetsAt.UTC().Format(time.RFC3339)
	}
	if w.WindowStart != nil && !w.WindowStart.IsZero() {
		return w.WindowStart.UTC().Format(time.RFC3339)
	}
	return dayBucket
}

func upMonNotifySubscriptionReason(sub UpMonSubscriptionUsage, label string, w *UpMonSubscriptionWindow, remaining, threshold float64) string {
	reason := fmt.Sprintf("订阅 %s（%s）已用 $%.4f / $%.4f，剩余 $%.4f（%.1f%%），提醒阈值 %.1f%%",
		upMonNotifySubscriptionName(sub), label, w.UsedUSD, w.LimitUSD, w.RemainingUSD, remaining, threshold)
	if w.ResetsAt != nil && !w.ResetsAt.IsZero() {
		reason += "，重置时间 " + upMonNotifyDisplayTime(*w.ResetsAt)
	}
	return reason
}

// upMonNotifyThresholds 是从命中该渠道的规则里汇总出来的告警阈值。
// 未配置（0）表示该类事件不启用，与参考实现"阈值 > 0 才判定"一致。
type upMonNotifyThresholds struct {
	DailyRemainingPct   float64
	WeeklyRemainingPct  float64
	MonthlyRemainingPct float64
	ExpiryHours         float64
	MinChangePct        float64
	BalanceCooldown     time.Duration
}

// upMonNotifyThresholdsFor 汇总覆盖该渠道的启用规则的阈值（取最大阈值，避免漏报）。
func upMonNotifyThresholdsFor(rules []UpMonNotifyRule, channelID int64) upMonNotifyThresholds {
	var out upMonNotifyThresholds
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		if rule.Source == "local" && rule.SourceKey == "login_failed_shared" {
			continue
		}
		if len(rule.ChannelIDs) > 0 {
			hit := false
			for _, id := range rule.ChannelIDs {
				if id == channelID {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		if len(rule.Thresholds) == 0 {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal(rule.Thresholds, &raw); err != nil {
			continue
		}
		num := func(key string) float64 {
			v, ok := raw[key]
			if !ok || v == nil {
				return 0
			}
			switch t := v.(type) {
			case float64:
				return t
			case string:
				f, _ := strconv.ParseFloat(strings.TrimSpace(t), 64)
				return f
			default:
				return 0
			}
		}
		if v := num("subscription_daily_remaining_percent"); v > out.DailyRemainingPct {
			out.DailyRemainingPct = v
		}
		if v := num("subscription_weekly_remaining_percent"); v > out.WeeklyRemainingPct {
			out.WeeklyRemainingPct = v
		}
		if v := num("subscription_monthly_remaining_percent"); v > out.MonthlyRemainingPct {
			out.MonthlyRemainingPct = v
		}
		if v := num("subscription_expiry_hours"); v > out.ExpiryHours {
			out.ExpiryHours = v
		}
		if v := num("min_rate_change_percent"); v > out.MinChangePct {
			out.MinChangePct = v
		}
		if v := num("balance_low_cooldown_minutes"); v > 0 {
			d := time.Duration(v * float64(time.Minute))
			if d > out.BalanceCooldown {
				out.BalanceCooldown = d
			}
		}
	}
	return out
}

func (s *UpMonNotifyService) upMonNotifyEmitSimple(ctx context.Context, channelID int64, ch *UpMonNotifyChannel, r *UpMonRefreshResult, event, dedup, summary, reason, severity string, groupNames map[string]bool, out *UpMonNotifyCycleSummary) error {
	occurred := r.AttemptedAt
	if occurred.IsZero() {
		occurred = s.now()
	}
	vars := s.upMonNotifyTemplateVars(ch, r, occurred, reason)
	return s.upMonNotifyEmit(ctx, channelID, event, dedup, upMonNotifyMailInlineWithSecrets(summary, r.upMonNotifySecrets()), severity, groupNames, occurred, vars, out)
}

func (s *UpMonNotifyService) upMonNotifyEmit(ctx context.Context, channelID int64, event, dedup, summary, severity string, groupNames map[string]bool, occurred time.Time, vars map[string]any, out *UpMonNotifyCycleSummary) error {
	recipients, err := s.upMonNotifyResolveRecipients(ctx, event, channelID, groupNames)
	if err != nil {
		return err
	}
	deliveryStatus := "enqueued"
	payload := map[string]any{
		"reason":          vars["reason"],
		"attempted_at":    occurred.UTC().Format(time.RFC3339),
		"recipients":      len(recipients),
		"delivery_status": deliveryStatus,
	}
	if event == UpMonNotifyEventAnnouncement {
		// Fallback for manually supplied results without a refresh-history row.
		payload["title"] = vars["announcement_title"]
		payload["content"] = vars["announcement_body"]
	}
	if len(recipients) == 0 {
		// 没有收件人：事件照常落库并标未送达（N04），不静默吞掉。
		payload["delivery_status"] = upMonUndeliveredNoRecipients
	}
	notification := UpMonNotifyEvent{
		ChannelID:  channelID,
		DedupKey:   dedup,
		EventType:  event,
		OccurredAt: occurred,
		Summary:    summary,
		Payload:    payload,
		Severity:   severity,
	}
	if event == UpMonNotifyEventAnnouncement {
		notification.AnnouncementSnapshot = map[string]any{}
		for _, key := range []string{"announcement_title", "announcement_body", "announcement_published_at", "announcement_updated_at"} {
			if value, ok := vars[key]; ok {
				notification.AnnouncementSnapshot[key] = value
			}
		}
	}
	eventID, created, enqueued, err := s.Store.EnqueueNotifyEvent(ctx, notification, s.upMonNotifyDrafts(recipients, vars))
	if err != nil {
		return err
	}
	if created {
		out.EventsCreated++
		out.MailsEnqueued += enqueued
	} else if enqueued > 0 {
		// 同周期补齐收件人后的补投：不算新事件，但要如实计入投递数。
		out.MailsBackfilled += enqueued
		out.MailsEnqueued += enqueued
	} else {
		out.Deduped++
	}
	if len(recipients) == 0 && enqueued == 0 {
		out.Undelivered++
		if created {
			out.UndeliveredEventIDs = append(out.UndeliveredEventIDs, eventID)
		}
	}
	return nil
}

// upMonNotifyDrafts 把收件人列表展开为投递草稿（每个收件人一行）。
func (s *UpMonNotifyService) upMonNotifyDrafts(recipients []string, vars map[string]any) []UpMonNotifyMailDraft {
	drafts := make([]UpMonNotifyMailDraft, 0, len(recipients))
	for _, to := range recipients {
		drafts = append(drafts, UpMonNotifyMailDraft{
			Recipient:    to,
			TemplateVars: vars,
			MaxAttempts:  UpMonNotifyDefaultMaxAttempts,
		})
	}
	return drafts
}

// upMonNotifyTemplateVars 只放"人看得见且可安全落库"的字段：
// 渠道展示名、脱敏账号、时间、原因、本站入口。
func (s *UpMonNotifyService) upMonNotifyTemplateVars(ch *UpMonNotifyChannel, r *UpMonRefreshResult, occurred time.Time, reason string) map[string]any {
	name := strings.TrimSpace(ch.DisplayName)
	if name == "" {
		name = strings.TrimSpace(ch.Name)
	}
	username := strings.TrimSpace(ch.Username)
	if len([]rune(username)) > upMonNotifyMaxAccountDisplaySize {
		username = string([]rune(username)[:upMonNotifyMaxAccountDisplaySize]) + "…"
	}
	return map[string]any{
		"channel_id":         ch.ID,
		"channel_name":       upMonNotifyMailInlineWithSecrets(name, r.upMonNotifySecrets()),
		"channel_type":       upMonNotifyMailInlineWithSecrets(ch.Type, r.upMonNotifySecrets()),
		"account_masked":     upMonNotifyMaskAccount(username),
		"occurred_at":        upMonNotifyDisplayTime(occurred),
		"reason":             upMonNotifyMailInlineWithSecrets(reason, r.upMonNotifySecrets()),
		"console_url":        upMonNotifyConsoleURL(s.SiteURL),
		"session_error_kind": string(r.SessionErrorKind),
	}
}

// upMonNotifyMaskAccount 脱敏账号：只留首尾各 1 字符，中间固定星号。
func upMonNotifyMaskAccount(in string) string {
	trimmed := strings.TrimSpace(in)
	if trimmed == "" {
		return ""
	}
	runes := []rune(trimmed)
	if len(runes) <= 2 {
		return string(runes[0]) + "***"
	}
	return string(runes[0]) + "***" + string(runes[len(runes)-1])
}

// ---------------------------------------------------------------------------
// 投递：事务后、逐收件人
// ---------------------------------------------------------------------------

// DeliverDue 领取到期投递行并逐个收件人发信。
//
// 单收件人失败只影响它自己的行（重试或判死），已成功的其他收件人不受影响，
// 因此"部分收件人失败重试"不会重复打扰已经收到的地址。
func (s *UpMonNotifyService) DeliverDue(ctx context.Context) (UpMonNotifyDeliverySummary, error) {
	var out UpMonNotifyDeliverySummary
	if s == nil || s.Store == nil {
		return out, errors.New("upmon notify: store is not configured")
	}
	rows, err := s.Store.ClaimDueNotifyMail(ctx, s.owner(), s.batchSize(), s.leaseTTL(), s.now())
	if err != nil {
		return out, err
	}
	out.Claimed = len(rows)
	for _, m := range rows {
		if s.Mailer == nil {
			out.NoMailer++
			// 没有发信能力时如实标未送达，监控本身仍可用；下轮重试。
			next := s.now().Add(s.retryBackoff())
			_ = s.Store.MarkNotifyMailResult(ctx, m.ID, s.owner(), false, ErrUpMonNotifyEmailNotConfig.Error(), &next)
			out.Failed++
			continue
		}
		subject, body := s.upMonNotifyRender(m)
		sendErr := s.Mailer.SendEmail(ctx, m.Recipient, subject, body)
		if sendErr == nil {
			if err := s.Store.MarkNotifyMailResult(ctx, m.ID, s.owner(), true, "", nil); err != nil {
				return out, err
			}
			out.Sent++
			continue
		}
		next := s.now().Add(s.retryBackoff())
		text := upMonNotifySanitizeText(sendErr.Error())
		if err := s.Store.MarkNotifyMailResult(ctx, m.ID, s.owner(), false, text, &next); err != nil {
			return out, err
		}
		out.Failed++
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 投递循环：upmon_mail_outbox 的唯一定时消费者
// ---------------------------------------------------------------------------
//
// 刷新写入事件与待投递行在事务里提交，发信发生在事务之外。因此必须有一个
// 独立于刷新轮次的定时消费者：刷新失败、调度停止、进程重启后补发，都不会
// 丢掉已经落库的告警。这是 upmon_mail_outbox 的全进程唯一消费者入口——
// 刷新侧（UpMonScheduler.OnCycle / UpMonRefreshResultsHook / 手动刷新）
// 只调 OnRefreshResults 写事件与箱子，不直接发信，避免同一行被两处消费。
//
// 租约语义：ClaimDueNotifyMail 按 owner 认领并设租约，多实例下同一行只会被
// 一个实例领到；本实例崩了租约到期后由另一实例接手重试。

// defaultDeliverInterval 是箱子轮询间隔（无到期行时只是几条索引查询）。
const defaultDeliverInterval = 30 * time.Second

func (s *UpMonNotifyService) deliverInterval() time.Duration {
	if s != nil && s.deliverEvery > 0 {
		return s.deliverEvery
	}
	return defaultDeliverInterval
}

// SetDeliverInterval 设置轮询间隔（测试用；<=0 回到默认 30s）。
func (s *UpMonNotifyService) SetDeliverInterval(d time.Duration) {
	if s == nil {
		return
	}
	s.deliverMu.Lock()
	s.deliverEvery = d
	s.deliverMu.Unlock()
}

// StartDelivery 启动箱子投递循环；重复调用无副作用。
func (s *UpMonNotifyService) StartDelivery(parent context.Context) {
	if s == nil || s.Store == nil {
		return
	}
	s.deliverMu.Lock()
	if s.deliverRunning {
		s.deliverMu.Unlock()
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	s.deliverCancel = cancel
	s.deliverDone = done
	s.deliverRunning = true
	interval := s.deliverInterval()
	s.deliverMu.Unlock()

	go s.deliveryLoop(ctx, done, interval)
}

func (s *UpMonNotifyService) deliveryLoop(ctx context.Context, done chan struct{}, interval time.Duration) {
	defer close(done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			// 投递失败不能把循环打死：记录后等下一轮重试。
			if _, err := s.DeliverDue(ctx); err != nil {
				slog.Warn("upstream_monitor_notify_deliver_failed", "err", upMonNotifySanitizeText(err.Error()))
			}
		}
	}
}

// StopDelivery 停止投递循环并等待当前轮次退出；幂等。
func (s *UpMonNotifyService) StopDelivery() {
	if s == nil {
		return
	}
	s.deliverMu.Lock()
	if !s.deliverRunning {
		s.deliverMu.Unlock()
		return
	}
	cancel := s.deliverCancel
	done := s.deliverDone
	s.deliverRunning = false
	s.deliverCancel = nil
	s.deliverDone = nil
	s.deliverMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// DeliveryRunning 返回投递循环是否在跑。
func (s *UpMonNotifyService) DeliveryRunning() bool {
	if s == nil {
		return false
	}
	s.deliverMu.Lock()
	defer s.deliverMu.Unlock()
	return s.deliverRunning
}

// ---------------------------------------------------------------------------
// 只读视图
// ---------------------------------------------------------------------------

// UpMonNotifySettingsView 是 GET /api/v1/admin/settings/upstream-monitor-email 的响应。
type UpMonNotifySettingsView struct {
	CollectionVersion string                `json:"collection_version"`
	SupportedEvents   []string              `json:"supported_events"`
	MailType          string                `json:"mail_type"`
	SharedRecipients  []string              `json:"shared_recipients"`
	SharedMasked      []string              `json:"shared_recipients_masked"`
	Rules             []UpMonNotifyRuleView `json:"rules"`
	// DeliveryStatus 是本子资源唯一的状态读数（N04）：全部取自真实库，
	// 供 UI 显示「没有收件人未送达」与「没有 SMTP / 投递重试中未送达」。
	DeliveryStatus UpMonNotifyDeliveryStatusView `json:"delivery_status"`
}

// UpMonNotifyDeliveryStatusView 是 upmon_mail_outbox 与未送达事件的脱敏状态读数。
//
//   - Undelivered：事件已落库但没有任何收件人（upmon_events.payload.delivery_status
//     = undelivered_no_recipients 且没有 outbox 行）的条数，附事件 id；
//   - Pending / Dead / Sent：outbox 各状态行数（pending 可能是无 SMTP、也可能只是
//     等待下一轮投递）；
//   - LastError：未送达行（pending / dead）中时间最近一条的脱敏 last_error，
//     没有任何未送达行或上次投递成功时为 ""。
//
// 不包含明文收件人、SMTP 凭据或邮件正文；收件人如需展示请用共享地址的脱敏字段。
type UpMonNotifyDeliveryStatusView struct {
	State               string  `json:"state"`
	Undelivered         int     `json:"undelivered"`
	UndeliveredEventIDs []int64 `json:"undelivered_event_ids"`
	Pending             int     `json:"pending"`
	Dead                int     `json:"dead"`
	Sent                int     `json:"sent"`
	LastError           string  `json:"last_error"`
}

// UpMonNotifyRuleView 是规则的单条脱敏视图。
type UpMonNotifyRuleView struct {
	ID             int64           `json:"id"`
	Name           string          `json:"name"`
	Recipients     []string        `json:"recipients_masked"`
	RecipientCount int             `json:"recipient_count"`
	Mode           string          `json:"mode"`
	Groups         []string        `json:"groups"`
	Events         []string        `json:"events"`
	Thresholds     json.RawMessage `json:"thresholds"`
	Enabled        bool            `json:"enabled"`
	ChannelIDs     []int64         `json:"channel_ids"`
	Source         string          `json:"source"`
	Revision       int64           `json:"revision"`
}

// UpMonNotifyCycleSummary / UpMonNotifyDeliverySummary 是自测与回读用的计数。
type UpMonNotifyCycleSummary struct {
	Adopted        int `json:"adopted"`
	Skipped        int `json:"skipped"`
	Deduped        int `json:"deduped"`
	NonLoginErrors int `json:"non_login_errors"`
	EventsCreated  int `json:"events_created"`
	MailsEnqueued  int `json:"mails_enqueued"`
	Recovered      int `json:"recovered"`
	// Undelivered 是「事件已落库但没有任何收件人」的条数：这些事件在 upmon_events
	// 里以 delivery_status=undelivered_no_recipients 标记，界面可据此显示未送达。
	Undelivered         int     `json:"undelivered"`
	UndeliveredEventIDs []int64 `json:"undelivered_event_ids,omitempty"`
	// MailsBackfilled 是同故障周期补齐收件人后补投的投递行数。
	MailsBackfilled int `json:"mails_backfilled"`
}

type UpMonNotifyDeliverySummary struct {
	Claimed  int `json:"claimed"`
	Sent     int `json:"sent"`
	Failed   int `json:"failed"`
	NoMailer int `json:"no_mailer"`
}

// ErrUpMonNotifyNotFound 表示规则引用的渠道/组已不存在（包内哨兵，不反向依赖 repository）。
var ErrUpMonNotifyNotFound = errors.New("upmon notify: not found")

// UpMonRuleCollectionVersion includes the shared recipient row even when it
// is hidden in the UI. Changes in deliveries do not invalidate an editor.
func UpMonRuleCollectionVersion(rules []UpMonNotifyRule) string {
	versions := make([]string, 0, len(rules))
	for _, rule := range rules {
		versions = append(versions, fmt.Sprintf("%d:%d", rule.ID, rule.Revision))
	}
	sort.Strings(versions)
	sum := sha256.Sum256([]byte(strings.Join(versions, ",")))
	return hex.EncodeToString(sum[:])
}
