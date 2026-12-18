package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
)

// 同花顺金融数据 REST 接口。基址只在测试里替换，不开放成配置项。
const (
	defaultBaseURL = "https://fuyao.aicubes.cn"
	keyHelpURL     = "https://fuyao.aicubes.cn/admin/"
	userAgent      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36"

	maxBody          = 64 << 20         // 单个 JSON 响应上限
	rateLimitPause   = 10 * time.Minute // 退避 3 次后仍被限流：冷却时长
	defaultPerSecond = 2.0
	// requestTimeout 是单次 JSON 请求的超时。T3 实测（2026-12-18 盘中）：正常 0.15–0.6 秒，上游 504 约 6 秒返回。
	// 宿主一次 dataset.fetch 总共 60 秒，遇到 -32003 时在里面最多试 4 次、退避 1+3+10 秒，超过 60 秒就结束插件进程
	// （原来 30 秒时实测出现过）。插件只有一个工作进程，排队等待也算在这 60 秒里，所以留足余量：
	// 8 秒时 4 次尝试加退避最多 46 秒。Parquet 下载用另一个客户端，不受影响。
	requestTimeout = 8 * time.Second
)

// 被限流（4001 / HTTP 429）时的退避间隔：1、2、4 秒，最多重试 3 次。
var rateLimitBackoff = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}

// envelope 是同花顺的统一响应信封：HTTP 200 不代表成功，要看 code == 0。
type envelope struct {
	Code      int             `json:"code"`
	Message   string          `json:"message"`
	RequestID string          `json:"request_id"`
	Data      json.RawMessage `json:"data"`
}

// apiError 保留同花顺业务码，调用方可按业务码分别处理（如 3001 表示代码全部无效）；
// 返回给宿主时按 Unwrap 出来的协议错误码处理。
type apiError struct {
	code int
	rpc  *mtplugin.Error
}

func (e *apiError) Error() string { return e.rpc.Message }
func (e *apiError) Unwrap() error { return e.rpc }

// upstreamCode 返回 err 里的同花顺业务码（没有时为 0）。
func upstreamCode(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.code
	}
	return 0
}

type client struct {
	base    string
	host    string
	key     string
	http    *http.Client
	limiter *mtplugin.Limiter
	health  *mtplugin.Health
	auth    *authTracker
	pause   *pauseGate
	sleep   func(ctx context.Context, d time.Duration) error
	now     func() time.Time
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pauseGate 记录限流冷却的到期时间（跨配置重载保留）。冷却判断用插件自己的时钟，
// Health.Cooldown 只用来在 health.check 里展示。
type pauseGate struct {
	mu    sync.Mutex
	until time.Time
}

func (g *pauseGate) get() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.until
}

func (g *pauseGate) set(t time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.until = t
}

func newClient(base, key string, perSecond float64, transport http.RoundTripper, health *mtplugin.Health, auth *authTracker, pause *pauseGate) *client {
	u, _ := url.Parse(base)
	if perSecond <= 0 {
		perSecond = defaultPerSecond
	}
	burst := int(perSecond)
	if burst < 1 {
		burst = 1
	}
	return &client{
		base:    strings.TrimRight(base, "/"),
		host:    u.Hostname(),
		key:     key,
		http:    &http.Client{Transport: transport, Timeout: requestTimeout},
		limiter: mtplugin.NewLimiter(perSecond*60, burst),
		health:  health,
		auth:    auth,
		pause:   pause,
		sleep:   sleepCtx,
		now:     time.Now,
	}
}

