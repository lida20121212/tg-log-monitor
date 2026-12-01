package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Sender interface {
	Send(ctx context.Context, text string) error
	MaxChars() int
}

type sendCircuit struct {
	consecutiveFailures int
	threshold           int
	cooldown            time.Duration
	openUntil           time.Time
	lastOpenLogUntil    time.Time
}

type TelegramClient struct {
	token     string
	chatID    int64
	parseMode string
	client    *http.Client
	maxChars  int
	dryRun    bool
}

func NewTelegramClient(cfg TelegramConfig, timeout time.Duration, maxChars int, dryRun bool) *TelegramClient {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if maxChars <= 0 || maxChars > 4000 {
		maxChars = 3500
	}
	return &TelegramClient{
		token:     strings.TrimSpace(cfg.BotToken),
		chatID:    cfg.ChatID.Int64(),
		parseMode: strings.TrimSpace(cfg.ParseMode),
		client:    &http.Client{Timeout: timeout},
		maxChars:  maxChars,
		dryRun:    dryRun,
	}
}

func newSendCircuit(threshold int, cooldown time.Duration) *sendCircuit {
	if threshold <= 0 {
		threshold = 2
	}
	if cooldown <= 0 {
		cooldown = time.Minute
	}
	return &sendCircuit{
		threshold: threshold,
		cooldown:  cooldown,
	}
}

func (c *sendCircuit) isOpen(now time.Time) bool {
	return !c.openUntil.IsZero() && now.Before(c.openUntil)
}

func (c *sendCircuit) remaining(now time.Time) time.Duration {
	if !c.isOpen(now) {
		return 0
	}
	return c.openUntil.Sub(now)
}

func (c *sendCircuit) shouldLogOpen(now time.Time) bool {
	return c.isOpen(now) && !c.lastOpenLogUntil.Equal(c.openUntil)
}

func (c *sendCircuit) markOpenLogged() {
	c.lastOpenLogUntil = c.openUntil
}

func (c *sendCircuit) recordSuccess() {
	c.consecutiveFailures = 0
	c.openUntil = time.Time{}
	c.lastOpenLogUntil = time.Time{}
}

func (c *sendCircuit) recordFailure(now time.Time) bool {
	c.consecutiveFailures++
	if c.consecutiveFailures < c.threshold {
		return false
	}
	c.consecutiveFailures = 0
	c.openUntil = now.Add(c.cooldown)
	c.lastOpenLogUntil = time.Time{}
	return true
}

func (c *TelegramClient) MaxChars() int {
	return c.maxChars
}

