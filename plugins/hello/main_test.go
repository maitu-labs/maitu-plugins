package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mistquay/market-thermometer-plugins/sdk/schema"
)

type resp struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func serve(t *testing.T, lines ...string) ([]resp, []string) {
	t.Helper()
	var out bytes.Buffer
	if err := newPlugin().ServeIO(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	raw := strings.Split(strings.TrimSpace(out.String()), "\n")
	var rs []resp
	for _, l := range raw {
		if err := schema.ValidateJSON(schema.RPC, "response", []byte(l)); err != nil {
			t.Fatalf("响应不符合 JSON-RPC Schema：%v（%s）", err, l)
		}
		var r resp
		_ = json.Unmarshal([]byte(l), &r)
		rs = append(rs, r)
	}
	return rs, raw
}

func TestProtocolV1Lifecycle(t *testing.T) {
	rs, _ := serve(t,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":1,"config":{"offset":"2"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"metric.fetch","params":{"metric":"hello.demo","from":"2026-12-04","to":"2026-12-07"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"health.check","params":{}}`,
		`{"jsonrpc":"2.0","id":4,"method":"shutdown","params":null}`,
	)
	if len(rs) != 4 {
		t.Fatalf("应有 4 条响应：%d", len(rs))
	}
	if string(rs[0].Result) != "{}" {
		t.Fatalf("协议 v1 的 initialize 必须回 {}：%s", rs[0].Result)
	}
	// 2026-12-04 是周五，12-05/06 是周末，12-07 是周一。
	if string(rs[1].Result) != `{"points":[{"date":"2026-12-04","value":106},{"date":"2026-12-07","value":109}]}` {
		t.Fatalf("metric.fetch 结果错误：%s", rs[1].Result)
	}
	if err := schema.ValidateJSON(schema.Lifecycle, "healthCheckResult", rs[2].Result); err != nil {
		t.Fatal(err)
	}
	if string(rs[3].Result) != "{}" {
		t.Fatalf("shutdown 应回 {}：%s", rs[3].Result)
	}
}

func TestProtocolV2InitializeStaysV1(t *testing.T) {
	// hello 不声明 protocolVersion：即使宿主发 protocol 2，也按 v1 回 {}。
	rs, _ := serve(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":2,"hostVersion":"1.9.0","config":{}}}`)
	if string(rs[0].Result) != "{}" {
		t.Fatalf("hello 应保持 v1：%s", rs[0].Result)
	}
	if err := schema.ValidateJSON(schema.Lifecycle, "initializeResult", rs[0].Result); err != nil {
		t.Fatal(err)
	}
}

func TestErrors(t *testing.T) {
	rs, _ := serve(t,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":1,"config":{"offset":"abc"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"metric.fetch","params":{"metric":"other","from":"2026-12-01","to":"2026-12-02"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"metric.fetch","params":{"metric":"hello.demo","from":"bad","to":"2026-12-02"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"metric.fetch","params":{"metric":"hello.demo","from":"2000-01-01","to":"2026-12-02"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"stocks.list","params":{}}`,
	)
	want := []int{-32602, -32602, -32602, -32602, -32601}
	for i, code := range want {
		if rs[i].Error == nil || rs[i].Error.Code != code {
			t.Fatalf("第 %d 条应返回错误码 %d：%+v", i+1, code, rs[i])
		}
	}
}

func TestEmptyRange(t *testing.T) {
	r, err := demoPoints("2026-12-05", "2026-12-01", 0)
	if err != nil || r.Points == nil || len(r.Points) != 0 {
		t.Fatalf("倒置区间应返回空数组：%+v %v", r, err)
	}
}
