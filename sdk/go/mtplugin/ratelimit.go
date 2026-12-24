package mtplugin

import (
	"context"
	"sync"
	"time"
)

// Limiter 是令牌桶限速器，并发安全。对外请求要克制：每个上游每分钟个位数请求。
type Limiter struct {
	mu     sync.Mutex
	rate   float64 // 每秒补充的令牌数
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

// NewLimiter 创建限速器：perMinute 为每分钟平均请求数，burst 为最多可连续发出的请求数（至少 1）。
// 初始桶是满的。
func NewLimiter(perMinute float64, burst int) *Limiter {
	if perMinute <= 0 {
		perMinute = 1
	}
	if burst < 1 {
		burst = 1
	}
	return &Limiter{rate: perMinute / 60, burst: float64(burst), tokens: float64(burst), now: time.Now}
}

func (l *Limiter) refill(now time.Time) {
	if !l.last.IsZero() {
		l.tokens = min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	}
	l.last = now
}

// Allow 在有令牌时消耗一个并返回 true，否则立即返回 false。
func (l *Limiter) Allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refill(l.now())
	if l.tokens >= 1 {
		l.tokens--
		return true
	}
	return false
}

// reserve 预订一个令牌，返回需要等待的时间（令牌可以透支，由等待时间偿还）。
func (l *Limiter) reserve() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refill(l.now())
	l.tokens--
	if l.tokens >= 0 {
		return 0
	}
	return time.Duration(-l.tokens / l.rate * float64(time.Second))
}

// cancel 归还一个预订但未使用的令牌。
func (l *Limiter) cancel() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tokens = min(l.burst, l.tokens+1)
}

// Wait 阻塞直到拿到令牌或 ctx 结束。ctx 结束时归还令牌并返回 ctx.Err()。
// 算出来在 ctx 的期限之前等不到令牌时立即返回 context.DeadlineExceeded，不白等：调用方可以马上换备用源。
func (l *Limiter) Wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d := l.reserve()
	if d <= 0 {
		return nil
	}
	if until, ok := ctx.Deadline(); ok && time.Until(until) < d {
		l.cancel()
		return context.DeadlineExceeded
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		l.cancel()
		return ctx.Err()
	}
}
