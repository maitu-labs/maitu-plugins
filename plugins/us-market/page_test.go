package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
)

// 第一次打开一只股票：宿主依次要报价、1 分钟线、日线、公司行动。报价和分时是同一份上游数据，日线和拆股分红也是，
// 一共只打 2 次 Yahoo（以前 4 次，每分钟 9 次的额度开两只就见底，后面的都在等）。
func TestOpeningStockSharesYahooRequests(t *testing.T) {
	f, s, clock := testService(t, time.Date(2026, 12, 17, 21, 30, 0, 0, time.UTC), nil) // 收盘后：不做三方比对
	f.yahoo = func(w http.ResponseWriter, sym string, q url.Values) {
		if q.Get("interval") == "1m" {
			time.Sleep(50 * time.Millisecond) // 报价和分时同时在路上
			f.yahooQuote(w, sym)
			return
		}
		yahooNVDA(w, sym, q)
	}
	ctx := context.Background()
	open := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)
	var wg sync.WaitGroup
	var bars intradayResult
	wg.Go(func() {
		if r, err := s.quotes(ctx, quotesParams{Market: "US", Symbols: []string{"NVDA"}}); err != nil || r.Items[0].Source != srcYahoo {
			t.Errorf("报价：%+v %v", r, err)
		}
	})
	wg.Go(func() {
		var err error
		if bars, err = s.intraday(ctx, intradayParams{Market: "US", Symbol: "NVDA", Period: "1m", From: open.UnixMilli(), To: open.Add(390 * time.Minute).UnixMilli()}); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	if n := f.hitsOf("yahoo"); n != 1 {
		t.Fatalf("报价和当天分时应合用 1 次请求，实际 %d 次", n)
	}
	if len(bars.Bars) != 390 || bars.Bars[0].T != open.UnixMilli() {
		t.Fatalf("分时应为整个时段 390 根：%d", len(bars.Bars))
	}
	if r, err := s.daily(ctx, dailyParams{Market: "US", Symbol: "NVDA", From: "2024-06-01", To: "2026-12-16"}); err != nil || len(r.Bars) == 0 {
		t.Fatalf("日线：%v", err)
	}
	r, err := s.actions(ctx, actionsParams{Market: "US", Symbol: "NVDA", From: "2024-06-01"})
	if err != nil || len(r.Items) != 2 || r.Items[0].Split != 10 {
		t.Fatalf("公司行动：%+v %v", r, err)
	}
	if n := f.hitsOf("yahoo"); n != 2 {
		t.Fatalf("开一只股票应只打 2 次 Yahoo，实际 %d 次", n)
	}
	// 起始日更早、或过了一分钟，不能拿日线那次的结果充数
	if _, err := s.actions(ctx, actionsParams{Market: "US", Symbol: "NVDA", From: "2020-01-01"}); err != nil || f.hitsOf("yahoo") != 3 {
		t.Fatalf("更早的起始日应重新请求：%v %d", err, f.hitsOf("yahoo"))
	}
	clock.add(2 * time.Minute)
	if _, err := s.actions(ctx, actionsParams{Market: "US", Symbol: "NVDA", From: "2024-06-01"}); err != nil || f.hitsOf("yahoo") != 4 {
		t.Fatalf("过期后应重新请求：%v %d", err, f.hitsOf("yahoo"))
	}
}

// 单看某一天的分时（日 K 双击看历史某日、数据健康页抽查上一场）：不管那天是不是最近一场，都只打 1 次 Yahoo，
// 而且拿到的是那一天的数据。假上游按 yahooDay 给 range=1d，模拟 Yahoo 在各个时刻认为的“当天”。
func TestIntradayAloneAsksYahooOnce(t *testing.T) {
	et := func(mo time.Month, d, h, m int) time.Time { return time.Date(2026, mo, d, h, m, 0, 0, nyLoc) }
	for _, c := range []struct {
		name     string
		now      time.Time
		day      time.Time // 请求哪一场（09:30）
		minutes  int
		yahooDay time.Time // range=1d 返回哪一场
	}{
		{"盘中看一周前", et(12, 17, 10, 30), et(12, 10, 9, 30), 390, et(12, 17, 9, 30)},
		{"盘中看上一场", et(12, 17, 10, 30), et(12, 16, 9, 30), 390, et(12, 17, 9, 30)},
		{"盘中看当天", et(12, 17, 10, 30), et(12, 17, 9, 30), 60, et(12, 17, 9, 30)},
		{"收盘后看当天", et(12, 17, 17, 0), et(12, 17, 9, 30), 390, et(12, 17, 9, 30)},
		{"盘前看上一场", et(12, 17, 8, 0), et(12, 16, 9, 30), 390, et(12, 16, 9, 30)},
		{"盘前看上一场，Yahoo 已经翻到当天", et(12, 17, 8, 0), et(12, 16, 9, 30), 390, et(12, 17, 9, 30)},
		{"盘前看更早一场", et(12, 17, 8, 0), et(12, 15, 9, 30), 390, et(12, 16, 9, 30)},
		{"周末看周五", et(12, 19, 11, 0), et(12, 18, 9, 30), 390, et(12, 18, 9, 30)},
		{"周末看周四", et(12, 19, 11, 0), et(12, 17, 9, 30), 390, et(12, 18, 9, 30)},
		{"圣诞休市看平安夜半日市", et(12, 25, 11, 0), et(12, 24, 9, 30), 210, et(12, 24, 9, 30)},
		{"圣诞休市看 12-23", et(12, 25, 11, 0), et(12, 23, 9, 30), 390, et(12, 24, 9, 30)},
		{"半日市收盘后看当天", et(12, 24, 14, 0), et(12, 24, 9, 30), 210, et(12, 24, 9, 30)},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, s, _ := testService(t, c.now, nil)
			f.yahoo = yahooMinutes(c.yahooDay)
			to := c.day.Add(time.Duration(c.minutes) * time.Minute)
			r, err := s.intraday(context.Background(), intradayParams{Market: "US", Symbol: "AAPL", Period: "1m", From: c.day.UnixMilli(), To: to.UnixMilli()})
			if err != nil {
				t.Fatal(err)
			}
			if n := f.hitsOf("yahoo"); n != 1 {
				t.Errorf("应只打 1 次 Yahoo，实际 %d 次", n)
			}
			if len(r.Bars) < c.minutes || r.Bars[0].T != c.day.UnixMilli() || nyDate(time.UnixMilli(r.Bars[len(r.Bars)-1].T)) != nyDate(c.day) {
				t.Errorf("应为 %s 的 %d 根：%d 根", nyDate(c.day), c.minutes, len(r.Bars))
			}
		})
	}
}

