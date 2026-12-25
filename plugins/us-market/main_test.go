package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
	"github.com/maitu-labs/maitu-plugins/sdk/schema"
)

type rpcResp struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func TestManifest(t *testing.T) {
	if err := schema.ValidateJSON(schema.Manifest, "", manifest); err != nil {
		t.Fatal(err)
	}
	var m struct {
		MaxBatch int `json:"maxBatch"`
	}
	_ = json.Unmarshal(manifest, &m)
	if m.MaxBatch != maxBatch {
		t.Fatalf("plugin.json 的 maxBatch %d 与代码 %d 不一致", m.MaxBatch, maxBatch)
	}
}

// 按宿主的方式走一遍：initialize（v2）→ 每个方法 → health.check → shutdown，回包逐个用协议 Schema 校验。
func TestProtocolV2Contract(t *testing.T) {
	clock := &fakeClock{t: regularNow}
	f := newFake(t, clock)
	f.yahoo = nil
	nl, ol := fakeDirectory(1200)
	f.nasdaq = map[string]string{"nasdaqlisted.txt": nl, "otherlisted.txt": ol}
	f.smart = `v_hint="us~aapl.oq~苹果~pg~GP"`
	srv := httptest.NewServer(f)
	defer srv.Close()
	b := bases{Yahoo: srv.URL, TencentQt: srv.URL, TencentK: srv.URL, Smartbox: srv.URL, EMDelay: srv.URL, EMHis: srv.URL, Nasdaq: srv.URL}
	p, _ := newPlugin(b, options{client: srv.Client(), now: clock.now, noLimit: true})

	now := regularNow.UnixMilli()
	calls := []struct {
		method, params, def string
	}{
		{"initialize", `{"protocol":2,"hostVersion":"main-abc1234","config":{"provider":"","api_key":""}}`, ""},
		{"market.meta", `{"market":"US"}`, "market.meta.result"},
		{"market.calendar", `{"market":"US","from":"2026-11-20","to":"2026-12-31"}`, "market.calendar.result"},
		{"securities.list", `{"market":"US"}`, "securities.list.result"},
		{"securities.search", `{"market":"US","q":"苹果","limit":5}`, "securities.search.result"},
		{"quotes.snapshot", `{"market":"US","symbols":["AAPL","BABA","SPX"]}`, "quotes.snapshot.result"},
		{"bars.daily", `{"market":"US","symbol":"AAPL","from":"2026-12-01","to":"2026-12-17","adjust":"none"}`, "bars.daily.result"},
		{"bars.intraday", fmt.Sprintf(`{"market":"US","symbol":"AAPL","period":"1m","from":%d,"to":%d}`, now-3600000, now), "bars.intraday.result"},
		{"corporate.actions", `{"market":"US","symbol":"AAPL","from":"2020-01-01"}`, "corporate.actions.result"},
		{"fundamentals.snapshot", `{"market":"US","symbols":["AAPL"]}`, "fundamentals.snapshot.result"},
		{"health.check", `{}`, ""},
		{"quotes.snapshot", `{"market":"HK","symbols":["AAPL"]}`, ""},
		{"bars.daily", `{"market":"US","symbol":"AAPL","from":"2026-12-01","to":"2026-12-17","adjust":"backward"}`, ""},
		{"no.such", `{}`, ""},
		{"shutdown", `null`, ""},
	}
	var in strings.Builder
	for i, c := range calls {
		fmt.Fprintf(&in, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`+"\n", i+1, c.method, c.params)
		if err := schema.ValidateJSON(schema.RPC, "request", []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, i+1, c.method, c.params))); err != nil {
			t.Fatal(err)
		}
		if c.def != "" {
			if err := schema.ValidateJSON(schema.MarketSource, strings.TrimSuffix(c.def, ".result")+".params", []byte(c.params)); err != nil {
				t.Fatalf("%s 的参数不符合 Schema：%v", c.method, err)
			}
		}
	}
	p.MaxConcurrency = 1 // 请求一次全喂进去、按顺序核对响应；并行见 concurrent_test.go
	var out bytes.Buffer
	if err := p.ServeIO(context.Background(), strings.NewReader(in.String()), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(calls) {
		t.Fatalf("应有 %d 条响应，得到 %d", len(calls), len(lines))
	}
	for i, line := range lines {
		if err := schema.ValidateJSON(schema.RPC, "response", []byte(line)); err != nil {
			t.Fatalf("第 %d 条不符合 JSON-RPC Schema：%v", i+1, err)
		}
		var r rpcResp
		_ = json.Unmarshal([]byte(line), &r)
		c := calls[i]
		switch {
		case c.method == "initialize":
			if err := schema.ValidateJSON(schema.Lifecycle, "initializeResult", r.Result); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(r.Result), `"protocolVersion":2`) || !strings.Contains(string(r.Result), `"markets":["US"]`) {
				t.Fatalf("v2 initialize 应回协议版本与市场：%s", r.Result)
			}
		case c.method == "health.check":
			if err := schema.ValidateJSON(schema.Lifecycle, "healthCheckResult", r.Result); err != nil {
				t.Fatal(err)
			}
		case c.def != "":
			if r.Error != nil {
				t.Fatalf("%s 失败：%+v", c.method, r.Error)
			}
			if err := schema.ValidateJSON(schema.MarketSource, c.def, r.Result); err != nil {
				t.Fatalf("%s 回包不符合 Schema：%v\n%s", c.method, err, r.Result)
			}
		}
	}
	wantErr := map[int]int{12: mtplugin.CodeInvalidParams, 13: mtplugin.CodeUnsupported, 14: mtplugin.CodeMethodNotFound}
	for idx, code := range wantErr {
		var r rpcResp
		_ = json.Unmarshal([]byte(lines[idx-1]), &r)
		if r.Error == nil || r.Error.Code != code {
			t.Errorf("第 %d 条应回错误码 %d：%s", idx, code, lines[idx-1])
		}
	}
}

// 协议 v1 宿主只认 {}：本插件只在 v2 宿主上有意义，但也不能把 v1 宿主弄坏。
func TestProtocolV1Initialize(t *testing.T) {
	p, _ := newPlugin(prodBases, options{})
	var out bytes.Buffer
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":1,"config":{}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"health.check","params":{}}` + "\n"
	if err := p.ServeIO(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var r rpcResp
	_ = json.Unmarshal([]byte(lines[0]), &r)
	if string(r.Result) != "{}" {
		t.Fatalf("v1 initialize 应回 {}：%s", lines[0])
	}
	_ = json.Unmarshal([]byte(lines[1]), &r)
	if !strings.Contains(string(r.Result), `"status":"ok"`) || !strings.Contains(string(r.Result), "非交易所授权数据") {
		t.Fatalf("没有发过请求时 health 应为 ok 并带数据说明：%s", r.Result)
	}
}

func TestProviderPlaceholder(t *testing.T) {
	p, s := newPlugin(prodBases, options{})
	var out bytes.Buffer
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":2,"hostVersion":"0.1.0","config":{"provider":"massive","api_key":"secret-value"}}}` + "\n"
	if err := p.ServeIO(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	st := s.status()
	if !strings.Contains(st.Message, "付费源还没有接入") || strings.Contains(st.Message, "secret-value") {
		t.Fatalf("填了付费源应提示暂未接入，且不能泄露 Key：%+v", st)
	}
}

func TestOptionsFromEnv(t *testing.T) {
	t.Setenv("US_MARKET_TEST_BLOCK", "tencent, eastmoney")
	t.Setenv("US_MARKET_TEST_LAG", "tencent:600,bad,yahoo:x")
	t.Setenv("US_MARKET_CHECK_SEC", "10")
	opt := optionsFromEnv(func(string, ...any) {})
	if !opt.blocked["tencent"] || !opt.blocked["eastmoney"] || len(opt.blocked) != 2 {
		t.Fatalf("屏蔽列表不对：%v", opt.blocked)
	}
	if opt.lag["tencent"].Seconds() != 600 || len(opt.lag) != 1 {
		t.Fatalf("模拟延迟不对：%v", opt.lag)
	}
	if opt.checkEvery != 0 {
		t.Fatalf("比对间隔小于 30 秒应忽略：%v", opt.checkEvery)
	}
}

func TestBlockedSourceRecordsForbidden(t *testing.T) {
	f, _, clock := testService(t, regularNow, nil)
	srv := httptest.NewServer(f)
	defer srv.Close()
	b := bases{Yahoo: srv.URL, TencentQt: srv.URL, TencentK: srv.URL, Smartbox: srv.URL, EMDelay: srv.URL, EMHis: srv.URL, Nasdaq: srv.URL}
	_, s := newPlugin(b, options{client: srv.Client(), now: clock.now, noLimit: true, blocked: map[string]bool{srcTencent: true}})
	r, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL", "BABA"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range r.Items {
		if q.Source != srcEastmoney {
			t.Fatalf("模拟腾讯被封时应切到东财：%+v", q)
		}
	}
	if f.hitsOf("tencent") != 0 {
		t.Fatal("被屏蔽的源不应真的发请求")
	}
	if up := upstreamOf(health(s), "qt.gtimg.cn"); up == nil || up.Forbidden == 0 {
		t.Fatalf("应记为 403：%+v", up)
	}
}
