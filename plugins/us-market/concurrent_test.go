package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
)

// 清单声明了并发：宿主会同时发多个请求，各方法一起跑不能有数据竞争（CI 带 -race 跑），也不能重复打上游。
func TestMethodsRunConcurrently(t *testing.T) {
	_, m, err := mtplugin.FromManifest(manifest)
	if err != nil || m.MaxConcurrency < 2 {
		t.Fatalf("清单应声明 maxConcurrency：%d %v", m.MaxConcurrency, err)
	}
	f, s, _ := testService(t, regularNow, nil)
	f.yahoo = func(w http.ResponseWriter, sym string, q url.Values) {
		if q.Get("interval") == "1m" {
			f.yahooQuote(w, sym)
			return
		}
		yahooNVDA(w, sym, q)
	}
	ctx := context.Background()
	from, to := regularNow.Add(-60*60*1e9).UnixMilli(), regularNow.UnixMilli()
	calls := []func() (any, error){
		func() (any, error) { return s.quotes(ctx, quotesParams{Market: "US", Symbols: []string{"AAPL"}}) },
		func() (any, error) {
			return s.quotes(ctx, quotesParams{Market: "US", Symbols: []string{"QQQ", "BABA"}})
		},
		func() (any, error) {
			return s.intraday(ctx, intradayParams{Market: "US", Symbol: "AAPL", Period: "1m", From: from, To: to})
		},
		func() (any, error) {
			return s.daily(ctx, dailyParams{Market: "US", Symbol: "NVDA", From: "2024-06-01", To: "2026-12-16"})
		},
		func() (any, error) {
			return s.actions(ctx, actionsParams{Market: "US", Symbol: "NVDA", From: "2024-06-01"})
		},
		func() (any, error) {
			return s.fundamentals(ctx, fundamentalsParams{Market: "US", Symbols: []string{"AAPL"}})
		},
		func() (any, error) { return health(s), nil },
	}
	var wg sync.WaitGroup
	for range 10 {
		for i, call := range calls {
			wg.Go(func() {
				r, err := call()
				if err != nil {
					t.Errorf("第 %d 个方法：%v", i, err)
				}
				if _, err := json.Marshal(r); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
}

// 目录、搜索和四个研究类方法一起跑，后台取数队列同时在写缓存：不能有数据竞争，目录与资讯、财务各只取一次。
func TestResearchAndDirectoryRunConcurrently(t *testing.T) {
	rf, f, s, _ := researchService(t, researchNow, options{})
	nl, ol := fakeDirectory(1500)
	f.nasdaq = map[string]string{"nasdaqlisted.txt": nl, "otherlisted.txt": ol}
	ctx := context.Background()
	batch := batchParams{Market: "US", Symbols: []string{"AAPL", "BABA", "ACU"}}
	calls := []func() (any, error){
		func() (any, error) { return s.list(ctx, listParams{Market: "US"}) },
		func() (any, error) { return s.search(ctx, searchParams{Market: "US", Q: "AAPL", Limit: 5}) },
		func() (any, error) { return s.search(ctx, searchParams{Market: "US", Q: "苹果", Limit: 5}) },
		func() (any, error) { return s.eventsUpcoming(ctx, batch) },
		func() (any, error) { return s.estimatesSnapshot(ctx, batch) },
		func() (any, error) { return s.newsList(ctx, newsParams{Market: "US", Symbol: "AAPL"}) },
		func() (any, error) { return s.financialsQuarterly(ctx, finParams{Market: "US", Symbol: "AAPL"}) },
		func() (any, error) {
			return s.quotes(ctx, quotesParams{Market: "US", Symbols: []string{"AAPL", "BABA"}})
		},
		func() (any, error) { return health(s), nil },
	}
	stop, drained := make(chan struct{}), make(chan struct{})
	go func() { // 正式运行时的后台队列也只有一个协程
		defer close(drained)
		for {
			s.drainSummary(ctx)
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	var wg sync.WaitGroup
	for range 8 {
		for i, call := range calls {
			wg.Go(func() {
				r, err := call()
				if err != nil {
					t.Errorf("第 %d 个方法：%v", i, err)
				}
				if _, err := json.Marshal(r); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	close(stop)
	<-drained
	if n := f.hitsOf("nasdaq"); n != 2 { // 两个目录文件各一次
		t.Errorf("目录应只下载一次：%d", n)
	}
	if a, b := rf.hitsOf("news"), rf.hitsOf("em"); a != 1 || b != 1 {
		t.Errorf("同一只的资讯、财务应只取一次：%d %d", a, b)
	}
}
