package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
	"github.com/mistquay/market-thermometer-plugins/sdk/schema"
)

// 测试只连 httptest 假服务，响应取自同花顺官方文档示例（testdata/api/，来源见 testdata/README.md），
// 不连真实服务、不需要任何 Key。
const testKey = "test-key-not-real-0123456789"

type rpcResp struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

// fakeUpstream 是假的同花顺服务：按路径返回 testdata/api 下的文档示例，也可以按路径塞自定义处理函数。
type fakeUpstream struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	hits     map[string]int
	queries  map[string][]string
	headers  []http.Header
	handlers map[string]http.HandlerFunc
}

var fixtureByPath = map[string]string{
	"/api/a-share/special-data/limit-up-pool":                "limit-up-pool.json",
	"/api/a-share/special-data/limit-down-pool":              "limit-down-pool.json",
	"/api/a-share/special-data/limit-break-pool":             "limit-break-pool.json",
	"/api/a-share/special-data/limit-up-ladder":              "limit-up-ladder.json",
	"/api/a-share/special-data/limit-up-statistics":          "limit-up-statistics.json",
	"/api/a-share/special-data/anomaly-analysis-list":        "anomaly-analysis-list.json",
	"/api/a-share/special-data/anomaly-analysis-stock":       "anomaly-analysis-stock.json",
	"/api/news/anomaly/analysis":                             "news-anomaly-analysis.json",
	"/api/a-share-index/catalog/ths-index-list":              "ths-index-list.json",
	"/api/a-share-index/constituents/ths-stock-list":         "ths-stock-list.json",
	"/api/a-share/financials/income-statements-batch":        "income-statements-batch.json",
	"/api/a-share/financials/balance-sheets-batch":           "balance-sheets-batch.json",
	"/api/a-share/financials/cash-flow-statements-batch":     "cash-flow-statements-batch.json",
	"/api/a-share/financials/indicators":                     "financials-indicators.json",
	"/api/dump/market-dumps/daily-k/download-url":            "",
	"/api/dump/market-dumps/daily-k-10d/download-url":        "",
	"/api/dump/market-dumps/adjustment-factors/download-url": "",
	"/s3/daily-k.parquet":                                    "",
	"/s3/daily-k-10d.parquet":                                "",
	"/s3/adjustment-factors.parquet":                         "",
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	f := &fakeUpstream{t: t, hits: map[string]int{}, queries: map[string][]string{}, handlers: map[string]http.HandlerFunc{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeUpstream) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.hits[r.URL.Path]++
	f.queries[r.URL.Path] = append(f.queries[r.URL.Path], r.URL.RawQuery)
	f.headers = append(f.headers, r.Header.Clone())
	h := f.handlers[r.URL.Path]
	f.mu.Unlock()
	if h != nil {
		h(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/s3/") {
		http.ServeFile(w, r, filepath.Join("testdata", strings.TrimPrefix(r.URL.Path, "/s3/")))
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/dump/") {
		file := map[string]string{
			dumpDaily: "daily-k.parquet", dumpDaily10d: "daily-k-10d.parquet", dumpAdjust: "adjustment-factors.parquet",
		}[r.URL.Path]
		writeEnvelope(w, 0, map[string]any{
			"presigned_url":            f.srv.URL + "/s3/" + file + "?X-Amz-Credential=AKIDEXAMPLE&X-Amz-Signature=SECRETSIG0123",
			"presigned_url_expires_at": "2026-12-17T10:05:00Z",
		})
		return
	}
	name, ok := fixtureByPath[r.URL.Path]
	if !ok || name == "" {
		http.NotFound(w, r)
		return
	}
	b, err := os.ReadFile(filepath.Join("testdata", "api", name))
	if err != nil {
		f.t.Errorf("读取样例 %s：%v", name, err)
		http.Error(w, "fixture", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

func (f *fakeUpstream) handle(path string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[path] = h
}

func (f *fakeUpstream) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func (f *fakeUpstream) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, v := range f.hits {
		n += v
	}
	return n
}

func (f *fakeUpstream) lastQuery(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := f.queries[path]
	if len(q) == 0 {
		return ""
	}
	return q[len(q)-1]
}

func writeEnvelope(w http.ResponseWriter, code int, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": code, "message": map[bool]string{true: "success", false: "error"}[code == 0],
		"request_id": fmt.Sprintf("req-%d", code), "data": data,
	})
}

type harness struct {
	t      *testing.T
	up     *fakeUpstream
	svc    *service
	logs   *bytes.Buffer
	sleeps []time.Duration
	now    time.Time
	nextID int
}

// newHarness 起一个插件服务端（未 initialize）。now 是插件看到的“现在”。
func newHarness(t *testing.T, now time.Time) *harness {
	h := &harness{t: t, up: newFakeUpstream(t), logs: &bytes.Buffer{}, now: now}
	h.svc = newService(options{
		baseURL:   h.up.srv.URL,
		transport: http.DefaultTransport,
		now:       func() time.Time { return h.now },
		cacheDir:  t.TempDir(),
		sync:      true,
		sleep: func(_ context.Context, d time.Duration) error {
			h.sleeps = append(h.sleeps, d)
			return nil
		},
	})
	h.svc.plugin.Logger = log.New(h.logs, "[ths-finance] ", 0)
	return h
}

// call 发一条请求并返回响应（每次单独跑一轮 ServeIO，插件状态在 service 里保留）。
func (h *harness) call(method string, params any) rpcResp {
	h.t.Helper()
	h.nextID++
	p, _ := json.Marshal(params)
	line := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, h.nextID, method, p)
	var out bytes.Buffer
	if err := h.svc.plugin.ServeIO(context.Background(), strings.NewReader(line+"\n"), &out); err != nil {
		h.t.Fatal(err)
	}
	raw := bytes.TrimSpace(out.Bytes())
	if err := schema.ValidateJSON(schema.RPC, "response", raw); err != nil {
		h.t.Fatalf("响应不符合 JSON-RPC Schema：%v（%s）", err, raw)
	}
	var r rpcResp
	if err := json.Unmarshal(raw, &r); err != nil {
		h.t.Fatal(err)
	}
	for _, secret := range []string{testKey, "SECRETSIG", "X-Amz-"} {
		if strings.Contains(string(raw), secret) {
			h.t.Fatalf("响应里出现了密钥或预签名参数 %q：%s", secret, raw)
		}
	}
	return r
}

func (h *harness) init(cfg map[string]string) {
	h.t.Helper()
	r := h.call("initialize", map[string]any{"protocol": 2, "hostVersion": "1.9.0", "config": cfg})
	if r.Error != nil {
		h.t.Fatalf("initialize 失败：%+v", r.Error)
	}
	if err := schema.ValidateJSON(schema.Lifecycle, "initializeResult", r.Result); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) initWithKey() {
	h.init(map[string]string{"api_key": testKey, "rate_per_sec": "10"})
}

func (h *harness) wantErr(r rpcResp, code int) {
	h.t.Helper()
	if r.Error == nil || r.Error.Code != code {
		h.t.Fatalf("期望错误码 %d，实际 %+v（结果 %s）", code, r.Error, r.Result)
	}
}

func (h *harness) health() mtplugin.HealthReport {
	h.t.Helper()
	r := h.call("health.check", map[string]any{})
	if r.Error != nil {
		h.t.Fatalf("health.check 失败：%+v", r.Error)
	}
	if err := schema.ValidateJSON(schema.Lifecycle, "healthCheckResult", r.Result); err != nil {
		h.t.Fatalf("health.check 不符合 Schema：%v（%s）", err, r.Result)
	}
	var rep mtplugin.HealthReport
	_ = json.Unmarshal(r.Result, &rep)
	return rep
}

func (h *harness) assertNoSecretsInLogs() {
	h.t.Helper()
	for _, secret := range []string{testKey, "SECRETSIG", "X-Amz-"} {
		if strings.Contains(h.logs.String(), secret) {
			h.t.Fatalf("日志里出现了 %q：%s", secret, h.logs.String())
		}
	}
}

var day = func(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, shanghai)
	if err != nil {
		panic(err)
	}
	return t
}

