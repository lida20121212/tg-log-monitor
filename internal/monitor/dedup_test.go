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

func TestDeduperSilentAfterSummary(t *testing.T) {
	d := newAlertDeduper(10 * time.Minute)
	t0 := time.Unix(0, 0)
	at := func(m float64) time.Time { return t0.Add(time.Duration(m * float64(time.Minute))) }
	alert := Alert{SourceName: "s", Path: "app.log", Lines: []string{"ERROR boom 1"}}

	if !d.admit(alert, at(0)) {
		t.Fatal("first alert should pass")
	}
	d.admit(alert, at(1))
	if got := d.expire(at(10)); len(got) != 1 || got[0].Suppressed != 1 {
		t.Fatalf("expected one summary, got %+v", got)
	}
	// 汇总后错误每 5 分钟零星出现一次，持续 1 小时：不再推送，也不再汇总
	for m := 15.0; m <= 70; m += 5 {
		if d.admit(alert, at(m)) {
			t.Fatalf("should stay silent at %.0fm", m)
		}
		if got := d.expire(at(m + 0.1)); len(got) != 0 {
			t.Fatalf("no more summaries expected at %.0fm, got %d", m, len(got))
		}
	}
	// 安静不满一个窗口仍静默
	if got := d.expire(at(79)); len(got) != 0 {
		t.Fatal("unexpected summary")
	}
	if d.admit(alert, at(79.9)) {
		t.Fatal("still within quiet window, should be silent")
	}
	// 安静满一个窗口后放行，重新按首条推送
	if !d.admit(alert, at(89.9)) {
		t.Fatal("alert should pass after a full quiet window")
	}
}

func TestDeduperBoundaryKeepsPendingSummary(t *testing.T) {
	d := newAlertDeduper(10 * time.Minute)
	t0 := time.Unix(0, 0)
	alert := Alert{SourceName: "s", Path: "app.log", Lines: []string{"ERROR boom 1"}}
	d.admit(alert, t0)
	d.admit(alert, t0.Add(time.Minute))
	d.admit(alert, t0.Add(2*time.Minute))
	// 窗口已满但 expire 还没跑：不能当首条重发，也不能丢计数
	if d.admit(alert, t0.Add(10*time.Minute+3*time.Second)) {
		t.Fatal("alert at window boundary should be merged into the pending summary")
	}
	got := d.expire(t0.Add(10*time.Minute + 5*time.Second))
	if len(got) != 1 || got[0].Suppressed != 3 {
		t.Fatalf("expected summary with 3 suppressed, got %+v", got)
	}
}

func TestDeduperQuietFirstAlertReleasedBeforeExpire(t *testing.T) {
	d := newAlertDeduper(10 * time.Minute)
	t0 := time.Unix(0, 0)
	alert := Alert{SourceName: "s", Path: "app.log", Lines: []string{"ERROR boom 1"}}
	d.admit(alert, t0)
	// 首条之后安静满一个窗口，即使 expire 还没跑也应放行
	if !d.admit(alert, t0.Add(10*time.Minute+time.Second)) {
		t.Fatal("alert should pass after a quiet window")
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
