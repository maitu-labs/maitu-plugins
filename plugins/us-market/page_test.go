package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// 请求的不是报价那一天（盘前看上一场、5 分钟线）：照旧单独取，不拿别的日子的分钟线冒充。
func TestSessionMinutesOnlyForQuoteDay(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	day := time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC)
	var paths []url.Values
	f.yahoo = func(w http.ResponseWriter, sym string, q url.Values) { paths = append(paths, q); f.yahooQuote(w, sym) }
	r, err := s.intraday(context.Background(), intradayParams{Market: "US", Symbol: "AAPL", Period: "1m", From: day.UnixMilli(), To: day.Add(390 * time.Minute).UnixMilli()})
	if err != nil || len(r.Bars) != 0 {
		t.Fatalf("12-17 的分钟线不能当成 12-16 的：%d 根 %v", len(r.Bars), err)
	}
	if last := paths[len(paths)-1]; last.Get("period1") == "" {
		t.Fatalf("应按区间单独请求：%v", paths)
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
