package monitor

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// 每个日志文件每个窗口最多推送的告警条数，超出的直接丢弃（原始日志就在服务器上）。
// 用来兜住指纹没认出来的新格式刷屏。
const maxAlertsPerFilePerWindow = 5

// alertDeduper 对错误日志做窗口内限流：
//   - 同类错误（同服务器、同文件、同调用位置+消息）窗口内只推第一条；
//   - 同一个日志文件窗口内最多推 maxAlertsPerFilePerWindow 条。
//
// 窗口从推送那条算起，到期后再推。状态只放内存，重启清空。
type alertDeduper struct {
	window  time.Duration
	entries map[string]time.Time  // 指纹 -> 该类最近一次推送时间
	files   map[string]*fileQuota // 服务器+文件路径 -> 当前窗口推送计数
}

type fileQuota struct {
	windowStart time.Time
	sent        int
}

func newAlertDeduper(window time.Duration) *alertDeduper {
	return &alertDeduper{window: window, entries: map[string]time.Time{}, files: map[string]*fileQuota{}}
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
	fileKey := alert.SourceName + "|" + alert.Path
	q := d.files[fileKey]
	if q == nil || now.Sub(q.windowStart) >= d.window {
		q = &fileQuota{windowStart: now}
		d.files[fileKey] = q
	}
	if q.sent >= maxAlertsPerFilePerWindow {
		// 不记指纹：文件额度恢复后这类错误还能推出来
		return false
	}
	q.sent++
	d.entries[key] = now
	return true
}

// expire 清理已到期的条目，防止表无限增长。
func (d *alertDeduper) expire(now time.Time) {
	if d == nil || d.window <= 0 {
		return
	}
	for key, sentAt := range d.entries {
		if now.Sub(sentAt) >= d.window {
			delete(d.entries, key)
		}
	}
	for key, q := range d.files {
		if now.Sub(q.windowStart) >= d.window {
			delete(d.files, key)
		}
	}
}

// zap console 格式：时间 级别 调用位置 消息 [{字段}]，分隔符是 tab（也兼容空格）。
var zapConsoleLine = regexp.MustCompile(`^\S+\s+(?:DEBUG|INFO|WARN|ERROR|DPANIC|PANIC|FATAL)\s+(\S+:\d+)\s+(.*)$`)

// alertFingerprint 生成同类错误的指纹。
// 能解析出调用位置和消息时只用这两项，请求参数、用户 ID、随机串等都不参与；
// 解析不出来时退回整行，并把数字、长十六进制串抹平。
func alertFingerprint(alert Alert) string {
	if len(alert.Lines) == 0 {
		return ""
	}
	line := strings.TrimSpace(stripANSI(alert.Lines[0]))
	prefix := alert.SourceName + "|" + filepath.Base(alert.Path) + "|"
	if caller, msg, ok := parseCallerAndMsg(line); ok {
		return prefix + caller + "|" + flattenVolatile(msg, 200)
	}
	return prefix + flattenVolatile(line, 400)
}

func parseCallerAndMsg(line string) (caller, msg string, ok bool) {
	if strings.HasPrefix(line, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err == nil {
			caller = stringField(obj, "caller")
			msg = stringField(obj, "msg", "message")
			return caller, msg, caller != "" || msg != ""
		}
		return "", "", false
	}
	m := zapConsoleLine.FindStringSubmatch(line)
	if m == nil {
		return "", "", false
	}
	msg = m[2]
	// 消息后面跟的 JSON 字段里是本次请求的参数，不参与指纹
	if i := strings.Index(msg, "{"); i >= 0 {
		msg = msg[:i]
	}
	return m[1], strings.TrimSpace(msg), true
}

// flattenVolatile 把纯数字串、带数字的长 hex/uuid 串替换成 #，最多保留 limit 个字符。
func flattenVolatile(s string, limit int) string {
	var b strings.Builder
	runes := []rune(s)
	count := 0
	for i := 0; i < len(runes) && count < limit; {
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
