package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

// 腾讯：
//   - 批量报价 qt.gtimg.cn/q=usAAPL,usBRK.B,usINX（GBK 编码，~ 分隔）。字段 30 是不带时区的美东时间；
//     实测字段：1 中文名、2 带后缀代码（AAPL.OQ / BABA.N / SPY.AM / .INX）、3 现价、4 昨收、5 今开、6 成交量（股）、
//     30 时间、33 最高、34 最低、35 币种、37 成交额、39 市盈率、45 总市值（亿美元）、46 英文名、47 每股收益、
//     51 市净率、52 股息率（%）。
//   - K 线 web.ifzq.gtimg.cn/appstock/app/fqkline/get?param=usAAPL.OQ,day,from,to,count,
//     返回 [日期, 开, 收, 高, 低, 量, {除权信息}]，是**不复权**的原始价（NVDA 2024-06-07 收 1208.88，06-10 拆股后 121.79）。
//   - 搜索 smartbox.gtimg.cn/s3/?v=2&q=苹果&t=us，返回 v_hint="us~aapl.oq~苹果~pg~GP^..."。

const tencentQtMaxBatch = 50

type tencentQuote struct {
	quote
	NameCn, NameEn string
	Venue          venue
	PE, PB, DivY   *float64 // 缺失为 nil；DivY 是百分数（0.33 表示 0.33%）
	MarketCap      *float64 // 美元
	Date           string   // 报价所在的美东日期
}

func decodeGBK(b []byte) []byte {
	out, err := io.ReadAll(transform.NewReader(bytes.NewReader(b), simplifiedchinese.GB18030.NewDecoder()))
	if err != nil {
		return b
	}
	return out
}

// parseTencentQt 解析批量报价。codes 是请求代码（usAAPL）→ 统一代码。
func parseTencentQt(body []byte, codes map[string]string) map[string]tencentQuote {
	out := map[string]tencentQuote{}
	for _, line := range strings.Split(string(decodeGBK(body)), ";") {
		line = strings.TrimSpace(line)
		key, val, ok := strings.Cut(line, "=")
		if !ok || !strings.HasPrefix(key, "v_") {
			continue
		}
		sym, ok := codes[strings.TrimPrefix(key, "v_")]
		if !ok {
			continue
		}
		val = strings.Trim(val, `"`)
		f := strings.Split(val, "~")
		if len(f) < 38 {
			continue
		}
		num := func(i int) float64 {
			if i >= len(f) {
				return 0
			}
			v, err := strconv.ParseFloat(strings.TrimSpace(f[i]), 64)
			if err != nil || v != v {
				return 0
			}
			return v
		}
		price := num(3)
		ts, err := time.ParseInLocation(time.DateTime, strings.TrimSpace(f[30]), nyLoc)
		if !(price > 0) || err != nil {
			continue
		}
		_, v := splitTencentCode(f[2])
		q := tencentQuote{
			quote: quote{
				Symbol: sym, Price: price, PrevClose: max(num(4), 0), Open: max(num(5), 0),
				High: max(num(33), 0), Low: max(num(34), 0), Volume: max(num(6), 0), Amount: max(num(37), 0),
				TS: ts.UnixMilli(), Source: srcTencent,
			},
			NameCn: strings.TrimSpace(f[1]),
			Venue:  v,
			Date:   ts.Format(time.DateOnly),
		}
		if len(f) > 52 {
			q.NameEn = strings.TrimSpace(f[46])
			q.PE, q.PB, q.DivY = opt(f[39]), opt(f[51]), opt(f[52])
			if mc := opt(f[45]); mc != nil && *mc > 0 {
				v := *mc * 1e8 // 亿美元 → 美元
				q.MarketCap = &v
			}
		}
		out[sym] = q
	}
	return out
}

// opt 解析可缺失的数值：空串或非数字为 nil。
func opt(s string) *float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}

// tencentQuotes 批量取报价（≤50 只一次请求），同时记下中文名与交易所。
func (s *service) tencentQuotes(ctx context.Context, syms []string) (map[string]tencentQuote, error) {
	return s.tencentQuotesVia(ctx, s.tencentQt, syms)
}

