package service

import (
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	streamhtml "golang.org/x/net/html"
)

const (
	upMonNotifyMaxAnnouncementRunes = 12_000
	upMonNotifyRedacted             = "[已脱敏]"
)

var (
	upMonNotifyMailTZ                = time.FixedZone("UTC+8", 8*3600)
	upMonNotifyMailEmail             = regexp.MustCompile("[\\pL\\pN.!#$%&'*+/=?^_\x60{|}~-]+@[\\pL\\pN-]+(?:\\.[\\pL\\pN-]+)*")
	upMonNotifyMailURL               = regexp.MustCompile(`(?i)(?:https?://|ftp://|mailto:|www\.)[^\s<>"'，。；、）】]+`)
	upMonNotifyMailHeaders           = regexp.MustCompile(`(?im)\b(?:authorization|set[-_ ]?cookie|cookie)["']?\s*[:=：][^\n]*`)
	upMonNotifyMailCredentials       = regexp.MustCompile(`(?i)\b(?:password|passwd|pwd|(?:access|refresh|id|session|csrf)[-_ ]?token|token|apikey|(?:x[-_ ]?)?api[-_ ]?key|client[-_ ]?secret|private[-_ ]?key|secret|session(?:id)?)\b["']?[ \t]*[:=：]\s*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;&，。；、）】]+)`)
	upMonNotifyMailChineseSecrets    = regexp.MustCompile(`(?:密码|口令|令牌|密钥)[ \t]*[:=：]\s*[^\s,;&，。；、）】]+`)
	upMonNotifyMailBearer            = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	upMonNotifyMailShortKey          = regexp.MustCompile(`\bsk-[A-Za-z0-9._~+/-]{6,}\b`)
	upMonNotifyMarkdownHeading       = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+(.+?)[ \t]*#*$`)
	upMonNotifyMarkdownList          = regexp.MustCompile(`^\s*[-+*][ \t]+`)
	upMonNotifyMarkdownOrderedList   = regexp.MustCompile(`^([0-9]{1,9})[.)][ \t]+(.+)$`)
	upMonNotifyMarkdownLink          = regexp.MustCompile(`!?\[([^\[\]\n]*)\]\((?:[^()\n]|\([^()\n]*\))*\)`)
	upMonNotifyMarkdownReferenceLink = regexp.MustCompile(`!?\[([^\[\]\n]*)\]\[[^\[\]\n]*\]`)
	upMonNotifyMarkdownReference     = regexp.MustCompile(`(?m)^ {0,3}\[[^\[\]\n]+\]:[^\n]*(?:\n|$)`)
	upMonNotifyMarkdownEmphasis      = regexp.MustCompile("\\*\\*([^*\\n]+)\\*\\*|__([^_\\n]+)__|~~([^~\\n]+)~~|\\*([^*\\n]+)\\*|\x60([^\x60\\n]+)\x60")
	upMonNotifyMarkdownFence         = regexp.MustCompile("^ {0,3}(?:\x60{3,}|~{3,}).*$")
	upMonNotifyMarkdownSeparator     = regexp.MustCompile(`^ {0,3}(?:-{3,}|={3,}|\*{3,})$`)
)

func upMonNotifyDisplayTime(t time.Time) string {
	return t.In(upMonNotifyMailTZ).Format("2006-01-02 15:04:05") + " (UTC+8)"
}

func upMonNotifyConsoleURL(site string) string {
	return upMonNotifySafeConsoleURL(strings.TrimRight(strings.TrimSpace(site), "/") + "/admin/upstream-monitor")
}

func upMonNotifySafeConsoleURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Scheme != "https" && u.Scheme != "http") || !strings.HasSuffix(u.Path, "/admin/upstream-monitor") || strings.Contains(u.Path, "@") {
		return ""
	}
	return u.String()
}

func upMonNotifyLimitText(text string, limit int, suffix string) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return strings.TrimSpace(string(runes[:limit])) + suffix
}

func upMonNotifySessionSecrets(session *UpMonSession) []string {
	if session == nil {
		return nil
	}
	secrets := []string{session.AccessToken, session.RefreshToken, session.Cookie}
	for _, cookie := range strings.Split(session.Cookie, ";") {
		if _, value, ok := strings.Cut(cookie, "="); ok {
			secrets = append(secrets, strings.TrimSpace(value))
		}
	}
	return secrets
}

func (r *UpMonRefreshResult) upMonNotifySecrets() []string {
	if r.notifySecrets != nil {
		return r.notifySecrets
	}
	return upMonNotifySessionSecrets(r.Session)
}

func upMonNotifyNormalizeMailText(text string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return -1
		}
		return r
	}, strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"))
}

