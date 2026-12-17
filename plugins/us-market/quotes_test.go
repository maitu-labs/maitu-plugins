package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
	"github.com/mistquay/market-thermometer-plugins/sdk/schema"
)

func quoteMap(r quotesResult) map[string]quote {
	out := map[string]quote{}
	for _, q := range r.Items {
		out[q.Symbol] = q
	}
	return out
}

func TestBatchQuotesUseTencent(t *testing.T) {
	_, s, _ := testService(t, regularNow, nil)
	r, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL", "BABA", "BRK.B", "SPX", "QQQ"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(schema.MarketSource, "quotes.snapshot.result", r); err != nil {
		t.Fatal(err)
	}
	if r.PollHintSec != 15 || r.AsOf != regularNow.UnixMilli() {
		t.Fatalf("常规时段 pollHintSec 应为 15：%+v", r)
	}
	m := quoteMap(r)
	if len(m) != 5 {
		t.Fatalf("应返回 5 只：%+v", r.Items)
	}
	for sym, q := range m {
		if q.Source != srcTencent || q.Session != sessRegular || q.Delayed {
			t.Errorf("%s 应来自腾讯、常规时段、不延迟：%+v", sym, q)
		}
	}
	if want := priceAt("AAPL", regularNow); m["AAPL"].Price != want {
		t.Errorf("AAPL 价格 %v，应为 %v", m["AAPL"].Price, want)
	}
	// 腾讯时间是美东当地时间（无时区），换算成 Unix 毫秒后应在 2 秒前。
	if d := regularNow.UnixMilli() - m["AAPL"].TS; d != 2000 {
		t.Errorf("腾讯时间戳换算错误：差 %d 毫秒", d)
	}
	if cn, _ := s.names.get("BABA"); cn != "阿里巴巴" {
		t.Errorf("应顺带记下中文名：%q", cn)
	}
	if s.venues.get("BABA") != venueNYSE || s.venues.get("SPY") != venueUnknown {
		t.Errorf("应从腾讯后缀记下交易所")
	}
}

func TestSingleQuoteUsesYahoo(t *testing.T) {
	_, s, _ := testService(t, regularNow, nil)
	r, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"aapl"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Items) != 1 || r.Items[0].Source != srcYahoo || r.Items[0].Symbol != "aapl" {
		t.Fatalf("单只应走 Yahoo，并原样回宿主的代码写法：%+v", r.Items)
	}
	if r.Items[0].Open <= 0 {
		t.Errorf("Yahoo 报价应带当天开盘价：%+v", r.Items[0])
	}
}

func TestFallbackWhenTencentBlocked(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	f.set("tencent", http.StatusForbidden)
	r, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL", "BABA", "SPY"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range r.Items {
		if q.Source != srcEastmoney {
			t.Errorf("腾讯被封后应切到东财：%+v", q)
		}
	}
	if len(r.Items) != 3 {
		t.Fatalf("东财交易所未知时应三选一找到：%+v", r.Items)
	}
	h := health(s)
	up := upstreamOf(h, "qt.gtimg.cn")
	if up == nil || up.Forbidden == 0 || up.CooldownUntil == nil {
		t.Fatalf("403 应计入 forbidden 并熔断：%+v", up)
	}
	before := f.hitsOf("tencent")
	if _, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL", "BABA"}}); err != nil {
		t.Fatal(err)
	}
	if f.hitsOf("tencent") != before {
		t.Fatal("熔断期间不应再请求腾讯")
	}
	if err := schema.Validate(schema.Lifecycle, "healthCheckResult", h); err != nil {
		t.Fatal(err)
	}
}

func TestYahooIsLastResort(t *testing.T) {
	f, s, clock := testService(t, regularNow, nil)
	f.set("tencent", http.StatusBadGateway)
	f.set("eastmoney", http.StatusBadGateway)
	syms := []string{"AAPL", "NVDA", "TSLA", "BABA", "QQQ", "SPY", "BRK.B"}
	r, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: syms})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Items) != maxYahooFill {
		t.Fatalf("Yahoo 逐只补最多 %d 只，得到 %d", maxYahooFill, len(r.Items))
	}
	for _, q := range r.Items {
		if q.Source != srcYahoo {
			t.Errorf("应来自 Yahoo：%+v", q)
		}
	}
	f.set("yahoo", http.StatusBadGateway)
	clock.add(time.Minute) // 过了 Yahoo 报价缓存
	_, err = s.quotes(context.Background(), quotesParams{Market: "US", Symbols: syms})
	var e *mtplugin.Error
	if !errors.As(err, &e) || e.Code != mtplugin.CodeUpstreamUnavailable {
		t.Fatalf("全部失败应回 -32003：%v", err)
	}
}