// tencentQuotesVia 同 tencentQuotes，但走指定的上游（限速桶）：资讯学交易所后缀时用 qtAux，不占报价的令牌。
func (s *service) tencentQuotesVia(ctx context.Context, u *upstream, syms []string) (map[string]tencentQuote, error) {
	out := map[string]tencentQuote{}
	for start := 0; start < len(syms); start += tencentQtMaxBatch {
		chunk := syms[start:min(start+tencentQtMaxBatch, len(syms))]
		codes := map[string]string{}
		list := make([]string, 0, len(chunk))
		for _, sym := range chunk {
			if c := tencentQuoteCode(sym); c != "" {
				codes[c] = sym
				list = append(list, c)
			}
		}
		if len(list) == 0 {
			continue
		}
		body, err := s.f.get(ctx, u, "/q="+strings.Join(list, ","))
		if err != nil {
			return out, err
		}
		got := parseTencentQt(body, codes)
		if len(got) == 0 && !bytes.Contains(body, []byte("v_")) {
			s.f.markBad(u) // 200 但不是报价格式
			return out, fmt.Errorf("腾讯报价返回格式不对")
		}
		for sym, q := range got {
			out[sym] = q
			s.names.learnCn(sym, q.NameCn)
			s.names.learnEn(sym, q.NameEn)
			s.venues.learn(sym, q.Venue)
		}
	}
	return out, nil
}

// tencentDaily 取不复权日 K（只作 Yahoo 的备用）。
func (s *service) tencentDaily(ctx context.Context, sym, from, to string) ([]dailyBar, error) {
	v := s.venueOf(ctx, sym)
	code := tencentKlineCode(sym, v)
	if code == "" {
		return nil, fmt.Errorf("腾讯 K 线不支持 %s", sym)
	}
	f, _ := time.Parse(time.DateOnly, from)
	t, _ := time.Parse(time.DateOnly, to)
	count := min(int(t.Sub(f).Hours()/24)+1, 2000)
	body, err := s.f.get(ctx, s.tencentK, "/appstock/app/fqkline/get?param="+url.QueryEscape(fmt.Sprintf("%s,day,%s,%s,%d,", code, from, to, count)))
	if err != nil {
		return nil, err
	}
	var r struct {
		Code int                        `json:"code"`
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil || r.Code != 0 {
		s.f.markBad(s.tencentK)
		return nil, fmt.Errorf("腾讯 K 线返回格式不对")
	}
	var d struct {
		Day    [][]any `json:"day"`
		QfqDay [][]any `json:"qfqday"`
	}
	if raw, ok := r.Data[code]; ok {
		_ = json.Unmarshal(raw, &d)
	}
	rows := d.Day
	if len(rows) == 0 {
		rows = d.QfqDay
	}
	out := make([]dailyBar, 0, len(rows))
	for _, row := range rows {
		if len(row) < 6 {
			continue
		}
		date, _ := row[0].(string)
		vals := make([]float64, 5)
		ok := true
		for i := range 5 {
			sv, _ := row[i+1].(string)
			x, err := strconv.ParseFloat(sv, 64)
			if err != nil {
				ok = false
				break
			}
			vals[i] = x
		}
		if !ok || !validDate(date) || date < from || date > to {
			continue
		}
		// 腾讯顺序：开、收、高、低、量。
		out = append(out, dailyBar{Date: date, O: vals[0], C: vals[1], H: vals[2], L: vals[3], V: vals[4]})
	}
	return out, nil
}

type smartHit struct {
	Symbol string
	NameCn string
	Venue  venue
	ETF    bool
}

// parseSmartbox 解析腾讯搜索：只留美股、且后缀是 .oq/.n/.am 的（.ps 等场外代码不要）。
func parseSmartbox(body []byte) []smartHit {
	s := strings.TrimSpace(string(body))
	_, val, ok := strings.Cut(s, "=")
	if !ok {
		return nil
	}
	val = strings.TrimSuffix(strings.TrimSpace(val), ";")
	inner, err := strconv.Unquote(val)
	if err != nil {
		inner = strings.Trim(val, `"`)
	}
	if inner == "" || inner == "N" {
		return nil
	}
	var out []smartHit
	for _, item := range strings.Split(inner, "^") {
		f := strings.Split(item, "~")
		if len(f) < 3 || f[0] != "us" {
			continue
		}
		sym, v := splitTencentCode(f[1])
		if v == venueUnknown || normalizeSymbol(sym) == "" {
			continue
		}
		name := strings.TrimSpace(f[2])
		hasCJK := strings.ContainsFunc(name, func(r rune) bool { return r >= 0x4E00 && r <= 0x9FFF })
		hit := smartHit{Symbol: sym, Venue: v, ETF: strings.Contains(strings.ToUpper(name), "ETF")}
		if hasCJK {
			hit.NameCn = name
		}
		out = append(out, hit)
	}
	return out
}

func (s *service) smartbox(ctx context.Context, q string) ([]smartHit, error) {
	body, err := s.f.get(ctx, s.smart, "/s3/?v=2&t=us&q="+url.QueryEscape(q))
	if err != nil {
		return nil, err
	}
	hits := parseSmartbox(body)
	for _, h := range hits {
		s.names.learnCn(h.Symbol, h.NameCn)
		s.venues.learn(h.Symbol, h.Venue)
	}
	return hits, nil
}
