package monitor

import (
	"context"
	"io"
	"log"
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

func TestDeduperOnePerWindow(t *testing.T) {
	d := newAlertDeduper(time.Minute)
	t0 := time.Unix(1000, 0)
	alert := Alert{SourceName: "s", Path: "app.log", Lines: []string{"ERROR boom 1"}}
	other := Alert{SourceName: "s", Path: "app.log", Lines: []string{"ERROR db down"}}

	if !d.admit(alert, t0) {
		t.Fatal("first alert should pass")
	}
	for i := 1; i < 60; i++ {
		if d.admit(alert, t0.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("duplicate at +%ds should be dropped", i)
		}
	}
	if !d.admit(other, t0.Add(time.Second)) {
		t.Fatal("a different error should pass")
	}
	// 窗口从推送那条算起，满 1 分钟后下一条再推，不受中间重复的影响
	if !d.admit(alert, t0.Add(time.Minute)) {
		t.Fatal("alert should pass after the window")
	}
	if d.admit(alert, t0.Add(time.Minute+time.Second)) {
		t.Fatal("should be dropped in the new window")
	}
}

func TestDeduperExpireCleansEntries(t *testing.T) {
	d := newAlertDeduper(time.Minute)
	t0 := time.Unix(1000, 0)
	d.admit(Alert{SourceName: "s", Path: "app.log", Lines: []string{"ERROR boom"}}, t0)
	d.expire(t0.Add(30 * time.Second))
	if len(d.entries) != 1 {
		t.Fatal("entry should be kept inside the window")
	}
	d.expire(t0.Add(time.Minute))
	if len(d.entries) != 0 {
		t.Fatal("expired entry should be removed")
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