func TestClosedSessionQuotes(t *testing.T) {
	saturday := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	f, s, _ := testService(t, saturday, nil)
	r, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL", "QQQ"}})
	if err != nil {
		t.Fatal(err)
	}
	if r.PollHintSec != 300 {
		t.Errorf("休市 pollHintSec 应为 300：%d", r.PollHintSec)
	}
	for _, q := range r.Items {
		if q.Session != sessClosed || q.Delayed || q.DelaySec != 0 {
			t.Errorf("休市时应标已收盘、不标延迟：%+v", q)
		}
	}
	if f.hitsOf("yahoo") != 0 {
		t.Error("休市时不做三方比对")
	}
}

func TestInvalidQuoteParams(t *testing.T) {
	_, s, _ := testService(t, regularNow, nil)
	for _, req := range []quotesParams{
		{Market: "HK", Symbols: []string{"AAPL"}},
		{Market: "US"},
		{Market: "US", Symbols: []string{"AA PL"}},
		{Market: "US", Symbols: make([]string, maxBatch+1)},
	} {
		_, err := s.quotes(context.Background(), req)
		var e *mtplugin.Error
		if !errors.As(err, &e) || e.Code != mtplugin.CodeInvalidParams {
			t.Errorf("%+v 应回 -32602：%v", req, err)
		}
	}
}

// 腾讯变慢（价格和时间戳都落后 10 分钟）：连续 3 次比对落后 → 标记延迟、降到最后；恢复后连续 3 次正常 → 解除。
func TestDelayDetectionDemotesAndRecovers(t *testing.T) {
	f, s, clock := testService(t, regularNow, nil)
	f.setLag("tencent", 10*time.Minute, true)
	batch := quotesParams{Market: "US", Symbols: []string{"AAPL", "BABA", "QQQ"}}
	var r quotesResult
	var err error
	for i := range 3 {
		if r, err = s.quotes(context.Background(), batch); err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			for _, q := range r.Items {
				if q.Source != srcTencent || q.Delayed {
					t.Fatalf("第 %d 次比对前不应降级：%+v", i+1, q)
				}
			}
		}
		clock.add(5 * time.Minute)
	}
	if delayed, sec := s.mon.delay(srcTencent); !delayed || sec < 600 {
		t.Fatalf("腾讯应被标记延迟约 600 秒：%v %d", delayed, sec)
	}
	h := health(s)
	if h.Status != mtplugin.StatusDegraded || !strings.Contains(h.Message, "腾讯报价落后") {
		t.Fatalf("health 应为 degraded 并说明：%+v", h)
	}
	r, err = s.quotes(context.Background(), batch)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range r.Items {
		if q.Source != srcEastmoney || q.Delayed {
			t.Fatalf("腾讯降级后批量报价应由东财提供：%+v", q)
		}
	}
	// 东财也不可用时，仍用腾讯，但如实标 delayed。
	f.set("eastmoney", http.StatusBadGateway)
	r, err = s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"BABA", "SPY", "BRK.B", "NVDA", "TSLA", "AAPL"}})
	if err != nil {
		t.Fatal(err)
	}
	sawTencent := false
	for _, q := range r.Items {
		if q.Source == srcTencent {
			sawTencent = true
			if !q.Delayed || q.DelaySec < 600 {
				t.Fatalf("来自被降级源的报价应标 delayed：%+v", q)
			}
		}
	}
	if !sawTencent {
		t.Fatalf("Yahoo 只补 5 只，第 6 只应回落到腾讯：%+v", r.Items)
	}
	f.set("eastmoney", 0)
	f.setLag("tencent", 0, false)
	for range 3 {
		clock.add(5 * time.Minute)
		if _, err := s.quotes(context.Background(), batch); err != nil {
			t.Fatal(err)
		}
	}
	if delayed, _ := s.mon.delay(srcTencent); delayed {
		t.Fatal("腾讯恢复后连续 3 次正常应解除延迟")
	}
	r, _ = s.quotes(context.Background(), batch)
	if r.Items[0].Source != srcTencent {
		t.Fatalf("恢复后腾讯回到主源：%+v", r.Items[0])
	}
}

