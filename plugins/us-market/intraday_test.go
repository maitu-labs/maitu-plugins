package main

import (
	"context"
	"errors"
	"io"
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
		time.Sleep(750 * time.Millisecond)
		f.yahooQuote(w, sym)
	}
	start := time.Now()
	res, err := s.intraday(t.Context(), currentMinutes())
	d := time.Since(start)
	t.Logf("慢主源，分时返回 %v，Yahoo %d，东财 %d", d, f.hitsOf("yahoo"), f.hitsOf("emh"))
	if err != nil || len(res.Bars) < 2 || f.hitsOf("yahoo") != 1 || f.hitsOf("emh") != 0 {
		t.Fatalf("Yahoo 未超时不得抢跑东财：%d %v", len(res.Bars), err)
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

func TestIntradayBackupAge(t *testing.T) {
	for _, stamp := range []string{"23:25", "23:26"} {
		f, s, _ := testService(t, regularNow, nil)
		s.venues.learn("AAPL", venueNasdaq)
		f.set("yahoo", http.StatusBadGateway)
		// 东财给的是分钟结束时间，转成起始时刻后分别落后 6 和 5 分钟。
		f.emh = `{"data":{"klines":["2026-12-17 ` + stamp + `,328,328.5,329,325,1000,328000"]}}`
		res, err := s.intraday(t.Context(), currentMinutes())
		if stamp == "23:25" {
			if !isCode(err, mtplugin.CodeServerError) || len(res.Bars) != 0 {
				t.Fatalf("过旧应提示重试：%v %v", res, err)
			}
		} else if err != nil || len(res.Bars) != 1 {
			t.Fatalf("5 分钟仍应可用：%v %v", res, err)
		}
	}
}

type minuteTransport func(*http.Request) (*http.Response, error)

func (f minuteTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestIntradayBudgetKeepsSharedQuote(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	s.venues.learn("AAPL", venueNasdaq)
	release := make(chan struct{})
	f.yahoo = func(w http.ResponseWriter, sym string, _ url.Values) {
		<-release
		f.yahooQuote(w, sym)
	}
	transport := s.f.client.Transport
	var fallback time.Duration
	start := time.Now()
	s.f.client.Transport = minuteTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/qt/stock/kline/get" {
			fallback = time.Since(start)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return transport.RoundTrip(r)
	})
	_, err := s.intraday(t.Context(), currentMinutes())
	d := time.Since(start)
	close(release)
	_, bars, qerr := s.yahooQuote(t.Context(), "AAPL", yahooQuoteTTL)
	t.Logf("启用备用源 %v，返回重试时间 %v", fallback, d)
	if !isCode(err, mtplugin.CodeServerError) || fallback < 2900*time.Millisecond || d > 5500*time.Millisecond {
		t.Fatalf("预算不对：%v %v %v", fallback, d, err)
	}
	if qerr != nil || len(bars) == 0 || f.hitsOf("yahoo") != 1 {
		t.Fatalf("不应取消共享报价或重复请求：%v", qerr)
	}
}

type canceledBody struct{ cancel context.CancelFunc }

func (r canceledBody) Read([]byte) (int, error) { r.cancel(); return 0, context.Canceled }

func TestMinuteFetchCancellation(t *testing.T) {
	for _, status := range []int{200, 403, 429} {
		_, s, _ := testService(t, regularNow, nil)
		ctx, cancel := context.WithCancel(t.Context())
		s.f.client.Transport = minuteTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(canceledBody{cancel})}, nil
		})
		_, err := s.f.get(ctx, s.yahoo, "/")
		cancel()
		if _, cooling := s.yahoo.cooling(regularNow); err == nil || cooling != (status != 200) || s.yahoo.fails != 0 {
			t.Fatalf("HTTP %d 主动取消时记账有误：%v", status, err)
		}
	}
	_, s, _ := testService(t, regularNow, nil)
	s.f.client.Transport = minuteTransport(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := s.f.get(ctx, s.yahoo, "/"); err == nil || s.yahoo.fails != 1 {
		t.Fatalf("超时必须记一次失败：%v", err)
	}
}

func TestIntradayUpstreamLimitIsNotQueue(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	s.venues.learn("AAPL", venueNasdaq)
	f.set("yahoo", http.StatusTooManyRequests)
	f.set("emh", http.StatusBadGateway)
	if _, err := s.intraday(t.Context(), currentMinutes()); !isCode(err, mtplugin.CodeRateLimited) {
		t.Fatalf("上游限流不能提示快速重试：%v", err)
	}
}
