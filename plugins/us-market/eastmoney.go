package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// 东财：
//   - 批量报价 push2delay.eastmoney.com/api/qt/ulist.np/get?secids=105.AAPL,106.BRK_B,107.SPY（测试机出口的 push2 会被
//     302 到 push2delay）。f124 推测是服务器时间而不是成交时间，不能用来证明新鲜，只能靠三方价格比对。
//   - K 线 push2his.eastmoney.com（日线、分钟线，分钟线时间是北京时间）：严格限流、经常连不上，只作补缺，
//     失败一次就熔断 10 分钟。

var shLoc = mustLoc("Asia/Shanghai")

const emFields = "f2,f5,f6,f12,f13,f14,f15,f16,f17,f18,f124"

// emNum 兼容东财用 "-" 表示缺失。
type emNum float64

func (n *emNum) UnmarshalJSON(b []byte) error {
	var f float64
	if err := json.Unmarshal(b, &f); err == nil {
		*n = emNum(f)
		return nil
	}
	*n = 0
	return nil
}

type emQuote struct {
	quote
	NameCn string
	Venue  venue
}

func parseEMList(body []byte) (map[string]emQuote, error) {
	var r struct {
		RC   int `json:"rc"`
		Data *struct {
			Diff []struct {
				Price  emNum  `json:"f2"`
				Vol    emNum  `json:"f5"`
				Amount emNum  `json:"f6"`
				Code   string `json:"f12"`
				Market int    `json:"f13"`
				Name   string `json:"f14"`
				High   emNum  `json:"f15"`
				Low    emNum  `json:"f16"`
				Open   emNum  `json:"f17"`
				Prev   emNum  `json:"f18"`
				Time   int64  `json:"f124"`
			} `json:"diff"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("东财报价返回不是合法 JSON")
	}
	out := map[string]emQuote{}
	if r.Data == nil {
		return out, nil
	}
	for _, d := range r.Data.Diff {
		sym := emSymbol(d.Market, d.Code)
		if sym == "" || !(d.Price > 0) || d.Time <= 0 {
			continue
		}
		out[sym] = emQuote{
			quote: quote{
				Symbol: sym, Price: float64(d.Price), PrevClose: max(float64(d.Prev), 0), Open: max(float64(d.Open), 0),
				High: max(float64(d.High), 0), Low: max(float64(d.Low), 0), Volume: max(float64(d.Vol), 0),
				Amount: max(float64(d.Amount), 0), TS: d.Time * 1000, Source: srcEastmoney,
			},
			NameCn: strings.TrimSpace(d.Name),
			Venue:  venueFromEM(d.Market),
		}
	}
	return out, nil
}

func (s *service) emQuotes(ctx context.Context, syms []string) (map[string]emQuote, error) {
	// 批量时只用已知的交易所，不逐只去问腾讯（否则腾讯不稳定时一次报价可能发出几十个请求）；
	// 未知的三个前缀一起试，东财只回存在的那个。
	var secids []string
	for _, sym := range syms {
		secids = append(secids, emSecIDs(sym, s.venues.get(sym))...)
	}
	if len(secids) == 0 {
		return map[string]emQuote{}, nil
	}
	q := url.Values{}
	q.Set("fltt", "2")
	q.Set("invt", "2")
	q.Set("fields", emFields)
	q.Set("secids", strings.Join(secids, ","))
	body, err := s.f.get(ctx, s.emDelay, "/api/qt/ulist.np/get?"+q.Encode())
	if err != nil {
		return nil, err
	}
	out, err := parseEMList(body)
	if err != nil {
		s.f.markBad(s.emDelay)
		return nil, err
	}
	for sym, q := range out {
		s.names.learnCn(sym, q.NameCn)
		s.venues.learn(sym, q.Venue)
	}
	return out, nil
}

// emKlines 从 push2his 取 K 线：klt 101=日线，1/5/15/30/60=分钟线。返回原始行。
func (s *service) emKlines(ctx context.Context, sym string, klt int, beg, end string) ([]string, error) {
	ids := emSecIDs(sym, s.venueOf(ctx, sym))
	if len(ids) != 1 {
		return nil, fmt.Errorf("东财 K 线需要先知道 %s 的交易所", sym)
	}
	q := url.Values{}
	q.Set("secid", ids[0])
	q.Set("fields1", "f1,f2,f3")
	q.Set("fields2", "f51,f52,f53,f54,f55,f56,f57")
	q.Set("klt", strconv.Itoa(klt))
	q.Set("fqt", "0")
	q.Set("beg", beg)
	q.Set("end", end)
	body, err := s.f.get(ctx, s.emHis, "/api/qt/stock/kline/get?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var r struct {
		Data *struct {
			Klines []string `json:"klines"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		s.f.markBad(s.emHis)
		return nil, fmt.Errorf("东财 K 线返回不是合法 JSON")
	}
	if r.Data == nil {
		return nil, nil
	}
	return r.Data.Klines, nil
}

// parseEMKline 解析一行 "日期或时间,开,收,高,低,量,额"。
func parseEMKline(line string) (stamp string, o, c, h, l, v, amt float64, ok bool) {
	f := strings.Split(line, ",")
	if len(f) < 7 {
		return
	}
	vals := make([]float64, 6)
	for i := range 6 {
		x, err := strconv.ParseFloat(f[i+1], 64)
		if err != nil {
			return
		}
		vals[i] = x
	}
	return f[0], vals[0], vals[1], vals[2], vals[3], vals[4], vals[5], true
}

func (s *service) emDaily(ctx context.Context, sym, from, to string) ([]dailyBar, error) {
	lines, err := s.emKlines(ctx, sym, 101, strings.ReplaceAll(from, "-", ""), strings.ReplaceAll(to, "-", ""))
	if err != nil {
		return nil, err
	}
	out := make([]dailyBar, 0, len(lines))
	for _, line := range lines {
		d, o, c, h, l, v, amt, ok := parseEMKline(line)
		if !ok || !validDate(d) || d < from || d > to {
			continue
		}
		out = append(out, dailyBar{Date: d, O: o, H: h, L: l, C: c, V: v, Amount: amt})
	}
	return out, nil
}

// emIntraday 取分钟线。东财分钟线的时间是北京时间、标的是这根 K 线的结束时刻，换成开始时刻的 Unix 毫秒。
func (s *service) emIntraday(ctx context.Context, sym string, minutes int, from, to time.Time) ([]intradayBar, error) {
	beg := from.In(shLoc).Format("20060102")
	end := to.In(shLoc).Format("20060102")
	lines, err := s.emKlines(ctx, sym, minutes, beg, end)
	if err != nil {
		return nil, err
	}
	out := make([]intradayBar, 0, len(lines))
	for _, line := range lines {
		stamp, o, c, h, l, v, amt, ok := parseEMKline(line)
		if !ok {
			continue
		}
		t, err := time.ParseInLocation("2006-01-02 15:04", stamp, shLoc)
		if err != nil {
			continue
		}
		start := t.Add(-time.Duration(minutes) * time.Minute)
		out = append(out, intradayBar{T: start.UnixMilli(), O: o, H: h, L: l, C: c, V: v, Amount: amt})
	}
	return out, nil
}
