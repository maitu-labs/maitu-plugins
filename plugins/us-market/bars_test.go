package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
	"github.com/mistquay/market-thermometer-plugins/sdk/schema"
)

// yahooNVDA 仿 Yahoo 日线：2024-06-07（拆股前）与 06-10（1 拆 10 当天）、06-11（分红 0.01）。
// Yahoo 的开高低收与量已按拆股调整，adjclose 另含分红调整。
func yahooNVDA(w http.ResponseWriter, _ string, q url.Values) {
	ts := func(d string) int64 {
		t, _ := time.ParseInLocation(time.DateOnly, d, nyLoc)
		return t.Add(9*time.Hour + 30*time.Minute).Unix()
	}
	writeJSON(w, map[string]any{"chart": map[string]any{"result": []any{map[string]any{
		"meta":      map[string]any{"symbol": "NVDA", "regularMarketPrice": 135.0, "regularMarketTime": ts("2024-06-12")},
		"timestamp": []int64{ts("2024-06-07"), ts("2024-06-10"), ts("2024-06-11"), ts("2024-06-11")},
		"events": map[string]any{
			"splits":    map[string]any{fmt.Sprint(ts("2024-06-10")): map[string]any{"date": ts("2024-06-10"), "numerator": 10.0, "denominator": 1.0}},
			"dividends": map[string]any{fmt.Sprint(ts("2024-06-11")): map[string]any{"amount": 0.01, "date": ts("2024-06-11")}},
		},
		"indicators": map[string]any{
			"quote": []any{map[string]any{
				"open":   []any{119.77, 120.37, 121.77, 121.77},
				"high":   []any{121.69, 123.10, 122.87, 122.87},
				"low":    []any{118.02, 117.01, 118.74, 118.74},
				"close":  []any{120.888, 121.79, 120.91, 120.91},
				"volume": []any{412386000, 314162650, 222551158, 222551158},
			}},
			"adjclose": []any{map[string]any{"adjclose": []any{120.87, 121.77, 120.91, 120.91}}},
		},
	}}, "error": nil}})
	_ = q
}