// 东财的时间戳是服务器时间（永远是“现在”），只能靠价格对齐发现它落后。
func TestDelayDetectionByPriceOnly(t *testing.T) {
	f, s, clock := testService(t, regularNow, nil)
	f.setLag("eastmoney", 8*time.Minute, false)
	for range 3 {
		if _, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL", "QQQ"}}); err != nil {
			t.Fatal(err)
		}
		clock.add(5 * time.Minute)
	}
	delayed, sec := s.mon.delay(srcEastmoney)
	if !delayed || sec < 7*60 || sec > 9*60 {
		t.Fatalf("东财应按价格对齐被判落后约 8 分钟：%v %d", delayed, sec)
	}
	if d, _ := s.mon.delay(srcTencent); d {
		t.Fatal("腾讯正常，不应被标记")
	}
}

// 插件内置的延迟模拟（US_MARKET_TEST_LAG）同样能被比对发现。
func TestSimulatedLag(t *testing.T) {
	_, s, clock := testService(t, regularNow, map[string]time.Duration{srcTencent: 5 * time.Minute})
	s.checkEvery = time.Minute
	for range 12 {
		if _, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL", "QQQ"}}); err != nil {
			t.Fatal(err)
		}
		clock.add(time.Minute)
	}
	if delayed, sec := s.mon.delay(srcTencent); !delayed || sec < 4*60 {
		t.Fatalf("模拟落后 5 分钟应被标记：%v %d", delayed, sec)
	}
}

func TestPriceLagMinIgnoresNoise(t *testing.T) {
	now := regularNow
	var bars []ohlcv
	for i := 30; i >= 0; i-- {
		c := 660.0
		if i%2 == 0 {
			c = 660.05 // 横盘，±0.8 个基点
		}
		bars = append(bars, ohlcv{T: now.Add(-time.Duration(i)*time.Minute).Unix() / 60 * 60, C: c})
	}
	for _, p := range []float64{660, 660.05, 660.1, 659.9} {
		if l, conclusive := priceLagMin(bars, p, now); l != 0 || conclusive {
			t.Errorf("横盘时价格 %v 应判断不了（不是“正常”）：%d 分钟 %v", p, l, conclusive)
		}
	}
	// 稳步上涨时，10 分钟前的价格应被识别。
	bars = bars[:0]
	for i := 30; i >= 0; i-- {
		bars = append(bars, ohlcv{T: now.Add(-time.Duration(i)*time.Minute).Unix() / 60 * 60, C: 600 + float64(30-i)*0.2})
	}
	if l, ok := priceLagMin(bars, 600+20*0.2, now); l != 10 || !ok {
		t.Errorf("应识别为落后 10 分钟：%d %v", l, ok)
	}
	if l, ok := priceLagMin(bars, 600+30*0.2, now); l != 0 || !ok {
		t.Errorf("现价应判为不落后：%d %v", l, ok)
	}
	if l, ok := priceLagMin(nil, 600, now); l != 0 || ok {
		t.Errorf("没有分钟线时不判断：%d %v", l, ok)
	}
}

// 东财只能靠价格：行情太平、判断不了的轮次不能把“落后”的连续计数清零。
func TestInconclusiveRoundsKeepStreak(t *testing.T) {
	_, s, _ := testService(t, regularNow, nil)
	behind := map[string]obs{srcYahoo: {lag: 2, known: true}, srcTencent: {lag: 15, known: true}, srcEastmoney: {lag: 540, known: true}}
	flat := map[string]obs{srcYahoo: {lag: 2, known: true}, srcTencent: {lag: 15, known: true}, srcEastmoney: {known: false}}
	for i, round := range []map[string]obs{behind, flat, behind, flat, flat} {
		if !s.updateStates(round) {
			t.Fatalf("第 %d 轮有两个源能判断，应完成比对", i+1)
		}
	}
	if d, _ := s.mon.delay(srcEastmoney); d {
		t.Fatal("只有 2 次能判断为落后，还不应标记")
	}
	s.updateStates(behind)
	if d, sec := s.mon.delay(srcEastmoney); !d || sec != 540 {
		t.Fatalf("第 3 次能判断为落后时应标记：%v %d", d, sec)
	}
	if !strings.Contains(s.mon.summary, "QQQ、TSLA") {
		t.Fatalf("比对说明应写参考标的：%s", s.mon.summary)
	}
	s.updateStates(flat)
	if !strings.Contains(s.mon.summary, "东财 行情太平无法判断（延迟）") {
		t.Fatalf("判断不了时应保留延迟标记并说明：%s", s.mon.summary)
	}
	if s.updateStates(map[string]obs{srcYahoo: {lag: 2, known: true}, srcEastmoney: {known: false}}) {
		t.Fatal("能判断的源不到 2 个时不算完成比对")
	}
}