// get 调用一个 GET 接口，把 data 解码进 out。capability 是这次调用对应的能力名（数据集 ID 等），
// 未授权时带给宿主，宿主按它隐藏对应模块。
func (c *client) get(ctx context.Context, path string, q url.Values, capability string, out any) error {
	if c.key == "" {
		return mtplugin.NotConfigured("填写同花顺 API Key 后启用（申请地址 " + keyHelpURL + "）")
	}
	for attempt := 0; ; attempt++ {
		if until := c.pause.get(); c.now().Before(until) {
			return c.rateLimited(until)
		}
		if err := c.limiter.Wait(ctx); err != nil {
			return err
		}
		env, status, err := c.do(ctx, path, q)
		if err != nil {
			if ctx.Err() == nil {
				logf("同花顺 %s 请求失败：%s", path, err.Error()) // 错误信息里没有地址和 Key，只有原因
			}
			return err
		}
		if status == http.StatusTooManyRequests || env.Code == 4001 {
			logf("同花顺 %s 被限流（HTTP %d，code %d，第 %d 次）%s", path, status, env.Code, attempt+1, requestTag(env.RequestID))
			if attempt >= len(rateLimitBackoff) {
				until := c.now().Add(rateLimitPause)
				c.pause.set(until)
				c.health.Cooldown(c.host, until)
				return c.rateLimited(until)
			}
			if err := c.sleep(ctx, rateLimitBackoff[attempt]); err != nil {
				return err
			}
			continue
		}
		if env.Code != 0 {
			// 失败一律记一行（插件页可见最近 50 行）：接口路径、业务码、请求标识，便于按请求标识向同花顺排查。
			logf("同花顺 %s 返回 code %d%s", path, env.Code, requestTag(env.RequestID))
			return c.mapCode(env, capability)
		}
		c.auth.ok(capability)
		if out == nil || len(env.Data) == 0 || string(env.Data) == "null" {
			return nil
		}
		if err := json.Unmarshal(env.Data, out); err != nil {
			return mtplugin.UpstreamUnavailable("同花顺返回的数据格式不对："+clip(err.Error(), 200)+requestTag(env.RequestID), c.host)
		}
		return nil
	}
}

// do 发出一次请求并按业务码记上游统计（同花顺的业务错误都是 HTTP 200，Health.Transport 看不出来）。
// 返回 err 时已经是给宿主的协议错误。
func (c *client) do(ctx context.Context, path string, q url.Values) (envelope, int, error) {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return envelope{}, 0, mtplugin.NewError(mtplugin.CodeInternal, "构造请求失败", nil)
	}
	req.Header.Set("X-api-key", c.key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	start := c.now()
	resp, err := c.http.Do(req)
	if err != nil {
		c.health.Record(c.host, 0, c.now().Sub(start), err)
		if ctx.Err() != nil {
			return envelope{}, 0, ctx.Err()
		}
		return envelope{}, 0, mtplugin.UpstreamUnavailable("连不上同花顺接口："+netReason(err), c.host)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	elapsed := c.now().Sub(start)
	if err != nil {
		c.health.Record(c.host, 0, elapsed, err)
		return envelope{}, 0, mtplugin.UpstreamUnavailable("读取同花顺响应失败："+netReason(err), c.host)
	}
	if len(body) > maxBody {
		c.health.Record(c.host, resp.StatusCode, elapsed, nil)
		return envelope{}, 0, mtplugin.UpstreamUnavailable("同花顺响应超过 64MB，已放弃", c.host)
	}
	var env envelope
	jsonErr := json.Unmarshal(body, &env)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		c.health.Record(c.host, http.StatusTooManyRequests, elapsed, nil)
		return env, resp.StatusCode, nil
	case resp.StatusCode != http.StatusOK && jsonErr != nil:
		c.health.Record(c.host, resp.StatusCode, elapsed, nil)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return envelope{}, 0, mtplugin.NewError(mtplugin.CodeServerError, fmt.Sprintf("同花顺接口拒绝访问（HTTP %d）", resp.StatusCode), nil)
		}
		return envelope{}, 0, mtplugin.UpstreamUnavailable(fmt.Sprintf("同花顺接口暂时不可用（HTTP %d）", resp.StatusCode), c.host)
	case jsonErr != nil:
		c.health.Record(c.host, http.StatusBadGateway, elapsed, nil)
		return envelope{}, 0, mtplugin.UpstreamUnavailable("同花顺返回的不是合法 JSON", c.host)
	}
	c.health.Record(c.host, healthStatus(env.Code), elapsed, nil)
	return env, resp.StatusCode, nil
}

