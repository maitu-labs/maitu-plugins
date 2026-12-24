package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"testing"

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
