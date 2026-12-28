package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
)

// 通用浏览器 UA，不带任何个人信息。
const userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36"

const (
	maxBody        = 16 << 20
	requestTimeout = 12 * time.Second
	// limiterWait 是报价类请求等令牌的上限：等不到就当作这个源暂时不可用，交给备用源。
	limiterWait = 3 * time.Second
	// patientWait 是 K 线、清单这类不赶时间的请求等令牌的上限（宿主单次调用 60 秒超时）。
	patientWait = 25 * time.Second
	// intradayWait 是分钟 K 单次调用的总时限，含备用源。
	intradayWait = 5 * time.Second
	// quoteTokenWait：各源的额度都用完时，报价最多再等这么久（宿主只等 10 秒）。
	quoteTokenWait = 8 * time.Second
)

type patienceKey struct{}

// patient 标记这次调用不赶时间：限速时多等一会儿，而不是马上换备用源。
func patient(ctx context.Context) context.Context { return patientFor(ctx, patientWait) }

func patientFor(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, patienceKey{}, d)
}

// upstream 是一个上游接口：独立限速、连续失败熔断、统计计入 health.check（按真实主机名）。
type upstream struct {
	name     string // 内部源名：yahoo、tencent、eastmoney……（报价的 source 字段）
	host     string // 上游主机名，health.check 按它汇总
	base     string // 地址前缀（测试时换成本地假服务）
	referer  string
	limiter  *mtplugin.Limiter
	failMax  int           // 连续失败多少次后熔断
	cooldown time.Duration // 熔断时长

	mu            sync.Mutex
	fails         int
	limitedUntil  time.Time // 只记 HTTP 429，分钟线需区分上游限流和本地排队。
	cooldownUntil time.Time // 按 fetcher.now 计；health.check 里的冷却到期时间只用于展示
}

func (u *upstream) cooling(now time.Time) (time.Time, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.cooldownUntil, now.Before(u.cooldownUntil)
}

// errSkipped 表示请求没有发出（熔断中、限速等不到令牌、测试中被屏蔽），调用方应换备用源。
var errSkipped = errors.New("请求未发出")

// errLimited 表示只是本地限速额度用完了，上游没有问题，几秒后就有。不能报成“上游不可用”（-32003）：
// 宿主连续收到 5 次会把整个插件冷却 10 分钟，快速翻几只股票就会触发。
var errLimited = fmt.Errorf("额度用完：%w", errSkipped)

type upstreamError struct {
	host   string
	status int
	err    error
}

func (e *upstreamError) Error() string {
	if e.err != nil {
		return fmt.Sprintf("%s：%v", e.host, e.err)
	}
	return fmt.Sprintf("%s：HTTP %d", e.host, e.status)
}

func (e *upstreamError) Unwrap() error { return e.err }

type fetcher struct {
	client *http.Client
	health *mtplugin.Health
	now    func() time.Time
	logf   func(string, ...any)
	// blocked 是测试用的故障注入：这些源的请求直接按 HTTP 403 处理（见 US_MARKET_TEST_BLOCK）。
	blocked map[string]bool
}

func (f *fetcher) get(ctx context.Context, u *upstream, path string) ([]byte, error) {
	wait := limiterWait
	if d, ok := ctx.Value(patienceKey{}).(time.Duration); ok {
		wait = d
	}
	status, body, err := f.fetchRaw(ctx, nil, u, u.base+path, wait)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		f.fail(u, status)
		return nil, &upstreamError{host: u.host, status: status}
	}
	f.ok(u)
	return body, nil
}