// 休市时报价刚取过：最近一场的分时直接用它带回的分钟线；Yahoo 给的不是那一场时单独再取，不拿别的日子冒充。
func TestClosedMarketSharesQuoteMinutes(t *testing.T) {
	day := time.Date(2026, 12, 24, 9, 30, 0, 0, nyLoc) // 平安夜半日市
	for _, c := range []struct {
		yahooDay time.Time
		hits     int
	}{{day, 1}, {day.AddDate(0, 0, -1), 2}} {
		f, s, _ := testService(t, time.Date(2026, 12, 25, 11, 0, 0, 0, nyLoc), nil)
		f.yahoo = yahooMinutes(c.yahooDay)
		if _, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL"}}); err != nil {
			t.Fatal(err)
		}
		r, err := s.intraday(context.Background(), intradayParams{Market: "US", Symbol: "AAPL", Period: "1m", From: day.UnixMilli(), To: day.Add(210 * time.Minute).UnixMilli()})
		if err != nil || len(r.Bars) != 210 || r.Bars[0].T != day.UnixMilli() {
			t.Fatalf("应为 12-24 的 210 根：%d 根 %v", len(r.Bars), err)
		}
		if n := f.hitsOf("yahoo"); n != c.hits {
			t.Errorf("Yahoo 给 %s 时应打 %d 次，实际 %d 次", nyDate(c.yahooDay), c.hits, n)
		}
	}
}

