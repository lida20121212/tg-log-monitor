package monitor

import (
	"path/filepath"
	"strings"
	"time"
)

// alertDeduper 对同类错误日志做窗口内去重：
// 窗口内第一条照常推送，后续同类只计数；窗口到期时若有被抑制的，发一条汇总并开启新窗口。
// 这样持续刷屏的错误每个窗口最多 2 条（首条 + 汇总），不会把 TG 群刷爆。
type alertDeduper struct {
	window  time.Duration
	entries map[string]*dedupEntry
}

type dedupEntry struct {
	windowStart time.Time
	suppressed  int
	last        Alert
}

func newAlertDeduper(window time.Duration) *alertDeduper {
	return &alertDeduper{window: window, entries: map[string]*dedupEntry{}}
}

// admit 返回 true 表示这条告警需要推送。
func (d *alertDeduper) admit(alert Alert, now time.Time) bool {
	if d == nil || d.window <= 0 || alert.Kind == AlertKindResource || alert.Resource != nil {
		return true
	}
	key := alertFingerprint(alert)
	if key == "" {
		return true
	}
	if e, ok := d.entries[key]; ok && now.Sub(e.windowStart) < d.window {
		e.suppressed++
		e.last = alert
		return false
	}
	d.entries[key] = &dedupEntry{windowStart: now, last: alert}
	return true
}

// expire 清理到期窗口，返回需要推送的汇总告警。
func (d *alertDeduper) expire(now time.Time) []Alert {
	if d == nil || d.window <= 0 {
		return nil
	}
	var out []Alert
	for key, e := range d.entries {
		if now.Sub(e.windowStart) < d.window {
			continue
		}
		if e.suppressed == 0 {
			delete(d.entries, key)
			continue
		}
		summary := e.last
		summary.Suppressed = e.suppressed
		summary.SuppressWindow = d.window
		out = append(out, summary)
		// 仍在刷的错误保留条目、开新窗口，下一条继续被抑制；安静一个窗口后才会被删掉。
		e.windowStart = now
		e.suppressed = 0
	}
	return out
}

// alertFingerprint 把数字、长十六进制串抹平，让只有时间戳/ID/秒数不同的同类错误得到相同指纹。
func alertFingerprint(alert Alert) string {
	if len(alert.Lines) == 0 {
		return ""
	}
	line := stripANSI(alert.Lines[0])
	var b strings.Builder
	b.WriteString(alert.SourceName)
	b.WriteByte('|')
	b.WriteString(filepath.Base(alert.Path))
	b.WriteByte('|')
	runes := []rune(line)
	count := 0
	for i := 0; i < len(runes) && count < 400; {
		r := runes[i]
		if isHexRune(r) {
			j := i
			hasDigit := false
			for j < len(runes) && (isHexRune(runes[j]) || runes[j] == '-') {
				if runes[j] >= '0' && runes[j] <= '9' {
					hasDigit = true
				}
				j++
			}
			// 纯数字串，或带数字的长 hex/uuid 串，统一替换成 #
			if hasDigit && (allDigits(runes[i:j]) || j-i >= 8) {
				b.WriteByte('#')
				count++
				i = j
				continue
			}
			for ; i < j; i++ {
				b.WriteRune(runes[i])
				count++
			}
			continue
		}
		b.WriteRune(r)
		count++
		i++
	}
	return b.String()
}

func isHexRune(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
}

func allDigits(rs []rune) bool {
	for _, r := range rs {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
