package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"time"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
)

// 0.2 新增的四个方法（events.upcoming、estimates.snapshot、news.list、financials.quarterly）共用的状态。
//
// 插件进程默认只有 1 个，SDK 一次只处理一个请求，慢请求会挡住 quotes.snapshot。所以这四个方法一律“先答缓存”：
//   - 批量的两个（财报日、一致预期）在请求里从不打上游：缓存没有的排进后台队列，按 summaryPace 一只一只取；
//   - 单只的两个（资讯、季度财务）没缓存时在后台现取，最多等 fastWait（3 秒），等不到回 -32003，
//     后台请求照常完成并写进缓存，下次调用直接答。

const (
	summaryTTL         = 12 * time.Hour   // 财报日与一致预期（同一次 quoteSummary）
	summaryFailHold    = 10 * time.Minute // 某只取失败后，这么久之内直接答 failed，之后再排队
	summaryPaceDefault = 8 * time.Second  // 后台队列每只之间的间隔（方案：每 6–10 秒一只）
	summaryQueueMax    = 200
	newsTTL            = 10 * time.Minute
	financialsTTL      = 7 * 24 * time.Hour
	financialsNoneTTL  = 24 * time.Hour // 东财没有这只（ETF、指数、新股）时缓存一天
	fastWaitDefault    = 3 * time.Second
	backgroundTimeout  = 40 * time.Second
	researchCacheMax   = 500
)

type research struct {
	jar      *http.Client // 带 cookie 的客户端，只给 Yahoo quoteSummary 与取 crumb 用，其余请求不带 cookie
	pace     time.Duration
	manual   bool
	fastWait time.Duration

	authMu  sync.Mutex
	crumb   string
	crumbAt time.Time

	mu      sync.Mutex
	summary map[string]*summaryEntry
	queue   []string
	queued  map[string]bool
	wake    chan struct{}
	started bool

	news slowCache[newsCached]
	fin  slowCache[[]finRow]

	// summaryFetch 是测试用的取数替身（nil 时用 fetchSummary）。
	summaryFetch func(ctx context.Context, sym string) (summaryData, error)
}

func (r *research) init(opt options, client *http.Client) {
	jar, _ := cookiejar.New(nil)
	c := *client
	c.Jar = jar
	if c.Timeout == 0 {
		c.Timeout = requestTimeout
	}
	r.jar = &c
	r.pace = opt.summaryPace
	if r.pace <= 0 && !opt.manualQueue {
		r.pace = summaryPaceDefault
	}
	r.manual = opt.manualQueue
	r.fastWait = opt.fastWait
	if r.fastWait <= 0 {
		r.fastWait = fastWaitDefault
	}
	r.summary = map[string]*summaryEntry{}
	r.queued = map[string]bool{}
	r.wake = make(chan struct{}, 1)
}

// researchStatus 给 health.check：新上游熔断时写明是哪个主机、影响哪一块、到什么时候。
func (s *service) researchStatus() string {
	now := s.f.now()
	var msgs []string
	for _, x := range []struct {
		u    *upstream
		what string
	}{
		{s.ySum, "财报日与一致预期"},
		{s.yFC, "财报日与一致预期（取 Yahoo cookie）"},
		{s.tNews, "个股资讯"},
		{s.emData, "季度财务"},
	} {
		if until, cooling := x.u.cooling(now); cooling {
			msgs = append(msgs, fmt.Sprintf("%s 熔断中，到 %s（%s暂时取不到）", x.u.host, until.UTC().Format("15:04 UTC"), x.what))
		}
	}
	return strings.Join(msgs, "；")
}

// slowCache 是单只方法的缓存：没过期直接答；否则发起（或加入正在进行的）后台请求，最多等 wait。
type slowCache[T any] struct {
	mu     sync.Mutex
	m      map[string]slowEntry[T]
	flight map[string]*flight[T]
	logf   func(string, ...any)
}

type slowEntry[T any] struct {
	at  time.Time
	ttl time.Duration
	val T
}

type flight[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// errStillFetching 表示后台还在取，这次调用先回 -32003。
var errStillFetching = fmt.Errorf("还在取，稍后再试")

func (c *slowCache[T]) get(ctx context.Context, key string, now func() time.Time, wait time.Duration,
	fetch func(context.Context) (T, time.Duration, error)) (T, error) {
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]slowEntry[T]{}
		c.flight = map[string]*flight[T]{}
	}
	if e, ok := c.m[key]; ok && now().Sub(e.at) < e.ttl {
		c.mu.Unlock()
		return e.val, nil
	}
	fl, running := c.flight[key]
	if !running {
		fl = &flight[T]{done: make(chan struct{})}
		c.flight[key] = fl
		go func() {
			var (
				val T
				ttl time.Duration
				err error
			)
			// 后台协程解析的是上游返回：panic 在这里接住，记成失败、关闭等待通道、清掉 flight，
			// 否则整个插件进程（连同报价）会退出，或者等这个 key 的调用永远拿不到结果。
			defer func() {
				if v := recover(); v != nil {
					var zero T
					val, err = zero, errInternal
					if c.logf != nil {
						c.logf("后台取 %s 时 panic：%s", key, truncate(fmt.Sprint(v), 200))
					}
				}
				c.mu.Lock()
				if err == nil {
					if _, exists := c.m[key]; !exists && len(c.m) >= researchCacheMax {
						c.evictOldest()
					}
					c.m[key] = slowEntry[T]{at: now(), ttl: ttl, val: val}
				}
				delete(c.flight, key)
				c.mu.Unlock()
				fl.val, fl.err = val, err
				close(fl.done)
			}()
			bctx, cancel := context.WithTimeout(context.Background(), backgroundTimeout)
			defer cancel()
			val, ttl, err = fetch(bctx)
		}()
	}
	c.mu.Unlock()
	t := time.NewTimer(wait)
	defer t.Stop()
	var zero T
	select {
	case <-fl.done:
		return fl.val, fl.err
	case <-t.C:
		return zero, errStillFetching
	case <-ctx.Done():
		return zero, errStillFetching
	}
}

// evictOldest 缓存满时只淘汰最旧的一条（调用方持有锁），不整张清空。
func (c *slowCache[T]) evictOldest() {
	var oldest string
	var at time.Time
	first := true
	for k, e := range c.m {
		if first || e.at.Before(at) {
			oldest, at, first = k, e.at, false
		}
	}
	delete(c.m, oldest)
}

// slowError 把后台现取的错误转成协议错误码。
func slowError(what, host string, err error) error {
	if err == errStillFetching {
		return mtplugin.UpstreamUnavailable(what+"：上游较慢，已在后台继续取，稍后再试", host)
	}
	if err == errInternal {
		return mtplugin.UpstreamUnavailable(what+"：插件内部错误，稍后再试", host)
	}
	if errors.Is(err, errLimited) {
		// 宿主对资讯、季度财务按方法单独冷却，-32003 不连累报价，而且只有它才会过几秒再问；所以不用 asRPCError 的普通错误
		return mtplugin.UpstreamUnavailable(what+"：正在等上游的额度，稍后再试", host)
	}
	return asRPCError(what, err)
}