// 腾讯偶发失败（还没熔断）时，东财批量报价不能逐只去问腾讯交易所。
func TestEastmoneyBatchDoesNotProbeVenues(t *testing.T) {
	f, s, _ := testService(t, time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC), nil)
	f.set("tencent", http.StatusBadGateway)
	syms := []string{"AAPL", "NVDA", "TSLA", "BABA", "QQQ", "SPY", "BRK.B"}
	r, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: syms})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Items) != len(syms) || f.hitsOf("tencent") != 1 || f.hitsOf("eastmoney") != 1 {
		t.Fatalf("应只请求腾讯 1 次、东财 1 次：腾讯 %d 东财 %d，返回 %d 只", f.hitsOf("tencent"), f.hitsOf("eastmoney"), len(r.Items))
	}
}

// 比对没做成时 1 分钟后重试，不等满 5 分钟。
func TestCheckRetriesSoonAfterFailure(t *testing.T) {
	f, s, clock := testService(t, regularNow, nil)
	f.set("yahoo", http.StatusBadGateway)
	q := quotesParams{Market: "US", Symbols: []string{"AAPL", "QQQ"}}
	if _, err := s.quotes(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	f.set("yahoo", 0)
	clock.add(30 * time.Second)
	before := f.hitsOf("yahoo")
	_, _ = s.quotes(context.Background(), q)
	if f.hitsOf("yahoo") != before {
		t.Fatal("30 秒内不应重试")
	}
	clock.add(31 * time.Second)
	_, _ = s.quotes(context.Background(), q)
	if f.hitsOf("yahoo") == before {
		t.Fatal("失败 1 分钟后应重试比对")
	}
	s.mon.mu.Lock()
	summary := s.mon.summary
	s.mon.mu.Unlock()
	if !strings.Contains(summary, "三方比对") {
		t.Fatalf("重试成功后应有比对结果：%q", summary)
	}
}

// Yahoo 报价按代码短缓存：单只 10 秒；批量里由 Yahoo 兜底的（如只有 Yahoo 有的 SOX）45 秒。
func TestYahooQuoteCache(t *testing.T) {
	f, s, clock := testService(t, time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC), nil)
	single := quotesParams{Market: "US", Symbols: []string{"AAPL"}}
	for range 2 {
		if _, err := s.quotes(context.Background(), single); err != nil {
			t.Fatal(err)
		}
	}
	if f.hitsOf("yahoo") != 1 {
		t.Fatalf("10 秒内的单只报价应命中缓存：%d", f.hitsOf("yahoo"))
	}
	clock.add(11 * time.Second)
	_, _ = s.quotes(context.Background(), single)
	if f.hitsOf("yahoo") != 2 {
		t.Fatalf("过了 10 秒应重新请求：%d", f.hitsOf("yahoo"))
	}
	batch := quotesParams{Market: "US", Symbols: []string{"QQQ", "SOX"}}
	r, err := s.quotes(context.Background(), batch)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Items) != 2 || quoteMap(r)["SOX"].Source != srcYahoo {
		t.Fatalf("SOX 只有 Yahoo 有：%+v", r.Items)
	}
	hits := f.hitsOf("yahoo")
	clock.add(30 * time.Second)
	_, _ = s.quotes(context.Background(), batch)
	if f.hitsOf("yahoo") != hits {
		t.Fatal("批量里的 SOX 45 秒内应命中缓存")
	}
}