func TestManifestMatchesSchema(t *testing.T) {
	if err := schema.ValidateJSON(schema.Manifest, "", manifest); err != nil {
		t.Fatal(err)
	}
	p := newPlugin()
	if p.Name != "ths-finance" || p.MaxProtocol != 2 {
		t.Fatalf("清单解析错误：%s v%d", p.Name, p.MaxProtocol)
	}
	var m struct {
		Kind           string   `json:"kind"`
		Provides       []string `json:"provides"`
		Capabilities   []string `json:"capabilities"`
		MinHostVersion string   `json:"minHostVersion"`
		Config         []struct {
			Key      string `json:"key"`
			Secret   bool   `json:"secret"`
			Required bool   `json:"required"`
		} `json:"config"`
	}
	_ = json.Unmarshal(manifest, &m)
	if m.Kind != "dataset_source" || strings.Join(m.Provides, ",") != "dataset_source,stock_source" {
		t.Fatalf("角色错误：%+v", m)
	}
	if !strings.Contains(strings.Join(m.Capabilities, ","), "barsBatch") {
		t.Fatal("capabilities 必须含 barsBatch，宿主才会按批量日线源挂载")
	}
	if m.MinHostVersion == "1.9.0" {
		t.Fatal("minHostVersion 不能写 1.9.0（主程序还没有这个版本）")
	}
	if m.Config[0].Key != "api_key" || !m.Config[0].Secret {
		t.Fatal("api_key 必须是 secret 字段")
	}
	// 宿主按 required 在配置对话框标“*”，没填时卡片写“待填写设置”（主程序重启后插件还没跑过时也一样）。
	if !m.Config[0].Required {
		t.Fatal("api_key 必须标 required")
	}
}