// yahooMinutes 仿 Yahoo 的 1 分钟线：带 period1/period2 时给那个区间所在的那一场，range=1d 时给 last 那一场。
func yahooMinutes(last time.Time) func(http.ResponseWriter, string, url.Values) {
	return func(w http.ResponseWriter, sym string, q url.Values) {
		open := last
		if p := q.Get("period1"); p != "" {
			n, _ := strconv.ParseInt(p, 10, 64)
			open = time.Unix(n, 0)
		}
		minutes := 390
		if open.In(nyLoc).Format(time.DateOnly) == "2026-12-24" {
			minutes = 210
		}
		var ts []int64
		var px, vol []float64
		for i := range minutes {
			ts, px, vol = append(ts, open.Unix()+int64(i)*60), append(px, 100), append(vol, 10)
		}
		writeJSON(w, map[string]any{"chart": map[string]any{"result": []any{map[string]any{
			"meta":       map[string]any{"symbol": sym, "regularMarketPrice": 100.0, "regularMarketTime": ts[len(ts)-1], "previousClose": 99.0},
			"timestamp":  ts,
			"indicators": map[string]any{"quote": []any{map[string]any{"open": px, "high": px, "low": px, "close": px, "volume": vol}}},
		}}, "error": nil}})
	}
}

// Yahoo 额度用完时，单只报价马上换东财，不先白等 3 秒。
func TestQuoteSkipsYahooAtOnceWhenOutOfTokens(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)}
	f := newFake(t, clock)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	b := bases{Yahoo: srv.URL, TencentQt: srv.URL, TencentK: srv.URL, Smartbox: srv.URL, EMDelay: srv.URL, EMHis: srv.URL, Nasdaq: srv.URL}
	_, s := newPlugin(b, options{client: srv.Client(), now: clock.now})
	for s.yahoo.limiter.Allow() {
	}
	start := time.Now()
	r, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL"}})
	if err != nil || len(r.Items) != 1 || r.Items[0].Source == srcYahoo {
		t.Fatalf("应由备用源给出：%+v %v", r, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("等不到额度应马上换源，用了 %v", d)
	}
	if f.hitsOf("yahoo") != 0 {
		t.Fatal("没有额度时不应请求 Yahoo")
	}
}

// 各源的额度都用完：报价等最先补上的那个；实在等不到时报普通错误，不能报“上游不可用”——
// 宿主连续收到 5 次会把整个插件冷却 10 分钟，快速翻几只股票就会触发。
func TestAllSourcesOutOfTokens(t *testing.T) {
	_, s, _ := testService(t, time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC), nil)
	drain := func(perMin float64) {
		for _, u := range []*upstream{s.yahoo, s.emDelay, s.tencentQt, s.emHis} {
			u.limiter = mtplugin.NewLimiter(perMin, 1)
			u.limiter.Allow()
		}
	}
	req := quotesParams{Market: "US", Symbols: []string{"AAPL"}}
	drain(15) // 4 秒后各有一个
	if r, err := s.quotes(context.Background(), req); err != nil || len(r.Items) != 1 {
		t.Fatalf("应等到额度后给出报价：%+v %v", r, err)
	}
	drain(1)
	start := time.Now()
	_, err1 := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"NVDA"}})
	open := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)
	_, err2 := s.intraday(context.Background(), intradayParams{Market: "US", Symbol: "NVDA", Period: "5m", From: open.UnixMilli(), To: open.Add(time.Hour).UnixMilli()})
	_, err3 := s.fundamentals(context.Background(), fundamentalsParams{Market: "US", Symbols: []string{"NVDA"}})
	for i, err := range []error{err1, err2, err3} {
		var e *mtplugin.Error
		if !errors.As(err, &e) || e.Code != mtplugin.CodeServerError || !strings.Contains(e.Message, "额度") {
			t.Errorf("第 %d 个：额度用完应报普通错误：%v", i+1, err)
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("一分钟才有额度，应马上报错：%v", d)
	}
}

