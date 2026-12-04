package notification

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	ChannelDiscordResearch   = "discord_research"
	ChannelDiscordAcceptance = "discord_acceptance_test"
	MaxDiscordContentRunes   = 2000
	// CanonicalAcceptanceBudgetEventKey is the sole allowed acceptance event_key for QTRS-P3-001/r1.
	CanonicalAcceptanceBudgetEventKey = "qtrs:p3-001:r1:discord_acceptance_budget"
)

// FixedAcceptanceContent is the sole Owner-approved Discord acceptance body (Thai).
const FixedAcceptanceContent = "ทดสอบ QTRS Phase 3\nข้อความทดสอบจาก Backend ผ่านคิวแจ้งเตือน จำนวน 1 ข้อความ\nไม่ใช่ข่าวหรือสัญญาณซื้อขาย\nงาน QTRS-P3-001/r1"

var (
	webhookURLPattern = regexp.MustCompile(`(?i)https?://(?:discord(?:app)?\.com)/api/webhooks/\S+`)
	bearerPattern     = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-+=/]+\b`)
	tokenKVPattern    = regexp.MustCompile(`(?i)\b(api[_-]?key|token|password|secret)\s*[:=]\s*\S+`)
)

// RedactSecrets removes credential-shaped substrings from free text.
func RedactSecrets(s string) string {
	out := webhookURLPattern.ReplaceAllString(s, "[REDACTED_WEBHOOK]")
	out = bearerPattern.ReplaceAllString(out, "Bearer [REDACTED]")
	out = tokenKVPattern.ReplaceAllString(out, "$1=[REDACTED]")
	return out
}

// ClampDiscordContent truncates to Discord's content limit without splitting runes.
func ClampDiscordContent(s string) string {
	if utf8.RuneCountInString(s) <= MaxDiscordContentRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:MaxDiscordContentRunes])
}

// ComposeResearchSummary builds a concise Thai research notification without raw bodies.
// Long summaries are clamped before appending facts/judgments so metadata remains visible.
func ComposeResearchSummary(asset, title, summary, source string, facts []string, judgments []string, urls []string) string {
	var b strings.Builder
	b.WriteString("RESEARCH SIGNAL\n")
	if asset != "" {
		b.WriteString("สินทรัพย์: ")
		b.WriteString(asset)
		b.WriteByte('\n')
	}
	if title != "" {
		b.WriteString("หัวข้อ: ")
		b.WriteString(strings.TrimSpace(title))
		b.WriteByte('\n')
	}
	if summary != "" {
		summary = strings.TrimSpace(summary)
		if utf8.RuneCountInString(summary) > 400 {
			summary = string([]rune(summary)[:400]) + "…"
		}
		b.WriteString("สรุป: ")
		b.WriteString(summary)
		b.WriteByte('\n')
	}
	if len(facts) > 0 {
		b.WriteString("ข้อเท็จจริง:\n")
		for _, f := range facts {
			f = strings.TrimSpace(f)
			if f == "" {
				continue
			}
			b.WriteString("- ")
			b.WriteString(f)
			b.WriteByte('\n')
		}
	}
	if len(judgments) > 0 {
		b.WriteString("การประเมิน:\n")
		for _, j := range judgments {
			j = strings.TrimSpace(j)
			if j == "" {
				continue
			}
			b.WriteString("- ")
			b.WriteString(j)
			b.WriteByte('\n')
		}
	}
	if source != "" {
		b.WriteString("แหล่ง: ")
		b.WriteString(strings.TrimSpace(source))
		b.WriteByte('\n')
	}
	if len(urls) > 0 {
		b.WriteString("อ้างอิง:\n")
		for _, u := range urls {
			u = strings.TrimSpace(u)
			if u == "" {
				continue
			}
			b.WriteString("- ")
			b.WriteString(u)
			b.WriteByte('\n')
		}
	}
	b.WriteString("หมายเหตุ: ไม่ใช่คำสั่งซื้อขาย")
	return ClampDiscordContent(RedactSecrets(b.String()))
}
