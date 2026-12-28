package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"time"
)

// Yahoo v8/finance/chart：报价（regularMarketPrice/Time，Unix 秒）、分钟 K、日 K、拆股分红事件。
// 实测：日 K 的开高低收与成交量已经按拆股调整过（AAPL 2020-08-19 收盘 115.71，原始价约 462.8），
// adjclose 是拆股加分红的前复权价；拆股事件带 numerator/denominator，分红事件带每股金额。

type yahooChart struct {
	Chart struct {
		Result []yahooResult `json:"result"`
		Error  *struct {
			Code        string `json:"code"`
			Description string `json:"description"`
		} `json:"error"`
	} `json:"chart"`
}

type yahooResult struct {
	Meta struct {
		Currency             string  `json:"currency"`
		Symbol               string  `json:"symbol"`
		ExchangeTimezoneName string  `json:"exchangeTimezoneName"`
		InstrumentType       string  `json:"instrumentType"`
		RegularMarketPrice   float64 `json:"regularMarketPrice"`
		RegularMarketTime    int64   `json:"regularMarketTime"`
		RegularMarketDayHigh float64 `json:"regularMarketDayHigh"`
		RegularMarketDayLow  float64 `json:"regularMarketDayLow"`
		RegularMarketVolume  float64 `json:"regularMarketVolume"`
		PreviousClose        float64 `json:"previousClose"`
		ChartPreviousClose   float64 `json:"chartPreviousClose"`
		LongName             string  `json:"longName"`
		ShortName            string  `json:"shortName"`
	} `json:"meta"`
	Timestamp []int64 `json:"timestamp"`
	Events    struct {
		Dividends map[string]struct {
			Amount float64 `json:"amount"`
			Date   int64   `json:"date"`
		} `json:"dividends"`
		Splits map[string]struct {
			Date        int64   `json:"date"`
			Numerator   float64 `json:"numerator"`
			Denominator float64 `json:"denominator"`
		} `json:"splits"`
	} `json:"events"`
	Indicators struct {
		Quote []struct {
			Open   []*float64 `json:"open"`
			High   []*float64 `json:"high"`
			Low    []*float64 `json:"low"`
			Close  []*float64 `json:"close"`
			Volume []*float64 `json:"volume"`
		} `json:"quote"`
		Adjclose []struct {
			Adjclose []*float64 `json:"adjclose"`
		} `json:"adjclose"`
	} `json:"indicators"`
}

// ohlcv 是一根 K 线（T 为开始时间，Unix 秒）。
type ohlcv struct {
	T                 int64
	O, H, L, C, V, AC float64 // AC：Yahoo 的 adjclose（只有日 K 有）
}

type splitEvent struct {
	T     int64
	Ratio float64 // 新股数 / 旧股数，如 4 表示 1 拆 4
}

type divEvent struct {
	T      int64
	Amount float64
}

func parseYahoo(body []byte) (*yahooResult, error) {
	var c yahooChart
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, fmt.Errorf("Yahoo 返回不是合法 JSON")
	}
	if c.Chart.Error != nil {
		return nil, fmt.Errorf("Yahoo：%s", c.Chart.Error.Description)
	}
	if len(c.Chart.Result) == 0 {
		return nil, fmt.Errorf("Yahoo 没有返回数据")
	}
	return &c.Chart.Result[0], nil
}

func (r *yahooResult) bars() []ohlcv {
	if len(r.Indicators.Quote) == 0 {
		return nil
	}
	q := r.Indicators.Quote[0]
	var adj []*float64
	if len(r.Indicators.Adjclose) > 0 {
		adj = r.Indicators.Adjclose[0].Adjclose
	}
	at := func(a []*float64, i int) (float64, bool) {
		if i >= len(a) || a[i] == nil {
			return 0, false
		}
		return *a[i], true
	}
	out := make([]ohlcv, 0, len(r.Timestamp))
	for i, t := range r.Timestamp {
		o, ok1 := at(q.Open, i)
		h, ok2 := at(q.High, i)
		l, ok3 := at(q.Low, i)
		c, ok4 := at(q.Close, i)
		if !ok1 || !ok2 || !ok3 || !ok4 || !(o > 0 && h > 0 && l > 0 && c > 0) {
			continue // 停牌或无成交的分钟，Yahoo 用 null 占位
		}
		v, _ := at(q.Volume, i)
		ac, _ := at(adj, i)
		out = append(out, ohlcv{T: t, O: o, H: h, L: l, C: c, V: max(v, 0), AC: ac})
	}
	return out
}

func (r *yahooResult) splits() []splitEvent {
	out := make([]splitEvent, 0, len(r.Events.Splits))
	for _, s := range r.Events.Splits {
		if s.Numerator > 0 && s.Denominator > 0 && s.Numerator != s.Denominator {
			out = append(out, splitEvent{T: s.Date, Ratio: s.Numerator / s.Denominator})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].T < out[j].T })
	return out
}

func (r *yahooResult) dividends() []divEvent {
	out := make([]divEvent, 0, len(r.Events.Dividends))
	for _, d := range r.Events.Dividends {
		if d.Amount > 0 {
			out = append(out, divEvent{T: d.Date, Amount: d.Amount})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].T < out[j].T })
	return out
}

// yahooChartPath 拼 chart 请求；interval 为 1m/5m/15m/30m/60m/1d/1mo。
func yahooChartPath(sym string, interval string, from, to time.Time, events bool) string {
	q := url.Values{}
	q.Set("interval", interval)
	q.Set("period1", strconv.FormatInt(from.Unix(), 10))
	q.Set("period2", strconv.FormatInt(to.Unix(), 10))
	q.Set("includePrePost", "false")
	if events {
		q.Set("events", "div,splits")
	}
	return "/v8/finance/chart/" + url.PathEscape(yahooSymbol(sym)) + "?" + q.Encode()
}