func (c *TelegramClient) Send(ctx context.Context, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if c.dryRun {
		fmt.Printf("\n--- DRY RUN TELEGRAM MESSAGE ---\n%s\n--- END MESSAGE ---\n", text)
		return nil
	}
	if c.token == "" {
		return fmt.Errorf("telegram bot token is empty")
	}
	if c.chatID == 0 {
		return fmt.Errorf("telegram chat id is empty")
	}

	form := url.Values{}
	form.Set("chat_id", fmt.Sprintf("%d", c.chatID))
	form.Set("text", text)
	if c.parseMode != "" {
		form.Set("parse_mode", c.parseMode)
	}

	apiURL := "https://api.telegram.org/bot" + c.token + "/sendMessage"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if resp.StatusCode == http.StatusTooManyRequests {
			return &rateLimitError{retryAfter: parseRetryAfter(body, resp.Header.Get("Retry-After"))}
		}
		return fmt.Errorf("telegram api status %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

// rateLimitError 表示 TG 返回 429，需要等 retryAfter 后再发。
type rateLimitError struct {
	retryAfter time.Duration
}

func (e *rateLimitError) Error() string {
	return fmt.Sprintf("telegram rate limited, retry after %s", e.retryAfter)
}

func parseRetryAfter(body []byte, header string) time.Duration {
	var payload struct {
		Parameters struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(body, &payload); err == nil && payload.Parameters.RetryAfter > 0 {
		return time.Duration(payload.Parameters.RetryAfter) * time.Second
	}
	if n, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 30 * time.Second
}

// 被 429 暂停期间最多积压的消息条数，超出的直接丢弃并计数，恢复后提示。
const maxPendingMessages = 10

func RunBatcher(ctx context.Context, alerts <-chan Alert, sender Sender, interval, sendTimeout, dedupWindow time.Duration, maxBatch int, logger *log.Logger) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if sendTimeout <= 0 {
		sendTimeout = 5 * time.Second
	}
	if maxBatch <= 0 {
		maxBatch = 20
	}

	timer := time.NewTimer(interval)
	defer timer.Stop()

	circuit := newSendCircuit(2, time.Minute)
	deduper := newAlertDeduper(dedupWindow)
	var (
		batch        []Alert
		pending      []string // 已排版、等待发送的消息（429 暂停时积压在这里）
		pausedUntil  time.Time
		droppedMsgs  int
		suppressLogs int
	)

	queueMessages := func(msgs []string) {
		pending = append(pending, msgs...)
		if over := len(pending) - maxPendingMessages; over > 0 {
			pending = pending[over:]
			droppedMsgs += over
		}
	}

	flush := func(final bool) {
		now := time.Now()
		batch = append(batch, deduper.expire(now)...)
		if final {
			// 退出前把窗口里还没汇总的也带上
			batch = append(batch, deduper.expire(now.Add(dedupWindow))...)
		}
		if len(batch) > 0 {
			queueMessages(BuildMessages(batch, sender.MaxChars()))
			batch = batch[:0]
		}
		if len(pending) == 0 {
			return
		}
		if now.Before(pausedUntil) {
			return
		}
		if circuit.isOpen(now) {
			if circuit.shouldLogOpen(now) {
				logger.Printf("telegram circuit open for %s; dropping %d queued message(s)", circuit.remaining(now).Truncate(time.Second), len(pending))
				circuit.markOpenLogged()
			}
			pending = pending[:0]
			return
		}
		if droppedMsgs > 0 {
			pending = append([]string{fmt.Sprintf("[告警限流提示]\nTG 发送受限期间丢弃了 %d 条告警消息，请到服务器查看完整日志。", droppedMsgs)}, pending...)
			droppedMsgs = 0
		}
		for len(pending) > 0 {
			sendCtx, cancel := context.WithTimeout(context.Background(), sendTimeout)
			err := sender.Send(sendCtx, pending[0])
			cancel()
			if err != nil {
				var rl *rateLimitError
				if errors.As(err, &rl) {
					pausedUntil = time.Now().Add(rl.retryAfter)
					logger.Printf("telegram rate limited; pausing %s with %d message(s) pending", rl.retryAfter, len(pending))
					return
				}
				if circuit.recordFailure(time.Now()) {
					logger.Printf("telegram circuit opened after %d consecutive failures; cooling down for %s", circuit.threshold, circuit.cooldown)
				}
				logger.Printf("telegram send failed: %v", err)
				pending = pending[:0]
				return
			}
			circuit.recordSuccess()
			pending = pending[1:]
		}
	}

	resetTimer := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(interval)
	}

	for {
		select {
		case alert, ok := <-alerts:
			if !ok {
				flush(true)
				return
			}
			if !deduper.admit(alert, time.Now()) {
				suppressLogs++
				if suppressLogs == 1 || suppressLogs%100 == 0 {
					logger.Printf("duplicate alert suppressed (total %d)", suppressLogs)
				}
				continue
			}
			batch = append(batch, alert)
			if len(batch) >= maxBatch {
				flush(false)
				resetTimer()
			}
		case <-timer.C:
			flush(false)
			timer.Reset(interval)
		case <-ctx.Done():
			flush(true)
			return
		}
	}
}
