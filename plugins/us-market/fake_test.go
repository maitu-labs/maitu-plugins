package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
	"golang.org/x/text/encoding/simplifiedchinese"
)

// fakeUpstreams 模拟 Yahoo、腾讯、东财、纳斯达克目录。默认行为是“行情正常”：
// 每只代码的价格 = base + slope × 开盘后分钟数，各源都给当前价；测试可以替换任意一个源的处理函数。
type fakeUpstreams struct {
	t     *testing.T
	clock *fakeClock

	mu   sync.Mutex
	hits map[string]int

	// status 非 0 时该源直接返回这个 HTTP 状态码。
	status map[string]int
	// lag 让某个源返回 lag 之前的价格；lagTS 为 true 时时间戳也是旧的。
	lag   map[string]time.Duration
	lagTS map[string]bool

	yahoo  func(w http.ResponseWriter, sym string, q url.Values)
	tk     func(w http.ResponseWriter, param string)
	smart  string
	emh    string
	nasdaq map[string]string
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// 2026-12-17 10:30 EST（周四，常规时段）。
var regularNow = time.Date(2026, 12, 17, 15, 30, 0, 0, time.UTC)

var basePrices = map[string]float64{"AAPL": 328, "NVDA": 135, "TSLA": 378, "BABA": 84, "QQQ": 660, "SPY": 714, "BRK.B": 559, "SPX": 7150, "NDX": 27180}

var fakeNames = map[string]string{"AAPL": "苹果", "NVDA": "英伟达", "TSLA": "特斯拉", "BABA": "阿里巴巴", "QQQ": "纳指100ETF-Invesco", "SPY": "标普500指数ETF-SPDR", "BRK.B": "伯克希尔B", "SPX": "标普500", "NDX": "纳斯达克100"}

var fakeTencentSuffix = map[string]string{"AAPL": ".OQ", "NVDA": ".OQ", "TSLA": ".OQ", "QQQ": ".OQ", "BABA": ".N", "BRK.B": ".N", "SPY": ".AM"}

func newFake(t *testing.T, clock *fakeClock) *fakeUpstreams {
	return &fakeUpstreams{t: t, clock: clock, hits: map[string]int{}, status: map[string]int{}, lag: map[string]time.Duration{}, lagTS: map[string]bool{}}
}

// priceAt 是某只代码在某一时刻的“真实”价格：开盘后每分钟涨 0.03%。
func priceAt(sym string, at time.Time) float64 {
	base, ok := basePrices[sym]
	if !ok {
		base = 50
	}
	open := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)
	mins := math.Max(0, at.Sub(open).Minutes())
	return math.Round(base*(1+0.0003*mins)*100) / 100
}

func (f *fakeUpstreams) hit(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits[key]++
	return f.status[key]
}

func (f *fakeUpstreams) hitsOf(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[key]
}

func (f *fakeUpstreams) set(key string, status int) {
	f.mu.Lock()
	f.status[key] = status
	f.mu.Unlock()
}

func (f *fakeUpstreams) setLag(key string, d time.Duration, ts bool) {
	f.mu.Lock()
	f.lag[key], f.lagTS[key] = d, ts
	f.mu.Unlock()
}

// view 返回某个源看到的价格与时间戳。
func (f *fakeUpstreams) view(key, sym string) (float64, time.Time) {
	f.mu.Lock()
	lag, lagTS := f.lag[key], f.lagTS[key]
	f.mu.Unlock()
	now := f.clock.now()
	price := priceAt(sym, now.Add(-lag))
	ts := now.Add(-2 * time.Second)
	if lagTS {
		ts = ts.Add(-lag)
	}
	return price, ts
}

func (f *fakeUpstreams) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	key := ""
	switch {
	case strings.HasPrefix(p, "/v8/finance/chart/"):
		key = "yahoo"
	case strings.HasPrefix(p, "/q="):
		key = "tencent"
	case strings.HasPrefix(p, "/appstock/"):
		key = "tk"
	case strings.HasPrefix(p, "/s3/"):
		key = "smart"
	case strings.HasPrefix(p, "/api/qt/ulist.np/"):
		key = "eastmoney"
	case strings.HasPrefix(p, "/api/qt/stock/kline/"):
		key = "emh"
	case strings.HasPrefix(p, "/dynamic/SymDir/"):
		key = "nasdaq"
	default:
		http.NotFound(w, r)
		return
	}
	if st := f.hit(key); st != 0 {
		w.WriteHeader(st)
		return
	}
	switch key {
	case "yahoo":
		sym := strings.TrimPrefix(p, "/v8/finance/chart/")
		if f.yahoo != nil {
			f.yahoo(w, sym, r.URL.Query())
			return
		}
		f.yahooQuote(w, sym)
	case "tencent":
		f.tencentQt(w, strings.Split(strings.TrimPrefix(p, "/q="), ","))
	case "tk":
		if f.tk != nil {
			f.tk(w, r.URL.Query().Get("param"))
			return
		}
		http.Error(w, "no data", http.StatusInternalServerError)
	case "smart":
		fmt.Fprint(w, f.smart)
	case "eastmoney":
		f.emList(w, strings.Split(r.URL.Query().Get("secids"), ","))
	case "emh":
		fmt.Fprint(w, f.emh)
	case "nasdaq":
		fmt.Fprint(w, f.nasdaq[strings.TrimPrefix(p, "/dynamic/SymDir/")])
	}
}