func TestDailyUnadjustSplits(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	f.yahoo = yahooNVDA
	r, err := s.daily(context.Background(), dailyParams{Market: "US", Symbol: "NVDA", From: "2024-06-01", To: "2024-06-30", Adjust: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(schema.MarketSource, "bars.daily.result", r); err != nil {
		t.Fatal(err)
	}
	if len(r.Bars) != 3 {
		t.Fatalf("同一天重复的那根要去掉：%+v", r.Bars)
	}
	b0 := r.Bars[0]
	if b0.Date != "2024-06-07" || !near(b0.C, 1208.88) || !near(b0.V, 41238600) {
		t.Fatalf("拆股前的那天应还原成原始价（收 1208.88、量 4123.86 万）：%+v", b0)
	}
	if b1 := r.Bars[1]; b1.Date != "2024-06-10" || !near(b1.C, 121.79) {
		t.Fatalf("拆股当天不再调整：%+v", b1)
	}
	fwd, err := s.daily(context.Background(), dailyParams{Market: "US", Symbol: "NVDA", From: "2024-06-01", To: "2024-06-30", Adjust: "forward"})
	if err != nil {
		t.Fatal(err)
	}
	if !near(fwd.Bars[0].C, 120.87) || !near(fwd.Bars[0].O, 119.77*120.87/120.888) {
		t.Fatalf("前复权应按 adjclose/close 缩放：%+v", fwd.Bars[0])
	}
	_, err = s.daily(context.Background(), dailyParams{Market: "US", Symbol: "NVDA", From: "2024-06-01", To: "2024-06-30", Adjust: "backward"})
	var e *mtplugin.Error
	if !errors.As(err, &e) || e.Code != mtplugin.CodeUnsupported {
		t.Fatalf("后复权应回 -32004：%v", err)
	}
}

func near(a, b float64) bool { return a-b < 0.01 && b-a < 0.01 }

func TestDailyFallsBackToTencent(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	f.set("yahoo", http.StatusInternalServerError)
	var param string
	f.tk = func(w http.ResponseWriter, p string) {
		param = p
		fmt.Fprint(w, `{"code":0,"msg":"","data":{"usAAPL.OQ":{"day":[["2026-12-15","330.0","331.5","333.0","329.1","40000000.000"],["2026-12-16","331.0","326.57","332.0","326.0","35000000.000",{"FHcontent":"","cqr":"2026-12-16"}]],"qt":{}}}}`)
	}
	r, err := s.daily(context.Background(), dailyParams{Market: "US", Symbol: "AAPL", From: "2026-12-15", To: "2026-12-16"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(param, "usAAPL.OQ,day,2026-12-15,2026-12-16,") {
		t.Fatalf("腾讯 K 线代码应带交易所后缀（先用批量报价问出来）：%q", param)
	}
	if len(r.Bars) != 2 || r.Bars[1].C != 326.57 || r.Bars[1].O != 331 || r.Bars[1].H != 332 || r.Bars[1].L != 326 {
		t.Fatalf("腾讯顺序是开收高低：%+v", r.Bars)
	}
	// 前复权只有 Yahoo 能提供。
	if _, err := s.daily(context.Background(), dailyParams{Market: "US", Symbol: "AAPL", From: "2026-12-15", To: "2026-12-16", Adjust: "forward"}); err == nil {
		t.Fatal("Yahoo 不可用时前复权应报错")
	}
}

func TestIntradayClampAndBreaker(t *testing.T) {
	f, s, clock := testService(t, regularNow, nil)
	var got url.Values
	f.yahoo = func(w http.ResponseWriter, sym string, q url.Values) {
		got = q
		f.yahooQuote(w, sym)
	}
	now := clock.now()
	r, err := s.intraday(context.Background(), intradayParams{Market: "US", Symbol: "AAPL", Period: "1m", From: now.Add(-60 * 24 * time.Hour).UnixMilli(), To: now.UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(schema.MarketSource, "bars.intraday.result", r); err != nil {
		t.Fatal(err)
	}
	if got.Get("interval") != "1m" {
		t.Fatalf("周期应透传：%v", got)
	}
	p1 := got.Get("period1")
	if want := fmt.Sprint(now.Add(-7 * 24 * time.Hour).Unix()); p1 != want {
		t.Fatalf("1 分钟线单次最多 7 天：period1=%s 应为 %s", p1, want)
	}
	if len(r.Bars) == 0 || r.Bars[len(r.Bars)-1].T > now.UnixMilli() {
		t.Fatalf("分钟线不对：%d 根", len(r.Bars))
	}
	for i := 1; i < len(r.Bars); i++ {
		if r.Bars[i].T-r.Bars[i-1].T != 60000 {
			t.Fatalf("分钟线应按时间排序：%+v %+v", r.Bars[i-1], r.Bars[i])
		}
	}

	// Yahoo 不可用 → 东财 push2his；push2his 连不上 → 熔断 10 分钟，期间不再请求。
	f.yahoo = nil
	f.set("yahoo", http.StatusBadGateway)
	f.set("emh", http.StatusBadGateway)
	_, err = s.intraday(context.Background(), intradayParams{Market: "US", Symbol: "AAPL", Period: "5m", From: now.Add(-time.Hour).UnixMilli(), To: now.UnixMilli()})
	var e *mtplugin.Error
	if !errors.As(err, &e) || e.Code != mtplugin.CodeUpstreamUnavailable {
		t.Fatalf("两个源都失败应回 -32003：%v", err)
	}
	hits := f.hitsOf("emh")
	if hits != 1 {
		t.Fatalf("应请求一次 push2his：%d", hits)
	}
	_, _ = s.intraday(context.Background(), intradayParams{Market: "US", Symbol: "AAPL", Period: "5m", From: now.Add(-time.Hour).UnixMilli(), To: now.UnixMilli()})
	if f.hitsOf("emh") != hits {
		t.Fatal("push2his 熔断期间不应再请求")
	}
	up := upstreamOf(health(s), "push2his.eastmoney.com")
	if up == nil || up.CooldownUntil == nil {
		t.Fatalf("health 应显示 push2his 冷却：%+v", up)
	}
	clock.add(11 * time.Minute)
	f.set("yahoo", 0)
	f.set("emh", 0)
	f.emh = `{"rc":0,"data":{"klines":["2026-12-17 23:35,328.0,328.5,328.6,327.9,1000,328000"]}}`
	lines, err := s.emIntraday(context.Background(), "AAPL", 5, now.Add(-time.Hour), now)
	if err != nil || len(lines) != 1 {
		t.Fatalf("熔断到期后应恢复：%v %+v", err, lines)
	}
	// 东财分钟线是北京时间、标的是结束时刻：23:35 北京 = 10:35 美东，开始时刻 10:30。
	if want := time.Date(2026, 12, 17, 15, 30, 0, 0, time.UTC).UnixMilli(); lines[0].T != want {
		t.Fatalf("东财分钟线时间换算错误：%d，应为 %d", lines[0].T, want)
	}
}

func TestActions(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	var interval string
	f.yahoo = func(w http.ResponseWriter, sym string, q url.Values) {
		interval = q.Get("interval")
		yahooNVDA(w, sym, q)
	}
	r, err := s.actions(context.Background(), actionsParams{Market: "US", Symbol: "NVDA", From: "2024-01-01"})
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(schema.MarketSource, "corporate.actions.result", r); err != nil {
		t.Fatal(err)
	}
	if interval != "1mo" || len(r.Items) != 2 || r.Items[0] != (action{ExDate: "2024-06-10", Split: 10}) || r.Items[1] != (action{ExDate: "2024-06-11", CashDiv: 0.01}) {
		t.Fatalf("公司行动不对（interval=%s）：%+v", interval, r.Items)
	}
	r, _ = s.actions(context.Background(), actionsParams{Market: "US", Symbol: "NVDA", From: "2024-06-11"})
	if len(r.Items) != 1 {
		t.Fatalf("from 之前的要去掉：%+v", r.Items)
	}
	r, err = s.actions(context.Background(), actionsParams{Market: "US", Symbol: "SPX", From: "2024-01-01"})
	if err != nil || len(r.Items) != 0 {
		t.Fatalf("指数没有公司行动：%+v %v", r, err)
	}
}

func TestFundamentals(t *testing.T) {
	_, s, _ := testService(t, regularNow, nil)
	r, err := s.fundamentals(context.Background(), fundamentalsParams{Market: "US", Symbols: []string{"AAPL", "QQQ", "NOPE"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(schema.MarketSource, "fundamentals.snapshot.result", r); err != nil {
		t.Fatal(err)
	}
	if len(r.Items) != 2 {
		t.Fatalf("不存在的代码不回：%+v", r.Items)
	}
	a := r.Items[0]
	if a.Symbol != "AAPL" || a.MarketCap == nil || !near(*a.MarketCap/1e8, 47579.81709) || *a.PeTTM != 36.46 || *a.PB != 42.45 || *a.DividendYield != 0.33 || a.AsOf != "2026-12-17" {
		t.Fatalf("AAPL 估值不对：%s", mustJSON(t, a))
	}
	if q := r.Items[1]; q.MarketCap != nil || q.PeTTM != nil || q.PB != nil || q.DividendYield != nil {
		t.Fatalf("ETF 缺失的字段应为 null：%s", mustJSON(t, q))
	}
}

// 盘中 Yahoo 分钟线最后会多一个不在整分钟上的“实时点”，不能当成一根 K 线返回。
func TestIntradayDropsLiveTick(t *testing.T) {
	f, s, clock := testService(t, regularNow, nil)
	now := clock.now()
	m := now.Truncate(time.Minute).Unix()
	f.yahoo = func(w http.ResponseWriter, _ string, _ url.Values) {
		writeJSON(w, map[string]any{"chart": map[string]any{"result": []any{map[string]any{
			"meta":      map[string]any{"regularMarketPrice": 663.9, "regularMarketTime": m + 30},
			"timestamp": []int64{m - 120, m - 60, m, m + 30},
			"indicators": map[string]any{"quote": []any{map[string]any{
				"open": []any{663.1, 663.2, 663.3, 663.9}, "high": []any{663.2, 663.3, 663.9, 663.9},
				"low": []any{663.0, 663.1, 663.2, 663.9}, "close": []any{663.2, 663.3, 663.8, 663.9}, "volume": []any{100, 200, 300, 0},
			}}},
		}}, "error": nil}})
	}
	r, err := s.intraday(context.Background(), intradayParams{Market: "US", Symbol: "QQQ", Period: "1m", From: (m - 600) * 1000, To: (m + 60) * 1000})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Bars) != 3 || r.Bars[2].T != m*1000 {
		t.Fatalf("应去掉不在整分钟上的实时点：%+v", r.Bars)
	}
}

// 收盘后 Yahoo 在 16:00 另给一根“收盘竞价”K 线（量 0、官方收盘价），并进 15:59 那根。
func TestIntradayMergesClosingPrint(t *testing.T) {
	ny := func(h, m int) int64 { return time.Date(2026, 12, 17, h, m, 0, 0, nyLoc).Unix() }
	f, s, _ := testService(t, time.Date(2026, 12, 17, 21, 5, 0, 0, time.UTC), nil)
	f.yahoo = func(w http.ResponseWriter, _ string, _ url.Values) {
		writeJSON(w, map[string]any{"chart": map[string]any{"result": []any{map[string]any{
			"meta":      map[string]any{"regularMarketPrice": 328.73, "regularMarketTime": ny(16, 0) + 1},
			"timestamp": []int64{ny(15, 58), ny(15, 59), ny(16, 0)},
			"indicators": map[string]any{"quote": []any{map[string]any{
				"open": []any{328.6, 328.65, 328.73}, "high": []any{328.7, 328.72, 328.73},
				"low": []any{328.5, 328.6, 328.73}, "close": []any{328.65, 328.70, 328.73}, "volume": []any{500000, 900000, 0},
			}}},
		}}, "error": nil}})
	}
	r, err := s.intraday(context.Background(), intradayParams{Market: "US", Symbol: "AAPL", Period: "1m", From: ny(15, 0) * 1000, To: ny(16, 5) * 1000})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Bars) != 2 {
		t.Fatalf("16:00 那根应并进 15:59：%+v", r.Bars)
	}
	last := r.Bars[1]
	if last.T != ny(15, 59)*1000 || last.C != 328.73 || last.H != 328.73 || last.L != 328.6 || last.V != 900000 {
		t.Fatalf("合并后最后一根应收官方收盘价：%+v", last)
	}
	// 提前收盘日（2026-11-27 感恩节次日）在 13:00 合并；只有收盘时刻那一根、当天没有前一根时丢掉。
	early := func(h, m int) int64 { return time.Date(2026, 11, 27, h, m, 0, 0, nyLoc).UnixMilli() }
	got := mergeClosingPrint([]intradayBar{{T: early(12, 59), O: 1, H: 1, L: 1, C: 1, V: 5}, {T: early(13, 0), O: 2, H: 2, L: 2, C: 2}})
	if len(got) != 1 || got[0].C != 2 || got[0].H != 2 {
		t.Fatalf("提前收盘日应在 13:00 合并：%+v", got)
	}
	if got := mergeClosingPrint([]intradayBar{{T: early(13, 0), O: 2, H: 2, L: 2, C: 2}}); len(got) != 0 {
		t.Fatalf("当天没有前一根时应丢掉：%+v", got)
	}
}
