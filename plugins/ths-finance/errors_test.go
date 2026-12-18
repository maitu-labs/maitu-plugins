package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
)

const poolPath = "/api/a-share/special-data/limit-up-pool"

// 按 README 的错误表构造信封：业务错误时 data 为 null，HTTP 200。
func TestUpstreamCodesMapToProtocolErrors(t *testing.T) {
	cases := []struct {
		code int
		want int
	}{
		{1001, mtplugin.CodeInvalidParams},
		{1002, mtplugin.CodeInvalidParams},
		{1003, mtplugin.CodeInvalidParams},
		{1004, mtplugin.CodeInvalidParams},
		{2001, mtplugin.CodeNotConfigured},
		{2002, mtplugin.CodeUnauthorized},
		{2003, mtplugin.CodeUnauthorized},
		{2004, mtplugin.CodeUnauthorized},
		{3001, mtplugin.CodeServerError},
		{3002, mtplugin.CodeServerError},
		{3004, mtplugin.CodeUnsupported},
		{4040, mtplugin.CodeServerError},
		{5001, mtplugin.CodeUpstreamUnavailable},
		{5002, mtplugin.CodeUpstreamUnavailable},
		{5003, mtplugin.CodeUpstreamUnavailable},
	}
	for _, c := range cases {
		h := newHarness(t, day("2026-12-17 10:00"))
		h.initWithKey()
		h.up.handle(poolPath, func(w http.ResponseWriter, _ *http.Request) { writeEnvelope(w, c.code, nil) })
		r := h.call("dataset.fetch", map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"})
		h.wantErr(r, c.want)
		if !strings.Contains(r.Error.Message, "请求标识 req-") {
			t.Errorf("code %d：错误信息应保留请求标识便于排查：%s", c.code, r.Error.Message)
		}
		if c.want == mtplugin.CodeUnauthorized {
			var d struct {
				Capability string `json:"capability"`
			}
			_ = json.Unmarshal(r.Error.Data, &d)
			if d.Capability != dsLimitUp {
				t.Errorf("code %d：未授权要带上数据集名，宿主按它隐藏模块：%s", c.code, r.Error.Data)
			}
			rep := h.health()
			if !slices.Contains(rep.Unauthorized, dsLimitUp) || rep.Status == mtplugin.StatusDown {
				t.Errorf("code %d：health 应列出未授权数据集，且只因未授权不算 down：%+v", c.code, rep)
			}
		}
		if c.code == 3002 || c.code == 4040 {
			if !strings.Contains(r.Error.Message, "尚未准备好") {
				t.Errorf("数据未就绪要回普通错误而不是空行：%s", r.Error.Message)
			}
		}
		if logs := h.logs.String(); !strings.Contains(logs, poolPath) || !strings.Contains(logs, fmt.Sprintf("code %d", c.code)) || !strings.Contains(logs, "请求标识 req-") {
			t.Errorf("code %d：失败要记一行日志（接口路径、业务码、请求标识）：%s", c.code, logs)
		}
		if c.want == mtplugin.CodeUpstreamUnavailable && len(h.sleeps) != 0 {
			t.Errorf("5xxx 由宿主退避重试，插件内部不再重试：%v", h.sleeps)
		}
		h.assertNoSecretsInLogs()
	}
}

func TestUnauthorizedClearsAfterSuccess(t *testing.T) {
	h := newHarness(t, day("2026-12-17 10:00"))
	h.initWithKey()
	h.up.handle(poolPath, func(w http.ResponseWriter, _ *http.Request) { writeEnvelope(w, 2004, nil) })
	h.call("dataset.fetch", map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"})
	h.up.handle(poolPath, nil)
	h.fetch(map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"})
	if rep := h.health(); len(rep.Unauthorized) != 0 || rep.Status != mtplugin.StatusOK {
		t.Fatalf("授权恢复后应从列表里去掉：%+v", rep)
	}
}

func TestRateLimitBackoffThenCooldown(t *testing.T) {
	for _, mode := range []string{"code4001", "http429"} {
		h := newHarness(t, day("2026-12-17 10:00"))
		h.initWithKey()
		h.up.handle(poolPath, func(w http.ResponseWriter, _ *http.Request) {
			if mode == "http429" {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			writeEnvelope(w, 4001, nil)
		})
		r := h.call("dataset.fetch", map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"})
		h.wantErr(r, mtplugin.CodeRateLimited)
		var d mtplugin.RateLimitedData
		_ = json.Unmarshal(r.Error.Data, &d)
		if d.RetryAfterSec != 600 || d.Upstream != "127.0.0.1" {
			t.Fatalf("%s：应冷却 10 分钟并注明上游：%s", mode, r.Error.Data)
		}
		want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
		if !slices.Equal(h.sleeps, want) || h.up.count(poolPath) != 4 {
			t.Fatalf("%s：应按 1、2、4 秒退避后再试 3 次：sleeps=%v 请求 %d 次", mode, h.sleeps, h.up.count(poolPath))
		}
		if n := strings.Count(h.logs.String(), "同花顺 "+poolPath+" 被限流"); n != 4 {
			t.Fatalf("%s：每次被限流都要记一行日志（T3 探测 QPS 时按它找第一次 4001），实际 %d 行：%s", mode, n, h.logs.String())
		}
		// 冷却期内不再发请求，直接回 -32029（剩余秒数）。
		h.now = h.now.Add(4 * time.Minute)
		r = h.call("dataset.fetch", map[string]any{"dataset": dsStats, "date": "2026-12-17"})
		h.wantErr(r, mtplugin.CodeRateLimited)
		_ = json.Unmarshal(r.Error.Data, &d)
		if d.RetryAfterSec != 360 || h.up.total() != 4 {
			t.Fatalf("%s：冷却期内应直接返回剩余 360 秒且不发请求：%s，请求 %d 次", mode, r.Error.Data, h.up.total())
		}
		rep := h.health()
		if len(rep.Upstreams) != 1 || rep.Upstreams[0].RateLimited != 4 || rep.Upstreams[0].LastStatus != http.StatusTooManyRequests {
			t.Fatalf("%s：上游统计应记 4 次限流：%+v", mode, rep.Upstreams)
		}
		h.now = h.now.Add(7 * time.Minute)
		h.up.handle(poolPath, nil)
		h.fetch(map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"})
	}
}

func TestRateLimitRecoversWithinRetries(t *testing.T) {
	h := newHarness(t, day("2026-12-17 10:00"))
	h.initWithKey()
	n := 0
	h.up.handle(poolPath, func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			writeEnvelope(w, 4001, nil)
			return
		}
		h.up.handle(poolPath, nil)
		h.up.serve(w, r)
	})
	_, rows := h.fetch(map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"})
	if len(rows) != 1 || !slices.Equal(h.sleeps, []time.Duration{time.Second}) {
		t.Fatalf("限流一次后退避 1 秒应成功：%v %v", rows, h.sleeps)
	}
}

func TestTransportFailures(t *testing.T) {
	h := newHarness(t, day("2026-12-17 10:00"))
	h.initWithKey()
	h.up.handle(poolPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>bad gateway</html>"))
	})
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"}), mtplugin.CodeUpstreamUnavailable)
	h.up.handle(poolPath, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("not json")) })
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"}), mtplugin.CodeUpstreamUnavailable)
	h.up.handle(poolPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","request_id":"r1","data":{"item":"oops"}}`))
	})
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"}), mtplugin.CodeUpstreamUnavailable)
	if rep := h.health(); rep.Status != mtplugin.StatusOK && rep.Status != mtplugin.StatusDown && rep.Status != mtplugin.StatusDegraded {
		t.Fatalf("health 状态：%+v", rep)
	}
	// 连不上：关掉服务后请求，错误信息只有原因，没有地址。
	h.up.srv.Close()
	r := h.call("dataset.fetch", map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"})
	h.wantErr(r, mtplugin.CodeUpstreamUnavailable)
	// 只允许出现主机和端口（来自底层拨号错误），不能带路径和查询参数（预签名地址的签名在查询参数里）。
	if strings.Contains(r.Error.Message, "/api/") || strings.Contains(r.Error.Message, "date_ms") || strings.Contains(r.Error.Message, "http://") {
		t.Fatalf("网络错误信息不能带请求地址：%s", r.Error.Message)
	}
	if rep := h.health(); rep.Status != mtplugin.StatusDown {
		t.Fatalf("唯一的上游最近一次失败时应为 down：%+v", rep)
	}
	// 每次失败都记一行（插件页可见），只有接口路径和原因，不带查询参数、完整地址和 Key。
	logs := h.logs.String()
	if strings.Count(logs, "同花顺 "+poolPath+" 请求失败") < 3 {
		t.Fatalf("网络与格式错误应记日志：%s", logs)
	}
	if strings.Contains(logs, "date_ms") || strings.Contains(logs, "http://") {
		t.Fatalf("日志不能带查询参数或完整地址：%s", logs)
	}
	h.assertNoSecretsInLogs()
}

// 宿主一次 dataset.fetch 总共 60 秒，遇到 -32003 时在里面最多试 4 次、退避 1+3+10 秒；
// 单次请求超时要让 4 次尝试都落在 60 秒内，否则上游一慢宿主就结束插件进程（T3 实测 2026-12-18 盘中出现过）。
func TestRequestTimeoutFitsHostBudget(t *testing.T) {
	const hostBudget = 60 * time.Second
	if 4*requestTimeout+(1+3+10)*time.Second >= hostBudget {
		t.Fatalf("单次请求超时 %v 太长：4 次尝试加宿主退避会超过 %v", requestTimeout, hostBudget)
	}
	if c := newClient("https://example.invalid", testKey, 2, http.DefaultTransport, mtplugin.NewHealth(), &authTracker{}, &pauseGate{}); c.http.Timeout != requestTimeout {
		t.Fatalf("JSON 请求用 requestTimeout：%v", c.http.Timeout)
	}
}