// yahooQuote 返回当天 1 分钟线（09:30 到现在）与报价元数据。
func (f *fakeUpstreams) yahooQuote(w http.ResponseWriter, ysym string) {
	sym := strings.ReplaceAll(strings.TrimPrefix(ysym, "^"), "-", ".")
	if sym == "GSPC" {
		sym = "SPX"
	}
	price, ts := f.view("yahoo", sym)
	now := f.clock.now()
	open := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)
	var stamps []int64
	var o, h, l, c, v []float64
	for m := open; !m.After(now); m = m.Add(time.Minute) {
		end := m.Add(time.Minute)
		if end.After(now) {
			end = now
		}
		p := priceAt(sym, end)
		stamps = append(stamps, m.Unix())
		o, h, l, c, v = append(o, priceAt(sym, m)), append(h, p), append(l, priceAt(sym, m)), append(c, p), append(v, 1000)
	}
	writeJSON(w, map[string]any{"chart": map[string]any{"result": []any{map[string]any{
		"meta": map[string]any{"symbol": ysym, "regularMarketPrice": price, "regularMarketTime": ts.Unix(),
			"previousClose": basePrices[sym] * 0.99, "regularMarketDayHigh": price, "regularMarketDayLow": basePrices[sym],
			"regularMarketVolume": 123456, "shortName": sym + " Inc."},
		"timestamp":  stamps,
		"indicators": map[string]any{"quote": []any{map[string]any{"open": o, "high": h, "low": l, "close": c, "volume": v}}},
	}}, "error": nil}})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// tencentQt 生成 GBK 编码的批量报价。
func (f *fakeUpstreams) tencentQt(w http.ResponseWriter, codes []string) {
	var b strings.Builder
	for _, code := range codes {
		sym := strings.TrimPrefix(code, "us")
		label := sym + fakeTencentSuffix[sym]
		switch sym {
		case "INX":
			sym, label = "SPX", ".INX"
		case "NDX":
			label = ".NDX"
		}
		if _, ok := basePrices[sym]; !ok {
			continue // 腾讯对不存在的代码不回这一行
		}
		price, ts := f.view("tencent", sym)
		fields := make([]string, 70)
		fields[0], fields[1], fields[2] = "200", fakeNames[sym], label
		fields[3] = fmt.Sprint(price)
		fields[4] = fmt.Sprint(basePrices[sym] * 0.99)
		fields[5] = fmt.Sprint(basePrices[sym])
		fields[6] = "1000000"
		fields[30] = ts.In(nyLoc).Format(time.DateTime)
		fields[33], fields[34] = fmt.Sprint(price), fmt.Sprint(basePrices[sym])
		fields[35], fields[37] = "USD", "328000000"
		if sym == "AAPL" {
			fields[39], fields[45], fields[46], fields[51], fields[52] = "36.46", "47579.81709", "Apple Inc.", "42.45", "0.33"
		}
		fmt.Fprintf(&b, "v_%s=\"%s\";\n", code, strings.Join(fields, "~"))
	}
	gbk, err := simplifiedchinese.GBK.NewEncoder().String(b.String())
	if err != nil {
		f.t.Errorf("GBK 编码失败：%v", err)
	}
	_, _ = w.Write([]byte(gbk))
}

func (f *fakeUpstreams) emList(w http.ResponseWriter, secids []string) {
	var diff []map[string]any
	for _, id := range secids {
		mkt, code, _ := strings.Cut(id, ".")
		sym := strings.ReplaceAll(code, "_", ".")
		for _, ix := range usIndices {
			if ix.EM == id {
				sym = ix.Symbol
			}
		}
		want := map[string]string{".OQ": "105", ".N": "106", ".AM": "107"}[fakeTencentSuffix[sym]]
		if mkt != "100" && mkt != want {
			continue // 东财只回交易所正确的那个
		}
		if _, ok := basePrices[sym]; !ok {
			continue
		}
		price, _ := f.view("eastmoney", sym)
		var m int
		fmt.Sscan(mkt, &m)
		diff = append(diff, map[string]any{"f2": price, "f5": 100, "f6": "-", "f12": code, "f13": m, "f14": fakeNames[sym],
			"f15": price, "f16": basePrices[sym], "f17": basePrices[sym], "f18": basePrices[sym] * 0.99, "f124": f.clock.now().Unix()})
	}
	writeJSON(w, map[string]any{"rc": 0, "data": map[string]any{"total": len(diff), "diff": diff}})
}

// testService 起假上游与插件服务。
func testService(t *testing.T, at time.Time, lag map[string]time.Duration) (*fakeUpstreams, *service, *fakeClock) {
	t.Helper()
	clock := &fakeClock{t: at}
	f := newFake(t, clock)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	b := bases{Yahoo: srv.URL, TencentQt: srv.URL, TencentK: srv.URL, Smartbox: srv.URL, EMDelay: srv.URL, EMHis: srv.URL, Nasdaq: srv.URL}
	_, s := newPlugin(b, options{client: srv.Client(), now: clock.now, noLimit: true, syncCheck: true, lag: lag})
	return f, s, clock
}

func health(s *service) mtplugin.HealthReport {
	return mtplugin.BuildHealthReport(s.status(), s.p.Health.Snapshot())
}

func upstreamOf(r mtplugin.HealthReport, host string) *mtplugin.Upstream {
	for i := range r.Upstreams {
		if r.Upstreams[i].Host == host {
			return &r.Upstreams[i]
		}
	}
	return nil
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func jsonContains(t *testing.T, v any, sub string) bool {
	return bytes.Contains(mustJSON(t, v), []byte(sub))
}