// healthStatus 把业务码折算成 HTTP 状态码记进上游统计：限流记 429，认证与授权失败记 403，服务端异常记 5xx。
func healthStatus(code int) int {
	switch {
	case code == 4001:
		return http.StatusTooManyRequests
	case code >= 2001 && code <= 2004:
		return http.StatusForbidden
	case code >= 5000 && code < 6000:
		return http.StatusServiceUnavailable
	}
	return http.StatusOK
}

// mapCode 把同花顺业务码翻译成协议 v2 的标准错误码：
//
//	1xxx 参数错误 → -32602；2001 未认证 → -32001（Key 要重填）；2002/2003/2004 无权限 → -32002（带能力名，宿主 24 小时后再试）；
//	3001 标的不存在 → -32000；3002/4040 数据尚未准备 → -32000（不回空行，免得被读成“今天 0 只”）；3004 → -32004；
//	5xxx 服务端异常 → -32003（宿主退避重试）。
func (c *client) mapCode(env envelope, capability string) error {
	tag := requestTag(env.RequestID)
	msg := clip(strings.TrimSpace(env.Message), 120)
	if msg != "" {
		msg = "：" + msg
	}
	var rpc *mtplugin.Error
	switch code := env.Code; {
	case code >= 1000 && code < 2000:
		rpc = mtplugin.InvalidParams(fmt.Sprintf("同花顺参数错误（code %d）%s%s", code, msg, tag))
	case code == 2001:
		rpc = mtplugin.NotConfigured(fmt.Sprintf("同花顺 API Key 未通过认证（code 2001），请在设置里检查 Key%s", tag))
	case code == 2002 || code == 2003 || code == 2004:
		c.auth.denied(capability)
		rpc = mtplugin.Unauthorized(fmt.Sprintf("当前同花顺 Key 未获授权：%s（code %d）%s", capability, code, tag), capability)
	case code == 3001:
		rpc = mtplugin.NewError(mtplugin.CodeServerError, fmt.Sprintf("同花顺没有这个标的（code 3001）%s", tag), nil)
	case code == 3002 || code == 4040:
		rpc = mtplugin.NewError(mtplugin.CodeServerError, fmt.Sprintf("同花顺数据尚未准备好（code %d），稍后再查%s", code, tag), nil)
	case code == 3004:
		rpc = mtplugin.NewError(mtplugin.CodeUnsupported, fmt.Sprintf("同花顺不支持该标的类型（code 3004）%s", tag), nil)
	case code >= 5000 && code < 6000:
		rpc = mtplugin.UpstreamUnavailable(fmt.Sprintf("同花顺服务端异常（code %d）%s", code, tag), c.host)
	default:
		rpc = mtplugin.NewError(mtplugin.CodeServerError, fmt.Sprintf("同花顺返回错误（code %d）%s%s", code, msg, tag), nil)
	}
	return &apiError{code: env.Code, rpc: rpc}
}

func (c *client) rateLimited(until time.Time) error {
	sec := int(until.Sub(c.now()).Seconds() + 0.999)
	if sec < 1 {
		sec = 1
	}
	return mtplugin.RateLimited(fmt.Sprintf("同花顺接口限流，冷却到 %s", until.In(shanghai).Format("15:04:05")), sec, c.host)
}

func requestTag(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	return "（请求标识 " + clip(id, 64) + "）"
}

// netReason 只取网络错误的内层原因：*url.Error 的文本里带完整地址，预签名地址不能进日志和错误信息。
func netReason(err error) string {
	var ue *url.Error
	for errors.As(err, &ue) {
		if ue.Timeout() {
			return "超时"
		}
		err = ue.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "超时"
	}
	return clip(err.Error(), 200)
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