func upMonNotifyRedactMailText(text string, secrets []string) string {
	text = upMonNotifyNormalizeMailText(text)
	for _, secret := range secrets {
		if secret := upMonNotifyNormalizeMailText(secret); secret != "" {
			text = strings.ReplaceAll(text, secret, upMonNotifyRedacted)
		}
	}
	text = upMonNotifyMailURL.ReplaceAllString(text, "[链接已省略]")
	text = upMonNotifyMailHeaders.ReplaceAllString(text, upMonNotifyRedacted)
	text = upMonNotifyMailCredentials.ReplaceAllString(text, upMonNotifyRedacted)
	text = upMonNotifyMailChineseSecrets.ReplaceAllString(text, upMonNotifyRedacted)
	text = upMonNotifyMailBearer.ReplaceAllString(text, upMonNotifyRedacted)
	text = upMonNotifyMailShortKey.ReplaceAllString(text, upMonNotifyRedacted)
	text = upMonNotifyMailEmail.ReplaceAllString(text, upMonNotifyRedacted)
	return redactContentModerationSecrets(text)
}

func upMonNotifyMailInlineWithSecrets(raw string, secrets []string) string {
	return strings.Join(strings.Fields(upMonNotifyRedactMailText(upMonNotifyHTMLText(raw), secrets)), " ")
}

// Only visible text is extracted. HTML attributes, comments and non-content
// elements never enter the template. Inline elements do not break redaction of
// credentials and addresses split across markup.
func upMonNotifyHTMLText(raw string) string {
	var text strings.Builder
	z := streamhtml.NewTokenizer(strings.NewReader(raw))
	var hidden string
	hiddenDepth := 0
	for {
		token := z.Next()
		switch token {
		case streamhtml.ErrorToken:
			return text.String()
		case streamhtml.TextToken:
			if hidden == "" {
				_, _ = text.Write(z.Text())
			}
		case streamhtml.StartTagToken, streamhtml.SelfClosingTagToken, streamhtml.EndTagToken:
			tag, _ := z.TagName()
			name := string(tag)
			if hidden != "" {
				if name == hidden {
					switch token {
					case streamhtml.StartTagToken:
						hiddenDepth++
					case streamhtml.EndTagToken:
						hiddenDepth--
						if hiddenDepth == 0 {
							hidden = ""
						}
					}
				}
				continue
			}
			switch name {
			case "script", "style", "iframe", "object", "template", "textarea", "svg", "math", "noscript", "head":
				if token == streamhtml.StartTagToken {
					hidden = name
					hiddenDepth = 1
				}
			case "p", "div", "section", "article", "ul", "ol", "pre", "table", "blockquote", "h1", "h2", "h3", "h4", "h5", "h6":
				_, _ = text.WriteString("\n\n")
			case "li":
				if token == streamhtml.StartTagToken {
					_, _ = text.WriteString("\n• ")
				}
			case "br", "hr", "tr":
				_ = text.WriteByte('\n')
			case "td", "th":
				if token == streamhtml.EndTagToken {
					_, _ = text.WriteString("  ")
				}
			}
		}
	}
}

func upMonNotifyAnnouncementText(raw string, secrets []string) string {
	text := upMonNotifyHTMLText(raw)
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	text = upMonNotifyMarkdownReference.ReplaceAllString(text, "")
	text = upMonNotifyMarkdownLink.ReplaceAllString(text, "${1}")
	text = upMonNotifyMarkdownReferenceLink.ReplaceAllString(text, "${1}")
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if upMonNotifyMarkdownFence.MatchString(line) || upMonNotifyMarkdownSeparator.MatchString(line) {
			lines = append(lines, "")
			continue
		}
		line = upMonNotifyMarkdownHeading.ReplaceAllString(line, "${1}")
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "> "))
		line = upMonNotifyMarkdownList.ReplaceAllString(line, "• ")
		line = upMonNotifyMarkdownEmphasis.ReplaceAllString(line, "${1}${2}${3}${4}${5}")
		lines = append(lines, line)
	}
	return upMonNotifyLimitText(upMonNotifyRedactMailText(strings.Join(lines, "\n"), secrets), upMonNotifyMaxAnnouncementRunes, "…\n\n公告正文较长，邮件仅展示前 12,000 字。")
}

func upMonNotifyMailVar(m UpMonNotifyMail, key string) string {
	v, _ := m.TemplateVars[key].(string)
	return v
}

