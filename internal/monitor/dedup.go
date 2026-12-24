package monitor

import (
	"path/filepath"
	"strings"
	"time"
)

// alertDeduper 对同类错误日志做去重：
// 第一条照常推送，之后同类只计数；首条窗口到期时若有被抑制的，发一条汇总。
// 汇总发出后进入静默：同类日志只计数、不再推送，直到安静满一个窗口才放行，
// 下一条重新按首条推送。这样持续刷屏的错误在恢复前最多 2 条（首条 + 汇总）。
type alertDeduper struct {
	window  time.Duration
	entries map[string]*dedupEntry
}

type dedupEntry struct {
	windowStart time.Time // 首条推送时间，汇总按它计时
	quietSince  time.Time // 安静计时起点：最近一次出现，或汇总发出时（取较晚者）
	suppressed  int       // 首条窗口内被抑制、待汇总的次数
	silenced    int       // 汇总之后静默期间被吞掉的次数，只计数
	summarized  bool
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
	if e, ok := d.entries[key]; ok {
		// 有待发的汇总时一律并进去：首条窗口刚到期但 expire 还没跑的那几秒，不能覆盖条目丢掉计数。
		pending := !e.summarized && e.suppressed > 0
		if pending || now.Sub(e.quietSince) < d.window {
			if e.summarized {
				e.silenced++
			} else {
				e.suppressed++
			}
			e.last = alert
			e.quietSince = now
			return false
		}
	}
	d.entries[key] = &dedupEntry{windowStart: now, quietSince: now, last: alert}
	return true
}

// expire 清理到期条目，返回需要推送的汇总告警。
func (d *alertDeduper) expire(now time.Time) []Alert {
	if d == nil || d.window <= 0 {
		return nil
	}
	var out []Alert
	for key, e := range d.entries {
		if e.summarized {
			// 静默期：安静满一个窗口才删，之后同类日志重新按首条推送。
			if now.Sub(e.quietSince) >= d.window {
				delete(d.entries, key)
			}
			continue
		}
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
		e.summarized = true
		e.suppressed = 0
		// 静默从汇总发出时起算，避免汇总刚发就因首条窗口里早已安静而被放行
		e.quietSince = now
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
