package mtplugin

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// health.check 的整体状态。
const (
	StatusOK            = "ok"
	StatusDegraded      = "degraded"
	StatusDown          = "down"
	StatusNotConfigured = "not_configured"
)

// health.check 结果的上限（与协议 Schema 一致），超出部分由 BuildHealthReport 截断。
const (
	maxHealthMessage      = 500
	maxHealthUpstreams    = 50
	maxHealthUnauthorized = 200
)

// HealthReport 是 health.check 的返回（协议 v2）。
type HealthReport struct {
	Status       string     `json:"status"`
	Message      string     `json:"message,omitempty"`
	Unauthorized []string   `json:"unauthorized,omitempty"`
	Upstreams    []Upstream `json:"upstreams"`
}

// Upstream 是单个上游主机的请求统计。时间一律 UTC RFC3339。
type Upstream struct {
	Host          string  `json:"host"`
	Requests      int64   `json:"requests"`
	Failures      int64   `json:"failures"`
	Forbidden     int64   `json:"forbidden"`
	RateLimited   int64   `json:"rateLimited"`
	LastStatus    int     `json:"lastStatus"`
	LastMs        int64   `json:"lastMs"`
	LastAt        *string `json:"lastAt"`
	CooldownUntil *string `json:"cooldownUntil"`
}

// Health 记录各上游主机的请求统计与冷却状态，并发安全。
type Health struct {
	mu  sync.Mutex
	m   map[string]*upstreamState
	now func() time.Time
}

type upstreamState struct {
	requests, failures, forbidden, rateLimited int64
	lastStatus                                 int
	lastMs                                     int64
	lastAt                                     time.Time
	cooldownUntil                              time.Time
}

// NewHealth 创建空的上游统计。
func NewHealth() *Health {
	return &Health{m: map[string]*upstreamState{}, now: time.Now}
}

func (h *Health) state(host string) *upstreamState {
	if h.m == nil {
		h.m = map[string]*upstreamState{}
	}
	s := h.m[host]
	if s == nil {
		s = &upstreamState{}
		h.m[host] = s
	}
	return s
}

func (h *Health) clock() time.Time {
	if h.now == nil {
		return time.Now()
	}
	return h.now()
}

// Record 记录一次上游请求：status 为 HTTP 状态码（请求未拿到响应时为 0），err 为网络错误。
// 403 记为 forbidden、429 记为 rateLimited；它们与 5xx、网络错误一样计入 failures。
func (h *Health) Record(host string, status int, elapsed time.Duration, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.state(host)
	s.requests++
	s.lastStatus = status
	s.lastMs = elapsed.Milliseconds()
	s.lastAt = h.clock()
	switch {
	case status == http.StatusForbidden:
		s.forbidden++
		s.failures++
	case status == http.StatusTooManyRequests:
		s.rateLimited++
		s.failures++
	case err != nil || status == 0 || status >= 500:
		s.failures++
	}
}

// Cooldown 让某个上游冷却到 until（例如被限流或连续失败后熔断）。
func (h *Health) Cooldown(host string, until time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.state(host).cooldownUntil = until
}

// InCooldown 返回上游是否处于冷却期及冷却到期时间。
func (h *Health) InCooldown(host string) (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.m[host]
	if s == nil || !s.cooldownUntil.After(h.clock()) {
		return time.Time{}, false
	}
	return s.cooldownUntil, true
}

// Snapshot 返回按主机名排序的统计快照。
func (h *Health) Snapshot() []Upstream {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock()
	out := make([]Upstream, 0, len(h.m))
	for host, s := range h.m {
		u := Upstream{Host: host, Requests: s.requests, Failures: s.failures, Forbidden: s.forbidden,
			RateLimited: s.rateLimited, LastStatus: s.lastStatus, LastMs: s.lastMs}
		if !s.lastAt.IsZero() {
			t := s.lastAt.UTC().Format(time.RFC3339)
			u.LastAt = &t
		}
		if s.cooldownUntil.After(now) {
			t := s.cooldownUntil.UTC().Format(time.RFC3339)
			u.CooldownUntil = &t
		}
		out = append(out, u)
	}
	slices.SortFunc(out, func(a, b Upstream) int { return strings.Compare(a.Host, b.Host) })
	return out
}

// BuildHealthReport 合成 health.check 结果：插件自报的状态优先；没有自报时，
// 没有上游记录为 ok，全部上游都在冷却或最近一次失败为 down，部分失败为 degraded。
func BuildHealthReport(st StatusReport, ups []Upstream) HealthReport {
	if ups == nil {
		ups = []Upstream{}
	}
	if len(ups) > maxHealthUpstreams {
		ups = ups[:maxHealthUpstreams]
	}
	msg := []rune(st.Message)
	if len(msg) > maxHealthMessage {
		msg = msg[:maxHealthMessage]
	}
	unauth := st.Unauthorized
	if len(unauth) > maxHealthUnauthorized {
		unauth = unauth[:maxHealthUnauthorized]
	}
	r := HealthReport{Status: st.Status, Message: string(msg), Unauthorized: unauth, Upstreams: ups}
	if r.Status != "" {
		return r
	}
	bad := 0
	for _, u := range ups {
		if u.CooldownUntil != nil || u.LastStatus == 0 || u.LastStatus == http.StatusForbidden ||
			u.LastStatus == http.StatusTooManyRequests || u.LastStatus >= 500 {
			bad++
		}
	}
	switch {
	case len(ups) == 0 || bad == 0:
		r.Status = StatusOK
	case bad == len(ups):
		r.Status = StatusDown
	default:
		r.Status = StatusDegraded
	}
	return r
}

// Transport 返回一个记录上游统计的 http.RoundTripper（按请求的主机名计数）。base 为 nil 时用
// http.DefaultTransport。处于冷却期的主机直接返回 ErrCooldown，不发出请求。
func (h *Health) Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &healthTransport{h: h, base: base}
}

// ErrCooldown 表示目标上游处于冷却期，请求未发出。
var ErrCooldown = errors.New("上游处于冷却期，请求未发出")

type healthTransport struct {
	h    *Health
	base http.RoundTripper
}

func (t *healthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Hostname()
	if _, cooling := t.h.InCooldown(host); cooling {
		return nil, ErrCooldown
	}
	start := time.Now()
	resp, err := t.base.RoundTrip(req)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	t.h.Record(host, status, time.Since(start), err)
	return resp, err
}