// yahooQuotePath 用当天的 1 分钟线取报价：同一个请求既有 regularMarketPrice/Time，也有当天的分钟 K（三方比对要用）。
func yahooQuotePath(sym string) string {
	return "/v8/finance/chart/" + url.PathEscape(yahooSymbol(sym)) + "?range=1d&interval=1m&includePrePost=false"
}

func (s *service) yahooChart(ctx context.Context, path string) (*yahooResult, error) {
	body, err := s.f.get(ctx, s.yahoo, path)
	if err != nil {
		return nil, err
	}
	r, err := parseYahoo(body)
	if err != nil {
		s.f.markBad(s.yahoo)
		return nil, err
	}
	return r, nil
}

// Yahoo 报价按代码短缓存：看盘页单只、三方比对（QQQ）、批量里只有 Yahoo 能取的 SOX 会在同一个轮询周期里
// 反复请求同一只，缓存能把 Yahoo 的请求量压在每分钟个位数。
const (
	yahooQuoteTTL     = 10 * time.Second // 单只与三方比对
	yahooFillQuoteTTL = 45 * time.Second // 批量里由 Yahoo 兜底的（含 SOX）
)

type yahooCacheEntry struct {
	at   time.Time
	q    quote
	bars []ohlcv
}

// yahooFlight 是正在进行的一次报价请求：看盘页的报价和 1 分钟线几乎同时来，合用一次上游请求。
type yahooFlight struct {
	done chan struct{}
	q    quote
	bars []ohlcv
	err  error
}

// yahooQuoteInHand 判断这只的报价是不是 maxAge 内取过或正在取：是的话 yahooQuote 不会另发请求。
func (s *service) yahooQuoteInHand(sym string, maxAge time.Duration) bool {
	s.yahooMu.Lock()
	defer s.yahooMu.Unlock()
	if _, ok := s.yahooFlights[sym]; ok {
		return true
	}
	e, ok := s.yahooCache[sym]
	return ok && s.f.now().Sub(e.at) < maxAge
}

// yahooQuote 取一只的报价，同时返回当天的 1 分钟线；maxAge 内取过的直接用缓存。
func (s *service) yahooQuote(ctx context.Context, sym string, maxAge time.Duration) (quote, []ohlcv, error) {
	now := s.f.now()
	s.yahooMu.Lock()
	if e, ok := s.yahooCache[sym]; ok && now.Sub(e.at) < maxAge {
		s.yahooMu.Unlock()
		return e.q, e.bars, nil
	}
	fl := s.yahooFlights[sym]
	if fl == nil && ctx.Err() == nil {
		fl = &yahooFlight{done: make(chan struct{}), err: errInternal}
		s.yahooFlights[sym] = fl
		// 请求由报价和分时共享，仍受令牌和 HTTP 超时约束。先来的调用方也只取消自己的等待。
		go s.runYahooQuote(context.WithoutCancel(ctx), sym, now, fl)
	}
	s.yahooMu.Unlock()
	if fl == nil {
		return quote{}, nil, ctx.Err()
	}
	select {
	case <-fl.done:
		return fl.q, fl.bars, fl.err
	case <-ctx.Done():
		return quote{}, nil, ctx.Err()
	}
}

func (s *service) runYahooQuote(ctx context.Context, sym string, now time.Time, fl *yahooFlight) {
	defer func() {
		if recover() != nil {
			fl.err = errInternal
		}
		s.yahooMu.Lock()
		delete(s.yahooFlights, sym)
		if fl.err == nil {
			if len(s.yahooCache) > 200 {
				clear(s.yahooCache)
			}
			s.yahooCache[sym] = yahooCacheEntry{at: now, q: fl.q, bars: fl.bars}
		}
		s.yahooMu.Unlock()
		close(fl.done)
	}()
	fl.q, fl.bars, fl.err = s.fetchYahooQuote(ctx, sym)
}

func (s *service) fetchYahooQuote(ctx context.Context, sym string) (quote, []ohlcv, error) {
	r, err := s.yahooChart(ctx, yahooQuotePath(sym))
	if err != nil {
		return quote{}, nil, err
	}
	m := r.Meta
	if !(m.RegularMarketPrice > 0) || m.RegularMarketTime <= 0 {
		return quote{}, nil, fmt.Errorf("Yahoo 没有 %s 的报价", sym)
	}
	bars := r.bars()
	q := quote{
		Symbol:    sym,
		Price:     m.RegularMarketPrice,
		PrevClose: firstPositive(m.PreviousClose, m.ChartPreviousClose),
		High:      m.RegularMarketDayHigh,
		Low:       m.RegularMarketDayLow,
		Volume:    max(m.RegularMarketVolume, 0),
		TS:        m.RegularMarketTime * 1000,
		Source:    srcYahoo,
	}
	// 当天第一根常规时段分钟线的开盘价就是当天开盘价（只在报价时间与分钟线同一天时成立）。
	if len(bars) > 0 && nyDate(time.Unix(bars[0].T, 0)) == nyDate(time.Unix(m.RegularMarketTime, 0)) {
		q.Open = bars[0].O
	}
	if m.LongName != "" || m.ShortName != "" {
		s.names.learnEn(sym, firstNonEmpty(m.ShortName, m.LongName))
	}
	return q, bars, nil
}

func firstPositive(vs ...float64) float64 {
	for _, v := range vs {
		if v > 0 {
			return v
		}
	}
	return 0
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
