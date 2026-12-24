package monitor

import (
	"path/filepath"
	"strings"
	"time"
)

// alertDeduper 对同类错误日志做窗口内去重：
// 窗口内只推第一条，其余同类直接丢弃；窗口从推送那条算起，到期后下一条再推。
// 持续刷屏的错误每个窗口最多推 1 条。去重状态只放内存，重启清空。
type alertDeduper struct {
	window  time.Duration
	entries map[string]time.Time // 指纹 -> 该类最近一次推送时间
}

func newAlertDeduper(window time.Duration) *alertDeduper {
	return &alertDeduper{window: window, entries: map[string]time.Time{}}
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
	if sentAt, ok := d.entries[key]; ok && now.Sub(sentAt) < d.window {
		return false
	}
	d.entries[key] = now
	return true
}

// expire 清理已到期的条目，防止指纹表无限增长。
func (d *alertDeduper) expire(now time.Time) {
	if d == nil || d.window <= 0 {
		return
	}
	for key, sentAt := range d.entries {
		if now.Sub(sentAt) >= d.window {
			delete(d.entries, key)
		}
	}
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