func (s *UpMonNotifyService) upMonNotifyRender(m UpMonNotifyMail) (string, string) {
	get := func(key string) string {
		// Snapshots already contain visible text. Interpret it as HTML only at
		// the input boundary so literal angle brackets survive the round trip.
		return strings.Join(strings.Fields(upMonNotifyRedactMailText(upMonNotifyMailVar(m, key), nil)), " ")
	}
	name := get("channel_name")
	if name == "" {
		name = fmt.Sprintf("渠道 %d", m.ChannelID)
	}
	labels := map[string]string{
		UpMonNotifyEventLoginFailed:    "上游账号登录失败",
		UpMonNotifyEventLoginRecovered: "上游账号登录已恢复",
		UpMonNotifyEventBalanceLow:     "上游余额不足",
		UpMonNotifyEventRateChanged:    "上游分组倍率变化",
		UpMonNotifyEventAnnouncement:   "上游新公告",
		UpMonNotifyEventSubDailyLow:    "上游订阅每日剩余额度不足",
		UpMonNotifyEventSubWeeklyLow:   "上游订阅每周剩余额度不足",
		UpMonNotifyEventSubMonthlyLow:  "上游订阅每月剩余额度不足",
		UpMonNotifyEventSubExpiring:    "上游订阅到期提醒",
	}
	label := labels[m.TemplateKey]
	if label == "" {
		label = "上游监控告警"
	}
	var announcementTitle, announcementBody, publishedAt, updatedAt string
	if m.TemplateKey == UpMonNotifyEventAnnouncement {
		announcementTitle = get("announcement_title")
		announcementBody = upMonNotifyRedactMailText(upMonNotifyMailVar(m, "announcement_body"), nil)
		publishedAt = get("announcement_published_at")
		updatedAt = get("announcement_updated_at")
	}

	subject := upMonNotifyLimitText(name, 80, "…") + " " + label
	if m.TemplateKey == UpMonNotifyEventAnnouncement && announcementTitle != "" {
		subject += "｜" + announcementTitle
	}
	subject = upMonNotifyLimitText(subject, upMonNotifyMaxSubjectRunes, "")
	reason := get("reason")
	timeLabel := "检测时间"
	switch m.TemplateKey {
	case UpMonNotifyEventAnnouncement:
		reason = ""
		if strings.TrimSpace(announcementBody) == "" {
			announcementBody = "该公告没有可显示的正文。"
			if _, hasSnapshot := m.TemplateVars["announcement_body"]; !hasSnapshot {
				announcementBody = "这条历史通知未保存公告正文。"
			}
		}
	case UpMonNotifyEventLoginRecovered:
		timeLabel = "恢复时间"
		if reason == "" {
			reason = "本次刷新已通过上游账号鉴权。"
		}
	}
	var body strings.Builder
	_, _ = body.WriteString("<p>" + html.EscapeString(subject) + "</p><table>")
	for _, entry := range []struct{ label, value string }{
		{"渠道", name},
		{"类型", get("channel_type")},
		{"脱敏账号", get("account_masked")},
		{timeLabel, get("occurred_at")},
		{"公告标题", announcementTitle},
		{"发布时间", publishedAt},
		{"更新时间", updatedAt},
		{"事件详情", reason},
	} {
		if entry.value != "" {
			_, _ = body.WriteString("<tr><td>" + entry.label + "</td><td>" + html.EscapeString(entry.value) + "</td></tr>")
		}
	}
	_, _ = body.WriteString("</table>")
	if m.TemplateKey == UpMonNotifyEventAnnouncement {
		_, _ = body.WriteString("<h2>公告正文</h2>")
		upMonNotifyWriteAnnouncement(&body, announcementBody)
	}
	if console := upMonNotifySafeConsoleURL(upMonNotifyMailVar(m, "console_url")); console != "" {
		_, _ = body.WriteString("<p><a href=\"" + html.EscapeString(console) + "\">打开上游监控</a></p>")
	}
	return subject, body.String()
}

func upMonNotifyWriteAnnouncement(body *strings.Builder, text string) {
	var paragraph []string
	listTag := ""
	flush := func() {
		if len(paragraph) > 0 {
			_, _ = body.WriteString("<p>" + strings.Join(paragraph, "<br>\n") + "</p>")
			paragraph = paragraph[:0]
		}
	}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		item, unordered := strings.CutPrefix(line, "• ")
		tag := ""
		start := ""
		if unordered {
			tag = "ul"
		} else if ordered := upMonNotifyMarkdownOrderedList.FindStringSubmatch(line); ordered != nil {
			tag, start, item = "ol", ordered[1], ordered[2]
		}
		if tag != listTag {
			if listTag != "" {
				_, _ = body.WriteString("</" + listTag + ">")
			}
			if tag != "" {
				flush()
				if start != "" {
					_, _ = body.WriteString("<ol start=\"" + start + "\">")
				} else {
					_, _ = body.WriteString("<ul>")
				}
			}
			listTag = tag
		}
		if tag != "" {
			_, _ = body.WriteString("<li>" + html.EscapeString(item) + "</li>")
			continue
		}
		if line == "" {
			flush()
		} else {
			paragraph = append(paragraph, html.EscapeString(line))
		}
	}
	if listTag != "" {
		_, _ = body.WriteString("</" + listTag + ">")
	}
	flush()
}