// 资讯、季度财务等额度时仍报 -32003：宿主对这两个方法单独冷却，不连累整个插件，而且只有 -32003 才会过几秒再问；
// 报普通错误的话，资讯会当成失败缓存一分钟，财务会直接记成失败。
func TestResearchOutOfTokensStaysRetryable(t *testing.T) {
	_, _, s, _ := researchService(t, researchNow, options{})
	for _, u := range []*upstream{s.tNews, s.emData, s.qtAux} {
		u.limiter = mtplugin.NewLimiter(1, 1)
		u.limiter.Allow()
	}
	_, err1 := s.newsList(context.Background(), newsParams{Market: "US", Symbol: "AAPL"})
	_, err2 := s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "AAPL"})
	for i, err := range []error{err1, err2} {
		if !isCode(err, mtplugin.CodeUpstreamUnavailable) {
			t.Errorf("第 %d 个应回 -32003：%v", i+1, err)
		}
	}
}

// 分钟线、日线的备用源真的出错：Yahoo 在等额度时，说明里要写出备用源的错；Yahoo 自己 429 时仍按“上游不可用”报，
// 不能报 -32029——宿主会把整个插件冷却 5 分钟，连报价一起停。
func TestBackupFailureIsReported(t *testing.T) {
	open := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)
	call := func(s *service) (error, error) {
		s.venues.learn("AAPL", venueNasdaq)
		_, err1 := s.intraday(context.Background(), intradayParams{Market: "US", Symbol: "AAPL", Period: "5m", From: open.UnixMilli(), To: open.Add(time.Hour).UnixMilli()})
		_, err2 := s.daily(context.Background(), dailyParams{Market: "US", Symbol: "AAPL", From: "2026-12-10", To: "2026-12-16"})
		return err1, err2
	}
	f, s, _ := testService(t, regularNow, nil)
	f.set("emh", http.StatusBadGateway)
	f.set("tk", http.StatusBadGateway)
	s.yahoo.limiter = mtplugin.NewLimiter(1, 1)
	s.yahoo.limiter.Allow()
	err1, err2 := call(s)
	for i, err := range []error{err1, err2} {
		if !isCode(err, mtplugin.CodeServerError) || !strings.Contains(err.Error(), "额度") || !strings.Contains(err.Error(), "HTTP 502") {
			t.Errorf("第 %d 个应同时写明等额度和备用源的错：%v", i+1, err)
		}
	}
	f, s, _ = testService(t, regularNow, nil)
	f.set("emh", http.StatusBadGateway)
	f.set("tk", http.StatusBadGateway)
	f.set("yahoo", http.StatusTooManyRequests)
	err1, err2 = call(s)
	for i, err := range []error{err1, err2} {
		if !isCode(err, mtplugin.CodeUpstreamUnavailable) {
			t.Errorf("第 %d 个：Yahoo 429 且备用源失败应回 -32003：%v", i+1, err)
		}
	}
}

// 盘中三方比对放在后台：比对的源很慢时，报价照常马上返回。
func TestFreshnessCheckDoesNotDelayQuotes(t *testing.T) {
	clock := &fakeClock{t: regularNow}
	f := newFake(t, clock)
	release := make(chan struct{})
	f.yahoo = func(w http.ResponseWriter, sym string, _ url.Values) {
		if strings.Contains("QQQ,TSLA", sym) {
			<-release
		}
		f.yahooQuote(w, sym)
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	b := bases{Yahoo: srv.URL, TencentQt: srv.URL, TencentK: srv.URL, Smartbox: srv.URL, EMDelay: srv.URL, EMHis: srv.URL, Nasdaq: srv.URL}
	_, s := newPlugin(b, options{client: srv.Client(), now: clock.now, noLimit: true})
	got := make(chan error, 1)
	go func() {
		_, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL", "BABA"}})
		got <- err
	}()
	select {
	case err := <-got:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("报价在等三方比对")
	}
	close(release)
	for range 100 {
		s.mon.mu.Lock()
		done := !s.mon.running && s.mon.summary != ""
		s.mon.mu.Unlock()
		if done {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("后台比对没有完成")
}
