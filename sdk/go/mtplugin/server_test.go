package mtplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *Error          `json:"error"`
}

// run 把请求逐行喂给插件，返回每一行响应。
func run(t *testing.T, p *Plugin, lines ...string) []rpcResp {
	t.Helper()
	var out bytes.Buffer
	if err := p.ServeIO(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatalf("ServeIO: %v", err)
	}
	var resps []rpcResp
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if l == "" {
			continue
		}
		var r rpcResp
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("响应不是合法 JSON：%q", l)
		}
		if r.JSONRPC != "2.0" {
			t.Fatalf("jsonrpc 字段应为 2.0：%q", l)
		}
		resps = append(resps, r)
	}
	return resps
}

func TestInitializeV1ReturnsEmptyObject(t *testing.T) {
	p := New("demo", "0.1.0")
	var got Init
	p.OnInit = func(_ context.Context, in Init) error { got = in; return nil }
	r := run(t, p, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":1,"config":{"token":"x","n":3,"on":true}}}`)
	if len(r) != 1 || r[0].Error != nil || string(r[0].Result) != "{}" {
		t.Fatalf("v1 initialize 应返回 {}：%+v", r)
	}
	if got.Protocol != 1 || got.Config["token"] != "x" || got.Config["n"] != "3" || got.Config["on"] != "true" {
		t.Fatalf("配置未正确下发：%+v", got)
	}
	if p.Protocol() != 1 || p.Config()["token"] != "x" {
		t.Fatalf("协商版本或配置错误：%d %v", p.Protocol(), p.Config())
	}
}

func TestInitializeV2Negotiates(t *testing.T) {
	p := New("demo", "0.1.0")
	p.Capabilities = []string{"quotes"}
	p.Markets = []string{"US"}
	r := run(t, p, `{"jsonrpc":"2.0","id":7,"method":"initialize","params":{"protocol":2,"hostVersion":"1.9.0","config":{}}}`)
	var res InitResult
	if err := json.Unmarshal(r[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	if string(r[0].ID) != "7" || res.ProtocolVersion != 2 || res.Capabilities[0] != "quotes" || res.Markets[0] != "US" {
		t.Fatalf("v2 协商结果错误：%s", r[0].Result)
	}
	// 宿主请求更高版本时取较小值。
	r = run(t, p, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":9}}`)
	_ = json.Unmarshal(r[0].Result, &res)
	if res.ProtocolVersion != ProtocolVersion {
		t.Fatalf("应降到 SDK 支持的最高版本：%s", r[0].Result)
	}
	// 插件只实现 v1 时，即使宿主发 2 也只回 {}。
	p.MaxProtocol = 1
	r = run(t, p, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":2}}`)
	if string(r[0].Result) != "{}" {
		t.Fatalf("v1 插件应回 {}：%s", r[0].Result)
	}
}

func TestInitializeErrorAndNullParams(t *testing.T) {
	p := New("demo", "0.1.0")
	r := run(t, p, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":null}`)
	if r[0].Error != nil || string(r[0].Result) != "{}" {
		t.Fatalf("params 为 null 时按 v1 处理：%+v", r[0])
	}
	p.OnInit = func(context.Context, Init) error { return NotConfigured("请先填写 API Key") }
	r = run(t, p, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":2}}`)
	if r[0].Error == nil || r[0].Error.Code != CodeNotConfigured {
		t.Fatalf("OnInit 错误应透传：%+v", r[0])
	}
}

type echoReq struct {
	Text string `json:"text"`
}

func TestHandlersAndErrors(t *testing.T) {
	p := New("demo", "0.1.0")
	Handle(p, "echo", func(_ context.Context, req echoReq) (map[string]string, error) {
		return map[string]string{"text": req.Text}, nil
	})
	Handle(p, "limited", func(context.Context, struct{}) (any, error) {
		return nil, RateLimited("上游限流", 600, "push2his.eastmoney.com")
	})
	Handle(p, "plain", func(context.Context, struct{}) (any, error) { return nil, errors.New("boom") })
	Handle(p, "panics", func(context.Context, struct{}) (any, error) { panic("oops") })
	Handle(p, "nothing", func(context.Context, struct{}) (any, error) { return nil, nil })
	r := run(t, p,
		`{"jsonrpc":"2.0","id":1,"method":"echo","params":{"text":"hi"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"echo","params":{"text":3}}`,
		`{"jsonrpc":"2.0","id":3,"method":"nope"}`,
		`{"jsonrpc":"2.0","id":4,"method":"limited"}`,
		`{"jsonrpc":"2.0","id":5,"method":"plain"}`,
		`{"jsonrpc":"2.0","id":6,"method":"panics"}`,
		`{"jsonrpc":"2.0","id":"s","method":"nothing"}`,
		`{"jsonrpc":"2.0","method":"echo","params":{"text":"notification"}}`,
		`not json`,
		`{"jsonrpc":"2.0","id":8}`,
	)
	if len(r) != 9 {
		t.Fatalf("应有 9 条响应（通知不回复），实际 %d", len(r))
	}
	if string(r[0].Result) != `{"text":"hi"}` {
		t.Fatalf("echo 结果错误：%s", r[0].Result)
	}
	wantCodes := []int{0, CodeInvalidParams, CodeMethodNotFound, CodeRateLimited, CodeInternal, CodeInternal, 0, CodeParseError, CodeInvalidRequest}
	for i, want := range wantCodes {
		got := 0
		if r[i].Error != nil {
			got = r[i].Error.Code
		}
		if got != want {
			t.Fatalf("第 %d 条错误码 %d，期望 %d：%+v", i, got, want, r[i])
		}
	}
	data, _ := json.Marshal(r[3].Error.Data)
	if string(data) != `{"retryAfterSec":600,"upstream":"push2his.eastmoney.com"}` {
		t.Fatalf("限流 data 错误：%s", data)
	}
	if string(r[6].ID) != `"s"` || string(r[6].Result) != "{}" {
		t.Fatalf("字符串 id 应原样返回，nil 结果应为 {}：%+v", r[6])
	}
	if string(r[7].ID) != "null" {
		t.Fatalf("解析错误的 id 应为 null：%s", r[7].ID)
	}
}

func TestShutdownStopsLoop(t *testing.T) {
	p := New("demo", "0.1.0")
	r := run(t, p,
		`{"jsonrpc":"2.0","id":1,"method":"shutdown","params":null}`,
		`{"jsonrpc":"2.0","id":2,"method":"health.check"}`,
	)
	if len(r) != 1 || string(r[0].Result) != "{}" {
		t.Fatalf("shutdown 后应停止处理：%+v", r)
	}
}

func TestBuiltinHealthCheck(t *testing.T) {
	p := New("demo", "0.1.0")
	r := run(t, p, `{"jsonrpc":"2.0","id":1,"method":"health.check"}`)
	var rep HealthReport
	if err := json.Unmarshal(r[0].Result, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Status != StatusOK || rep.Upstreams == nil {
		t.Fatalf("没有上游时应为 ok 且 upstreams 为空数组：%s", r[0].Result)
	}
	p.Status = func(context.Context) StatusReport {
		return StatusReport{Status: StatusNotConfigured, Message: "未填写 Key"}
	}
	r = run(t, p, `{"jsonrpc":"2.0","id":1,"method":"health.check"}`)
	_ = json.Unmarshal(r[0].Result, &rep)
	if rep.Status != StatusNotConfigured || rep.Message != "未填写 Key" {
		t.Fatalf("自报状态应优先：%s", r[0].Result)
	}
	// 插件可以覆盖内置 health.check。
	Handle(p, "health.check", func(context.Context, struct{}) (HealthReport, error) {
		return HealthReport{Status: StatusDegraded, Upstreams: []Upstream{}}, nil
	})
	r = run(t, p, `{"jsonrpc":"2.0","id":1,"method":"health.check"}`)
	_ = json.Unmarshal(r[0].Result, &rep)
	if rep.Status != StatusDegraded {
		t.Fatalf("自定义 health.check 应生效：%s", r[0].Result)
	}
}

func TestLargeLine(t *testing.T) {
	p := New("demo", "0.1.0")
	Handle(p, "echo", func(_ context.Context, req echoReq) (int, error) { return len(req.Text), nil })
	big := strings.Repeat("a", 1<<20) // 1MB，远超 bufio.Scanner 默认的 64KB
	r := run(t, p, `{"jsonrpc":"2.0","id":1,"method":"echo","params":{"text":"`+big+`"}}`)
	if string(r[0].Result) != "1048576" {
		t.Fatalf("大消息处理错误：%s", r[0].Result)
	}
}

func TestFromManifest(t *testing.T) {
	p, m, err := FromManifest([]byte(`{"name":"us-market","kind":"market_source","version":"0.3.1","protocolVersion":2,"markets":["US"],"capabilities":["quotes"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "us-market" || p.Version != "0.3.1" || p.MaxProtocol != 2 || m.Kind != "market_source" || p.Markets[0] != "US" {
		t.Fatalf("清单解析错误：%+v %+v", p, m)
	}
	p, _, _ = FromManifest([]byte(`{"name":"hello","kind":"metric_source","version":"0.1.0"}`))
	if p.MaxProtocol != 1 {
		t.Fatalf("未声明 protocolVersion 时应按 v1：%d", p.MaxProtocol)
	}
	if _, _, err := FromManifest([]byte(`{"name":""}`)); err == nil {
		t.Fatal("缺少 name/version 应报错")
	}
}

func TestReservedMethodsPanic(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("注册 initialize 应 panic")
		}
	}()
	New("demo", "0.1.0").Handle("initialize", nil)
}
