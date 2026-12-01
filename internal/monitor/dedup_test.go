package monitor

import (
	"context"
	"io"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAlertFingerprintIgnoresTimestampsAndNumbers(t *testing.T) {
	a := Alert{SourceName: "server-3", Path: "/logs/2026-12-01/app.log", Lines: []string{
		`2026-12-01T15:59:45.560+0530 ERROR telBot/tel_bot.go:261 Failed to send Telegram message {"error": "Too Many Requests: retry after 24"}`,
	}}
	b := Alert{SourceName: "server-3", Path: "/logs/2026-12-01/app.log", Lines: []string{
		`2026-12-01T15:59:49.351+0530 ERROR telBot/tel_bot.go:261 Failed to send Telegram message {"error": "Too Many Requests: retry after 20"}`,
	}}
	c := Alert{SourceName: "server-3", Path: "/logs/2026-12-01/app.log", Lines: []string{
		`2026-12-01T15:59:49.351+0530 ERROR db/db.go:10 connection refused`,
	}}
	if alertFingerprint(a) != alertFingerprint(b) {
		t.Fatalf("expected same fingerprint:\n%s\n%s", alertFingerprint(a), alertFingerprint(b))
	}
	if alertFingerprint(a) == alertFingerprint(c) {
		t.Fatal("different errors should not share a fingerprint")
	}
}

func TestDeduperSuppressesAndSummarizes(t *testing.T) {
	d := newAlertDeduper(time.Minute)
	now := time.Unix(1000, 0)
	alert := Alert{SourceName: "s", Path: "app.log", Lines: []string{"ERROR boom 1"}}
	if !d.admit(alert, now) {
		t.Fatal("first alert should pass")
	}
	for i := 0; i < 5; i++ {
		if d.admit(alert, now.Add(time.Second)) {
			t.Fatal("duplicate should be suppressed")
		}
	}
	if got := d.expire(now.Add(30 * time.Second)); len(got) != 0 {
		t.Fatalf("window not over, got %d summaries", len(got))
	}
	got := d.expire(now.Add(time.Minute))
	if len(got) != 1 || got[0].Suppressed != 5 {
		t.Fatalf("expected one summary with 5 suppressed, got %+v", got)
	}
	// 仍在新窗口内，继续抑制
	if d.admit(alert, now.Add(time.Minute+time.Second)) {
		t.Fatal("should still be suppressed in the new window")
	}
	// 安静满一个窗口后条目被清理，下一条重新推送
	d.expire(now.Add(2 * time.Minute))
	d.expire(now.Add(3 * time.Minute))
	if !d.admit(alert, now.Add(3*time.Minute)) {
		t.Fatal("alert should pass again after a quiet window")
	}
}

type rateLimitedSender struct {
	mu    sync.Mutex
	calls int
	sent  []string
}

func (s *rateLimitedSender) Send(ctx context.Context, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.calls == 1 {
		return &rateLimitError{retryAfter: time.Hour}
	}
	s.sent = append(s.sent, text)
	return nil
}

func (s *rateLimitedSender) MaxChars() int { return 3500 }

func TestRunBatcherPausesOnRateLimit(t *testing.T) {
	alerts := make(chan Alert)
	sender := &rateLimitedSender{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunBatcher(ctx, alerts, sender, 10*time.Millisecond, time.Second, time.Minute, 1, log.New(io.Discard, "", 0))
		close(done)
	}()
	alerts <- Alert{SourceName: "s", Path: "app.log", Lines: []string{"ERROR one"}}
	time.Sleep(50 * time.Millisecond)
	alerts <- Alert{SourceName: "s", Path: "app.log", Lines: []string{"ERROR two"}}
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	sender.mu.Lock()
	defer sender.mu.Unlock()
	if sender.calls != 1 {
		t.Fatalf("expected sending to pause after 429, got %d calls", sender.calls)
	}
}

func TestParseRetryAfter(t *testing.T) {
	body := []byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 24","parameters":{"retry_after":24}}`)
	if got := parseRetryAfter(body, ""); got != 24*time.Second {
		t.Fatalf("got %s", got)
	}
	if got := parseRetryAfter(nil, "7"); got != 7*time.Second {
		t.Fatalf("got %s", got)
	}
}

func TestFormatSuppressedAlert(t *testing.T) {
	text := FormatAlert(Alert{SourceName: "server-3", Path: "/x/app.log", Suppressed: 12, SuppressWindow: 10 * time.Minute, Lines: []string{"ERROR boom"}})
	if !strings.Contains(text, "[重复错误汇总]") || !strings.Contains(text, "12 次") {
		t.Fatalf("unexpected text: %s", text)
	}
}
