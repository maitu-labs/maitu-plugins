package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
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
	var rpc *mtplugin.Error
	if !errors.As(err, &rpc) || rpc.Code != mtplugin.CodeServerError || rpc.Data == nil || string(mustJSON(t, rpc.Data)) != `{"retryAfterSec":3}` {
		t.Errorf("Yahoo 仍在途时应提示 3 秒后重试：%v", err)
	}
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

func TestSlowYahooQuoteCacheStartsOnArrival(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	start := time.Now()
	s.f.now = func() time.Time { return regularNow.Add(time.Since(start)) }
	f.yahoo = func(w http.ResponseWriter, sym string, _ url.Values) {
		if f.hitsOf("yahoo") == 1 {
			time.Sleep(yahooQuoteTTL + 100*time.Millisecond)
		}
		f.yahooQuote(w, sym)
	}
	q, _, err := s.yahooQuote(t.Context(), "AAPL", yahooQuoteTTL)
	if err != nil || q.TS != regularNow.Add(-2*time.Second).UnixMilli() {
		t.Fatalf("成交时间不应跟着缓存时间变化：%v %v", q, err)
	}
	res, err := s.intraday(t.Context(), currentMinutes())
	if err != nil || len(res.Bars) == 0 || f.hitsOf("yahoo") != 1 {
		t.Fatalf("慢请求完成后分时应命中缓存：%v 次，%v", f.hitsOf("yahoo"), err)
	}
}

func TestMinuteFallbackFilteredAndFresh(t *testing.T) {
	for _, tc := range []struct {
		name, period, line string
		post, want         bool
	}{
		{"五分钟空包", "5m", "", false, false},
		{"盘后一分钟空包", "1m", "", true, false},
		{"盘后过滤后为空", "1m", "2026-12-18 05:00,0,0,0,0,2,9", true, false},
		{"盘中五分钟落后一小时", "5m", "2026-12-17 22:35,1,1,1,1,2,9", false, false},
		{"盘后一分钟落后一小时", "1m", "2026-12-18 04:01,1,1,1,1,2,9", true, false},
		{"盘后一分钟收盘", "1m", "2026-12-18 05:00,1,1,1,1,2,9", true, true},
		{"盘中五分钟刚收", "5m", "2026-12-17 23:30,1,1,1,1,2,9", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, now := currentMinutes(), regularNow
			req.Period = tc.period
			if tc.post {
				now = time.Date(2026, 12, 17, 21, 30, 0, 0, time.UTC)
				req.To = now.Add(-30 * time.Minute).UnixMilli()
			}
			f, s, _ := testService(t, now, nil)
			s.venues.learn("AAPL", venueNasdaq)
			f.set("yahoo", http.StatusBadGateway)
			f.emh = `{"data":{"klines":["` + tc.line + `"]}}`
			res, err := s.intraday(t.Context(), req)
			if tc.want {
				if err != nil || len(res.Bars) != 1 {
					t.Fatalf("应采用备用源：%v %v", res, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "稍后重试") || len(res.Bars) > 0 {
				t.Fatalf("不可用的备用源不能缓存成功：%v %v", res, err)
			}
			if f.hitsOf("yahoo") != 1 {
				t.Errorf("主源失败不应重复询问：%d", f.hitsOf("yahoo"))
			}
		})
	}
}

func TestMinuteRateLimitBeforeQueue(t *testing.T) {
	for _, period := range []string{"1m", "5m", "post"} {
		for _, limited := range []string{"yahoo", "emh"} {
			t.Run(period+"/"+limited, func(t *testing.T) {
				req, now := currentMinutes(), regularNow
				if period == "post" {
					now = time.Date(2026, 12, 17, 21, 30, 0, 0, time.UTC)
					req.To = now.Add(-30 * time.Minute).UnixMilli()
				} else {
					req.Period = period
				}
				f, s, clock := testService(t, now, nil)
				s.venues.learn("AAPL", venueNasdaq)
				f.set(limited, http.StatusTooManyRequests)
				other := s.yahoo
				if limited == "yahoo" {
					other = s.emHis
				}
				other.limiter = mtplugin.NewLimiter(1, 1)
				other.limiter.Allow()
				for attempt := range 2 {
					_, err := s.intraday(t.Context(), req)
					if !isCode(err, mtplugin.CodeRateLimited) {
						t.Errorf("第 %d 次：429 及其冷却不能快速重试：%v", attempt+1, err)
					}
					clock.add(3 * time.Second)
				}
				if f.hitsOf(limited) != 1 {
					t.Errorf("冷却期重复请求 %s", limited)
				}
			})
		}
	}
}

func TestMinuteRechecksLateYahoo(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{{"备用源失败", 503}, {"备用源空包", 200}, {"备用源限流", 429}} {
		t.Run(tc.name, func(t *testing.T) {
			f, s, _ := testService(t, regularNow, nil)
			s.venues.learn("AAPL", venueNasdaq)
			f.yahoo = func(w http.ResponseWriter, sym string, _ url.Values) {
				time.Sleep(3600 * time.Millisecond)
				f.yahooQuote(w, sym)
			}
			f.emh = `{"data":{"klines":[]}}`
			if tc.status != 200 {
				f.set("emh", tc.status)
			}
			transport := s.f.client.Transport
			s.f.client.Transport = minuteTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/qt/stock/kline/get" {
					time.Sleep(time.Second)
				}
				return transport.RoundTrip(r)
			})
			start := time.Now()
			res, err := s.intraday(t.Context(), currentMinutes())
			t.Logf("用时 %v，分钟线 %d 根", time.Since(start), len(res.Bars))
			if f.hitsOf("yahoo") != 1 || f.hitsOf("emh") != 1 {
				t.Fatal("复查只读缓存，不能再次请求")
			}
			if tc.status == 429 {
				if !isCode(err, mtplugin.CodeRateLimited) {
					t.Fatalf("真实限流优先：%v", err)
				}
			} else if err != nil || len(res.Bars) < 2 {
				t.Fatalf("应读到第 3.6 秒返回的当日分钟线：%v", err)
			}
		})
	}
}