// fetchRaw 发一次 GET：熔断检查、限速、health 统计照常，但不按状态码记失败，原样交回状态码和正文，
// 由调用方决定哪些状态算失败（Yahoo quoteSummary 的 401 要先重取 crumb，404 表示“这只本来就没有”）。
// 网络错误、HTTP 200 却读不完正文，仍计一次失败。client 为 nil 时用共享客户端。
func (f *fetcher) fetchRaw(ctx context.Context, client *http.Client, u *upstream, rawURL string, wait time.Duration) (int, []byte, error) {
	if until, cooling := u.cooling(f.now()); cooling {
		return 0, nil, fmt.Errorf("%s 熔断中（到 %s）：%w", u.host, until.UTC().Format(time.RFC3339), errSkipped)
	}
	if f.blocked[u.name] {
		f.health.Record(u.host, http.StatusForbidden, 0, nil)
		f.fail(u, http.StatusForbidden)
		return 0, nil, &upstreamError{host: u.host, status: http.StatusForbidden}
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	err := u.limiter.Wait(wctx)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, fmt.Errorf("%s 限速中：%w", u.host, errLimited)
	}
	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "*/*")
	if u.referer != "" {
		req.Header.Set("Referer", u.referer)
	}
	if client == nil {
		client = f.client
	}
	start := f.now()
	resp, err := client.Do(req)
	elapsed := f.now().Sub(start)
	if errors.Is(err, errInvalidProxy) {
		return 0, nil, errInvalidProxy // 本地配置错误不计入上游熔断。
	}
	if errors.Is(err, context.Canceled) && ctx.Err() == context.Canceled {
		return 0, nil, ctx.Err() // 主动取消不计入熔断，超时仍是失败。
	}
	if err != nil {
		f.health.Record(u.host, 0, elapsed, err)
		f.fail(u, 0)
		return 0, nil, &upstreamError{host: u.host, err: trimURLError(err)}
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode == http.StatusOK && errors.Is(rerr, context.Canceled) && ctx.Err() == context.Canceled {
		return 0, nil, ctx.Err()
	}
	f.health.Record(u.host, resp.StatusCode, elapsed, rerr)
	if rerr != nil {
		if resp.StatusCode != http.StatusOK {
			return resp.StatusCode, nil, nil
		}
		f.fail(u, 0)
		return 0, nil, &upstreamError{host: u.host, err: rerr}
	}
	return resp.StatusCode, body, nil
}

// trip 立即熔断（不等连续失败次数），用于“重取一次 crumb 后仍然失效”这类再试也没用的情况。
func (f *fetcher) trip(u *upstream, why string) {
	u.mu.Lock()
	u.fails = 0
	u.cooldownUntil = f.now().Add(u.cooldown)
	u.mu.Unlock()
	f.health.Cooldown(u.host, time.Now().Add(u.cooldown))
	if f.logf != nil {
		f.logf("%s %s，熔断 %v", u.host, why, u.cooldown)
	}
}

// fail 记一次失败：403 / 429 立即熔断（被封或被限流时继续请求只会更糟），其余连续失败 failMax 次后熔断。
func (f *fetcher) fail(u *upstream, status int) {
	u.mu.Lock()
	u.fails++
	n := u.fails
	u.mu.Unlock()
	if status == http.StatusForbidden || status == http.StatusTooManyRequests || n >= u.failMax {
		u.mu.Lock()
		u.fails = 0
		u.cooldownUntil = f.now().Add(u.cooldown)
		if status == http.StatusTooManyRequests {
			u.limitedUntil = u.cooldownUntil
		}
		u.mu.Unlock()
		f.health.Cooldown(u.host, time.Now().Add(u.cooldown))
		if f.logf != nil {
			f.logf("%s 失败（HTTP %d，连续 %d 次），熔断 %v", u.host, status, n, u.cooldown)
		}
	}
}

func (f *fetcher) ok(u *upstream) {
	u.mu.Lock()
	u.fails = 0
	u.mu.Unlock()
}

// markBad 用于“HTTP 200 但内容不对”（例如被跳到登录页、返回空数据）：计一次失败。
func (f *fetcher) markBad(u *upstream) { f.fail(u, 0) }

// trimURLError 去掉 *url.Error 里的完整地址，日志与错误信息只保留主机名级别的信息。
func trimURLError(err error) error {
	msg := err.Error()
	if i := strings.LastIndex(msg, ": "); i >= 0 && strings.Contains(msg, "http") {
		return errors.New(msg[i+2:])
	}
	return err
}

// asRPCError 把上游错误转成协议错误码：上游限流 → -32029，只是本地额度用完 → -32000（见 errLimited），其余 → -32003。
func asRPCError(what string, err error) error {
	if err == nil {
		return nil
	}
	var rpc *mtplugin.Error
	if errors.As(err, &rpc) {
		return rpc
	}
	if errors.Is(err, errLimited) {
		return mtplugin.NewError(mtplugin.CodeServerError, what+"：短时间内请求太多，正在等免费源的额度，几秒后再试", nil)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return mtplugin.UpstreamUnavailable(what+"超时", "")
	}
	var ue *upstreamError
	if errors.As(err, &ue) && ue.status == http.StatusTooManyRequests {
		return mtplugin.RateLimited(what+"：上游限流", 300, ue.host)
	}
	host := ""
	if errors.As(err, &ue) {
		host = ue.host
	}
	return mtplugin.UpstreamUnavailable(what+"："+err.Error(), host)
}
