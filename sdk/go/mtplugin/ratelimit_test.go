package mtplugin

import (
	"context"
	"testing"
	"time"
)

func TestLimiterAllow(t *testing.T) {
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	l := NewLimiter(6, 2) // 每 10 秒一个令牌，桶容量 2
	l.now = func() time.Time { return now }
	if !l.Allow() || !l.Allow() {
		t.Fatal("初始桶应是满的")
	}
	if l.Allow() {
		t.Fatal("令牌用完后应拒绝")
	}
	now = now.Add(9 * time.Second)
	if l.Allow() {
		t.Fatal("9 秒还不够补一个令牌")
	}
	now = now.Add(time.Second)
	if !l.Allow() {
		t.Fatal("10 秒后应补回一个令牌")
	}
	now = now.Add(time.Hour)
	if !l.Allow() || !l.Allow() || l.Allow() {
		t.Fatal("补充不应超过桶容量")
	}
}

func TestLimiterReserveAndCancel(t *testing.T) {
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	l := NewLimiter(60, 1) // 每秒一个
	l.now = func() time.Time { return now }
	if d := l.reserve(); d != 0 {
		t.Fatalf("第一个令牌不用等：%v", d)
	}
	if d := l.reserve(); d != time.Second {
		t.Fatalf("第二个应等 1 秒：%v", d)
	}
	l.cancel()
	if d := l.reserve(); d != time.Second {
		t.Fatalf("归还后再预订仍等 1 秒：%v", d)
	}
}

func TestLimiterWait(t *testing.T) {
	l := NewLimiter(6000, 1) // 每 10ms 一个
	ctx := context.Background()
	start := time.Now()
	for range 3 {
		if err := l.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if time.Since(start) < 15*time.Millisecond {
		t.Fatal("Wait 应按速率等待")
	}
	// 期限内等不到令牌：立即返回，不白等，也不占用令牌
	slow := NewLimiter(1, 1)
	_ = slow.Wait(ctx)
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	start = time.Now()
	if err := slow.Wait(cctx); err != context.DeadlineExceeded {
		t.Fatalf("应返回 DeadlineExceeded：%v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("等不到令牌应立即返回")
	}
	if d := slow.reserve(); d > time.Minute {
		t.Fatalf("放弃的令牌应归还：下一个要等 %v", d)
	}
}
