package main

import (
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
)

func currentMinutes() intradayParams {
	return intradayParams{Market: "US", Symbol: "AAPL", Period: "1m", From: regularNow.Add(-time.Hour).UnixMilli(), To: regularNow.UnixMilli()}
}

func TestIntradaySlowYahoo(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	s.venues.learn("AAPL", venueNasdaq)
	f.emh = `{"data":{"klines":["2026-12-17 22:31,328,328.5,329,325,1000,328000"]}}`
	f.yahoo = func(w http.ResponseWriter, sym string, _ url.Values) {
		time.Sleep(2 * time.Second)
		f.yahooQuote(w, sym)
	}
	start := time.Now()
	res, err := s.intraday(t.Context(), currentMinutes())
	d := time.Since(start)
	t.Logf("慢主源，分时返回 %v，Yahoo %d，东财 %d", d, f.hitsOf("yahoo"), f.hitsOf("emh"))
	if err != nil || d > 1500*time.Millisecond || len(res.Bars) != 1 || res.Bars[0].C != 328.5 || f.hitsOf("yahoo") != 1 || f.hitsOf("emh") != 1 {
		t.Fatalf("未先返回东财有效数据：%d %v", len(res.Bars), err)
	}
}

func TestIntradayLocalQuota(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	s.venues.learn("AAPL", venueNasdaq)
	for _, u := range []*upstream{s.yahoo, s.emHis} {
		u.limiter = mtplugin.NewLimiter(1, 1)
		u.limiter.Allow()
	}
	_, err := s.intraday(t.Context(), currentMinutes())
	var rpc *mtplugin.Error
	if !errors.As(err, &rpc) || rpc.Code != mtplugin.CodeServerError || rpc.Data == nil || f.hitsOf("yahoo")+f.hitsOf("emh") != 0 {
		t.Fatalf("额度排队应给重试时间，不应绕过限速：%v", err)
	}
	s.yahoo.limiter = mtplugin.NewLimiter(600, 1)
	s.yahoo.limiter.Allow()
	start := time.Now()
	res, err := s.intraday(t.Context(), currentMinutes())
	t.Logf("等令牌 %v", time.Since(start))
	if err != nil || len(res.Bars) == 0 || f.hitsOf("yahoo") != 1 || f.hitsOf("emh") != 0 {
		t.Fatalf("应等到令牌且只发一次：%v", err)
	}
}

func TestIntradayIgnoresUnusableBackup(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	s.venues.learn("AAPL", venueNasdaq)
	f.emh = `{"data":{"klines":["2026-12-17 03:30,328,328.5,329,325,1000,328000"]}}`
	f.yahoo = func(w http.ResponseWriter, sym string, _ url.Values) {
		time.Sleep(800 * time.Millisecond)
		f.yahooQuote(w, sym)
	}
	res, err := s.intraday(t.Context(), currentMinutes())
	if err != nil || len(res.Bars) < 2 || f.hitsOf("emh") != 1 {
		t.Fatalf("东财只有上一场不能覆盖本场：%d %v", len(res.Bars), err)
	}
	if _, _, err := s.yahooQuote(t.Context(), "AAPL", yahooQuoteTTL); err != nil || f.hitsOf("yahoo") != 1 {
		t.Fatalf("报价应复用分时缓存：%v", err)
	}
}
