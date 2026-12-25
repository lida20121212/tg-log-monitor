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

func TestAlertFingerprintIgnoresRequestParams(t *testing.T) {
	mk := func(line string) Alert {
		return Alert{SourceName: "server-3", Path: "/www/apiserver/logs/2026-12-25/server-err.log", Lines: []string{line}}
	}
	// zap console（tab 分隔），参数里的 ops/nickname/gameCode 每次都不同
	console := func(ts, ops, nick, code string) Alert {
		return mk(ts + "\tERROR\tutil/http_client.go:230\tjson http response status not ok\t" +
			`{"request_url":"https://api.jilijiligame.com/login/merchant","status":502,"request_body":{"gameCode":"` + code +
			`","nickname":"` + nick + `","ops":"` + ops + `"}}`)
	}
	a := console("2026-12-25T12:24:22.723+0530", "XiQfD-VdFtt0mHOl", "user_52219565", "859")
	b := console("2026-12-25T12:24:22.883+0530", "feyi1L1ySf8xzysY", "user_61704009", "new_v2_807")
	if alertFingerprint(a) != alertFingerprint(b) {
		t.Fatalf("console lines should share a fingerprint:\n%s\n%s", alertFingerprint(a), alertFingerprint(b))
	}
	// JSON 行
	j1 := mk(`{"level":"error","time":"2026-12-25T12:24:22.723+0530","caller":"gameprovider/logging.go:19","msg":"game provider launch failed","ops":"XiQfD-VdFtt0mHOl"}`)
	j2 := mk(`{"level":"error","time":"2026-12-25T12:24:23.262+0530","caller":"gameprovider/logging.go:19","msg":"game provider launch failed","ops":"Fydo0oLyPqJTF_aZ"}`)
	if alertFingerprint(j1) != alertFingerprint(j2) {
		t.Fatal("json lines should share a fingerprint")
	}
	// 空格分隔、消息后直接跟 JSON
	h1 := mk(`2026-12-25T12:24:22.724+0530 ERROR games/game_handler.go:71 StartGame provider launch error: {"uid": 52219565, "game_inner_name": "t2_fortune_garuda_500_jackpot"}`)
	h2 := mk(`2026-12-25T12:24:25.304+0530 ERROR games/game_handler.go:71 StartGame provider launch error: {"uid": 61703823, "game_inner_name": "new_v2_807_slot"}`)
	if alertFingerprint(h1) != alertFingerprint(h2) {
		t.Fatal("handler lines should share a fingerprint")
	}
	// 不同调用位置仍然算不同类
	if alertFingerprint(a) == alertFingerprint(j1) || alertFingerprint(j1) == alertFingerprint(h1) {
		t.Fatal("different callers should not share a fingerprint")
	}
}

func TestDeduperPerFileQuota(t *testing.T) {
	d := newAlertDeduper(time.Minute)
	t0 := time.Unix(1000, 0)
	mk := func(path string, i int) Alert {
		return Alert{SourceName: "s", Path: path, Lines: []string{"2026-12-25T12:00:00.000+0530\tERROR\tpkg/f.go:" + string(rune('a'+i)) + "1\tboom"}}
	}
	passed := 0
	for i := 0; i < 8; i++ {
		if d.admit(mk("a.log", i), t0.Add(time.Duration(i)*time.Second)) {
			passed++
		}
	}
	if passed != maxAlertsPerFilePerWindow {
		t.Fatalf("expected %d alerts from one file, got %d", maxAlertsPerFilePerWindow, passed)
	}
	if !d.admit(mk("b.log", 0), t0.Add(10*time.Second)) {
		t.Fatal("another file has its own quota")
	}
	// 被额度挡掉的错误没记指纹，额度恢复后能推出来
	if !d.admit(mk("a.log", 7), t0.Add(time.Minute)) {
		t.Fatal("alert dropped by quota should pass once the quota resets")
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