func TestNotConfigured(t *testing.T) {
	h := newHarness(t, day("2026-12-17 10:00"))
	h.init(map[string]string{})
	rep := h.health()
	if rep.Status != mtplugin.StatusNotConfigured || !strings.Contains(rep.Message, keyHelpURL) {
		t.Fatalf("没填 Key 时 health.check 应为 not_configured 并附申请地址：%+v", rep)
	}
	h.wantErr(h.call("dataset.list", map[string]any{}), mtplugin.CodeNotConfigured)
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"}), mtplugin.CodeNotConfigured)
	h.wantErr(h.call("stocks.barsBatch", map[string]any{"requests": []any{map[string]string{"code": "600519", "from": "2026-12-01"}}, "to": "2026-12-17"}), mtplugin.CodeNotConfigured)
	h.wantErr(h.call("stocks.bars", map[string]any{"code": "600519"}), mtplugin.CodeNotConfigured)
	if n := h.up.total(); n != 0 {
		t.Fatalf("没填 Key 时不能发任何请求，实际 %d 次", n)
	}
}

func TestProtocolV1HostGetsEmptyInitialize(t *testing.T) {
	h := newHarness(t, day("2026-12-17 10:00"))
	r := h.call("initialize", map[string]any{"protocol": 1, "config": map[string]string{"api_key": testKey}})
	if r.Error != nil || string(r.Result) != "{}" {
		t.Fatalf("协议 v1 宿主应收到 {}：%s %+v", r.Result, r.Error)
	}
}

func TestV2InitializeAndStocksList(t *testing.T) {
	h := newHarness(t, day("2026-12-17 10:00"))
	r := h.call("initialize", map[string]any{"protocol": 2, "hostVersion": "main-abc1234", "config": map[string]string{"api_key": testKey}})
	var res mtplugin.InitResult
	_ = json.Unmarshal(r.Result, &res)
	if res.ProtocolVersion != 2 || strings.Join(res.Capabilities, ",") != "datasets,barsBatch" {
		t.Fatalf("协商结果错误：%s", r.Result)
	}
	h.wantErr(h.call("stocks.list", map[string]any{}), mtplugin.CodeUnsupported)
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": "cn.made_up"}), mtplugin.CodeUnsupported)
	h.wantErr(h.call("quotes.snapshot", map[string]any{}), mtplugin.CodeMethodNotFound)
}

func TestResolveCacheDir(t *testing.T) {
	root := t.TempDir()
	wd := filepath.Join(root, "data", "plugins", "dataset_source__ths-finance", "0.1.0")
	if err := os.MkdirAll(wd, 0o755); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(root) // macOS 的临时目录在符号链接后面
	if err != nil {
		t.Fatal(err)
	}
	isWant := func(got string) bool {
		tail := filepath.Join("data", "plugin-cache", "ths-finance")
		return got == filepath.Join(root, tail) || got == filepath.Join(resolved, tail)
	}
	t.Chdir(wd)
	if got := resolveCacheDir(""); !isWant(got) {
		t.Fatalf("版本化安装目录推出的缓存目录不对：%s", got)
	}
	t.Chdir(filepath.Dir(wd))
	if got := resolveCacheDir(""); !isWant(got) {
		t.Fatalf("老的单版本目录推出的缓存目录不对：%s", got)
	}
	if got := resolveCacheDir(" /x/y "); got != "/x/y" {
		t.Fatalf("配置覆盖：%s", got)
	}
}
