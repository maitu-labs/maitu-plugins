package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
)

// 日 K：Yahoo（带拆股分红事件，可自己复权）→ 腾讯（不复权）→ 东财 push2his（不复权，熔断）。
// 分钟 K：Yahoo → 东财 push2his。日期一律是美东当地日期，分钟 K 时间是该根开始时刻的 Unix 毫秒。

const (
	maxDailyBars    = 20000
	maxIntradayBars = 50000
	maxCalendarDays = 1200
)

type dailyBar struct {
	Date   string  `json:"date"`
	O      float64 `json:"o"`
	H      float64 `json:"h"`
	L      float64 `json:"l"`
	C      float64 `json:"c"`
	V      float64 `json:"v"`
	Amount float64 `json:"amount,omitempty"`
}

type intradayBar struct {
	T      int64   `json:"t"`
	O      float64 `json:"o"`
	H      float64 `json:"h"`
	L      float64 `json:"l"`
	C      float64 `json:"c"`
	V      float64 `json:"v"`
	Amount float64 `json:"amount,omitempty"`
}

type dailyParams struct {
	Market string `json:"market"`
	Symbol string `json:"symbol"`
	From   string `json:"from"`
	To     string `json:"to"`
	Adjust string `json:"adjust"`
}

type dailyResult struct {
	Bars []dailyBar `json:"bars"`
}

func (s *service) daily(ctx context.Context, req dailyParams) (dailyResult, error) {
	if err := checkMarket(req.Market); err != nil {
		return dailyResult{}, err
	}
	sym := normalizeSymbol(req.Symbol)
	if sym == "" || !validDate(req.From) || !validDate(req.To) || req.From > req.To {
		return dailyResult{}, invalid("日线请求参数不合法")
	}
	adjust := req.Adjust
	switch adjust {
	case "", "none":
		adjust = "none"
	case "forward":
	case "backward":
		return dailyResult{}, mtplugin.NewError(mtplugin.CodeUnsupported, "美股日线暂不支持后复权，请用不复权或前复权", nil)
	default:
		return dailyResult{}, invalid("adjust 只能是 none、forward、backward")
	}
	ctx = patient(ctx)
	bars, err := s.yahooDaily(ctx, sym, req.From, req.To, adjust)
	if err != nil && adjust == "none" {
		s.p.Logf("Yahoo 日线失败，改用腾讯：%v", err)
		var e2 error
		if bars, e2 = s.tencentDaily(ctx, sym, req.From, req.To); e2 != nil || len(bars) == 0 {
			s.p.Logf("腾讯日线失败，改用东财：%v", e2)
			var e3 error
			if bars, e3 = s.emDaily(ctx, sym, req.From, req.To); e3 != nil {
				return dailyResult{}, barsError("美股日线", err, backupErr{"腾讯", e2}, backupErr{"东财", e3})
			}
		}
	} else if err != nil {
		return dailyResult{}, asRPCError("美股前复权日线（只有 Yahoo 提供）", err)
	}
	return dailyResult{Bars: cleanDaily(bars)}, nil
}

// cleanDaily 去掉不合法的、按日期排序并去重（同一天保留后来的那根），条数不超过上限（保留最近的）。
func cleanDaily(in []dailyBar) []dailyBar {
	by := map[string]dailyBar{}
	for _, b := range in {
		if !(b.O > 0 && b.H > 0 && b.L > 0 && b.C > 0) || b.V < 0 || b.Amount < 0 {
			continue
		}
		b.H = max(b.H, b.O, b.C)
		b.L = min(b.L, b.O, b.C)
		by[b.Date] = b
	}
	out := make([]dailyBar, 0, len(by))
	for _, b := range by {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	if len(out) > maxDailyBars {
		out = out[len(out)-maxDailyBars:]
	}
	return out
}

// yahooDaily 取日线。Yahoo 的开高低收与量已按拆股调整：不复权时按“该日之后的拆股”乘回去，
// 所以请求一直取到今天（拆股可能发生在 to 之后）。前复权用 adjclose / close 缩放开高低收。
func (s *service) yahooDaily(ctx context.Context, sym, from, to, adjust string) ([]dailyBar, error) {
	start, err := nyMidnight(from)
	if err != nil {
		return nil, err
	}
	end := s.f.now().Add(24 * time.Hour)
	r, err := s.yahooChart(ctx, yahooChartPath(sym, "1d", start, end, true))
	if err != nil {
		return nil, err
	}
	splits := r.splits()
	s.rememberEvents(sym, from, splits, r.dividends())
	out := []dailyBar{}
	for _, b := range r.bars() {
		date := nyDate(time.Unix(b.T, 0))
		if date < from || date > to {
			continue
		}
		bar := dailyBar{Date: date, O: b.O, H: b.H, L: b.L, C: b.C, V: b.V}
		switch adjust {
		case "none":
			f := 1.0
			for _, sp := range splits {
				if nyDate(time.Unix(sp.T, 0)) > date {
					f *= sp.Ratio
				}
			}
			bar.O, bar.H, bar.L, bar.C, bar.V = b.O*f, b.H*f, b.L*f, b.C*f, b.V/f
		case "forward":
			if b.AC > 0 && b.C > 0 {
				k := b.AC / b.C
				bar.O, bar.H, bar.L, bar.C = b.O*k, b.H*k, b.L*k, b.AC
			}
		}
		out = append(out, bar)
	}
	return out, nil
}

type backupErr struct {
	name string
	err  error
}

// barsError 是 K 线几个源都没取到时的错误。Yahoo 只是额度用完时报普通错误（几秒后就有，见 errLimited），
// 备用源真的出错也写进说明；其余情况报“上游不可用”，不带上 Yahoo 的错误类型——
// 按 429 报成限流的话，宿主会把整个插件冷却几分钟，连报价一起停。
func barsError(what string, yahoo error, backups ...backupErr) error {
	var all, failed []string
	for _, b := range backups {
		if b.err == nil {
			continue
		}
		msg := b.name + "：" + b.err.Error()
		all = append(all, msg)
		if !errors.Is(b.err, errSkipped) {
			failed = append(failed, msg)
		}
	}
	if errors.Is(yahoo, errLimited) {
		msg := what + "：短时间内请求太多，正在等 Yahoo 的额度，几秒后再试"
		if len(failed) > 0 {
			msg += "（备用源也没取到，" + strings.Join(failed, "；") + "）"
		}
		return mtplugin.NewError(mtplugin.CodeServerError, msg, map[string]int{"retryAfterSec": 3})
	}
	return asRPCError(what, fmt.Errorf("Yahoo：%v；%s", yahoo, strings.Join(all, "；")))
}

type intradayParams struct {
	Market string `json:"market"`
	Symbol string `json:"symbol"`
	Period string `json:"period"`
	From   int64  `json:"from"`
	To     int64  `json:"to"`
}

type intradayResult struct {
	Bars []intradayBar `json:"bars"`
}

var periodMinutes = map[string]int{"1m": 1, "5m": 5, "15m": 15, "30m": 30, "60m": 60}

// yahooIntradayWindow 是 Yahoo 各周期能回看的天数和单次跨度上限。
func yahooIntradayWindow(period string) (lookback, span time.Duration) {
	day := 24 * time.Hour
	switch period {
	case "1m":
		return 29 * day, 7 * day
	case "60m":
		return 729 * day, 729 * day
	}
	return 59 * day, 59 * day
}

func (s *service) intraday(ctx context.Context, req intradayParams) (intradayResult, error) {
	if err := checkMarket(req.Market); err != nil {
		return intradayResult{}, err
	}
	sym := normalizeSymbol(req.Symbol)
	mins, ok := periodMinutes[req.Period]
	if sym == "" || !ok || req.From <= 0 || req.To < req.From {
		return intradayResult{}, invalid("分钟 K 请求参数不合法")
	}
	from, to := time.UnixMilli(req.From), time.UnixMilli(req.To)
	now := s.f.now()
	lookback, span := yahooIntradayWindow(req.Period)
	if earliest := now.Add(-lookback); from.Before(earliest) {
		from = earliest
	}
	if to.Sub(from) > span {
		from = to.Add(-span) // 跨度超过上限时保留最近的一段
	}
	res := intradayResult{Bars: []intradayBar{}}
	if !to.After(from) {
		return res, nil
	}
	ctx, cancel := context.WithTimeout(ctx, intradayWait)
	defer cancel()
	var bars []intradayBar
	if req.Period == "1m" && sessionAt(now) == sessRegular && nyDate(from) == nyDate(now) && nyDate(to) == nyDate(now) {
		var err error
		bars, err = s.liveMinutes(ctx, sym, from, to)
		if err != nil {
			return intradayResult{}, err
		}
	} else if cached, hit := s.sessionMinutes(ctx, sym, req.Period, from, to); hit {
		bars = cached
	} else {
		var err error
		if bars, err = s.yahooIntraday(ctx, sym, req.Period, from, to); err != nil {
			s.p.Logf("Yahoo 分钟线失败，改用东财：%v", err)
			var e2 error
			if bars, e2 = s.emIntraday(ctx, sym, mins, from, to); e2 != nil {
				return intradayResult{}, barsError("美股分钟线", err, backupErr{"东财", e2})
			}
		}
	}
	by := map[int64]intradayBar{}
	for _, b := range bars {
		if b.T < req.From || b.T > req.To || !(b.O > 0 && b.H > 0 && b.L > 0 && b.C > 0) || b.V < 0 {
			continue
		}
		b.H = max(b.H, b.O, b.C)
		b.L = min(b.L, b.O, b.C)
		by[b.T] = b
	}
	for _, b := range by {
		res.Bars = append(res.Bars, b)
	}
	sort.Slice(res.Bars, func(i, j int) bool { return res.Bars[i].T < res.Bars[j].T })
	if len(res.Bars) > maxIntradayBars {
		res.Bars = res.Bars[len(res.Bars)-maxIntradayBars:]
	}
	return res, nil
}

func (s *service) yahooIntraday(ctx context.Context, sym, period string, from, to time.Time) ([]intradayBar, error) {
	r, err := s.yahooChart(ctx, yahooChartPath(sym, period, from, to.Add(time.Minute), false))
	if err != nil {
		return nil, err
	}
	return regularBars(r.bars()), nil
}

// sessionMinutes 用报价那次请求带回的当天 1 分钟线回答“当天分时”：看盘页的报价和分时几乎同时来，合起来只打一次 Yahoo。
// 只在请求的是最近一场时合用，更早的日子直接按区间取。最近一场就是美东今天时，没有报价也由这里先取；
// 盘前、周末、节假日则只用刚取过或正在取的报价，不为分时另取——单看分时在任何时候都只打一次。
// 取不到、日期对不上时 ok 为 false，照旧单独请求。
func (s *service) sessionMinutes(ctx context.Context, sym, period string, from, to time.Time) ([]intradayBar, bool) {
	now := s.f.now()
	latest := latestSessionDate(now)
	if period != "1m" || nyDate(from) != latest || nyDate(to) != latest {
		return nil, false
	}
	if latest != nyDate(now) && !s.yahooQuoteInHand(sym, yahooQuoteTTL) {
		return nil, false
	}
	_, src, err := s.yahooQuote(ctx, sym, yahooQuoteTTL)
	if err != nil || len(src) == 0 || nyDate(time.Unix(src[0].T, 0)) != nyDate(from) {
		return nil, false
	}
	return regularBars(src), true
}

// regularBars 把 Yahoo 的分钟线换成协议格式：去掉盘中的实时点，收盘竞价并进最后一根。
func regularBars(src []ohlcv) []intradayBar {
	out := make([]intradayBar, 0, len(src))
	for _, b := range src {
		// 盘中 Yahoo 会在最后追加一个“实时点”，时间戳是最新成交时刻（不在整分钟上），和当前这根重复，去掉。
		// 各周期的正常 K 线都从 09:30 起算，开始时刻都在整分钟上。
		if b.T%60 != 0 {
			continue
		}
		out = append(out, intradayBar{T: b.T * 1000, O: b.O, H: b.H, L: b.L, C: b.C, V: b.V})
	}
	return mergeClosingPrint(out)
}

// mergeClosingPrint 处理收盘后 Yahoo 在常规时段结束时刻（16:00，提前收盘日 13:00）另给的一根“收盘竞价”K 线
// （成交量为 0，价格是官方收盘价）：把它并进当天前一根，使根数与常规时段一致（1 分钟线 390 根），
// 最后一根的收盘价等于官方收盘价。2026-12-17 收盘后实测：AAPL 15:59 那根收 328.70，16:00 那根 328.73（官方收盘价）。
// 收盘时刻及以后、当天又没有前一根可并的，丢掉（不属于常规时段）。
func mergeClosingPrint(bars []intradayBar) []intradayBar {
	out := bars[:0]
	for _, b := range bars {
		t := time.UnixMilli(b.T).In(nyLoc)
		day := nyseDay(time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC))
		closeH, closeM := 16, 0
		if day.EarlyClose != "" {
			closeH = 13
		}
		closeAt := time.Date(t.Year(), t.Month(), t.Day(), closeH, closeM, 0, 0, nyLoc)
		if t.Before(closeAt) {
			out = append(out, b)
			continue
		}
		if n := len(out); n > 0 && time.UnixMilli(out[n-1].T).In(nyLoc).Format(time.DateOnly) == t.Format(time.DateOnly) {
			prev := &out[n-1]
			prev.C = b.C
			prev.H = max(prev.H, b.H)
			prev.L = min(prev.L, b.L)
			prev.V += b.V
		}
	}
	return out
}

// 宿主补一只的日线时，紧接着用同一个起始日问公司行动；日线那次请求已经带了拆股和分红，短时间内直接用，少打一次 Yahoo。
const yahooEventsTTL = time.Minute

type yahooEventsEntry struct {
	at     time.Time
	from   string // 覆盖的起始日（美东日期）
	splits []splitEvent
	divs   []divEvent
}

func (s *service) rememberEvents(sym, from string, splits []splitEvent, divs []divEvent) {
	s.yahooMu.Lock()
	defer s.yahooMu.Unlock()
	if len(s.yahooEvents) > 200 {
		clear(s.yahooEvents)
	}
	s.yahooEvents[sym] = yahooEventsEntry{at: s.f.now(), from: from, splits: splits, divs: divs}
}

// recentEvents 返回刚刚随日线取到、覆盖 from 的拆股与分红。
func (s *service) recentEvents(sym, from string) ([]splitEvent, []divEvent, bool) {
	s.yahooMu.Lock()
	defer s.yahooMu.Unlock()
	e, ok := s.yahooEvents[sym]
	if !ok || e.from > from || s.f.now().Sub(e.at) >= yahooEventsTTL {
		return nil, nil, false
	}
	return e.splits, e.divs, true
}

type actionsParams struct {
	Market string `json:"market"`
	Symbol string `json:"symbol"`
	From   string `json:"from"`
}

type action struct {
	ExDate  string  `json:"exDate"`
	Split   float64 `json:"split,omitempty"`
	CashDiv float64 `json:"cashDiv,omitempty"`
}

type actionsResult struct {
	Items []action `json:"items"`
}

// actions：Yahoo 月线带全部拆股、分红事件（用月线是为了少传数据，事件日期仍是真实除权日）。
func (s *service) actions(ctx context.Context, req actionsParams) (actionsResult, error) {
	if err := checkMarket(req.Market); err != nil {
		return actionsResult{}, err
	}
	sym := normalizeSymbol(req.Symbol)
	if sym == "" || !validDate(req.From) {
		return actionsResult{}, invalid("公司行动请求参数不合法")
	}
	res := actionsResult{Items: []action{}}
	if _, isIndex := indexOf(sym); isIndex {
		return res, nil
	}
	splits, divs, ok := s.recentEvents(sym, req.From)
	if !ok {
		start, _ := nyMidnight(req.From)
		r, err := s.yahooChart(patient(ctx), yahooChartPath(sym, "1mo", start, s.f.now().Add(24*time.Hour), true))
		if err != nil {
			return actionsResult{}, asRPCError("美股公司行动", err)
		}
		splits, divs = r.splits(), r.dividends()
	}
	for _, sp := range splits {
		if d := nyDate(time.Unix(sp.T, 0)); d >= req.From {
			res.Items = append(res.Items, action{ExDate: d, Split: sp.Ratio})
		}
	}
	for _, dv := range divs {
		if d := nyDate(time.Unix(dv.T, 0)); d >= req.From {
			res.Items = append(res.Items, action{ExDate: d, CashDiv: dv.Amount})
		}
	}
	sort.SliceStable(res.Items, func(i, j int) bool { return res.Items[i].ExDate < res.Items[j].ExDate })
	if len(res.Items) > 2000 {
		res.Items = res.Items[len(res.Items)-2000:]
	}
	return res, nil
}

type fundamentalsParams struct {
	Market  string   `json:"market"`
	Symbols []string `json:"symbols"`
}

type fundamental struct {
	Symbol        string   `json:"symbol"`
	MarketCap     *float64 `json:"marketCap"`
	PeTTM         *float64 `json:"peTtm"`
	PB            *float64 `json:"pb"`
	DividendYield *float64 `json:"dividendYield"`
	AsOf          string   `json:"asOf,omitempty"`
}

type fundamentalsResult struct {
	Items []fundamental `json:"items"`
}

// fundamentals：腾讯批量报价里的总市值、市盈率、市净率、股息率（%，腾讯口径）。
func (s *service) fundamentals(ctx context.Context, req fundamentalsParams) (fundamentalsResult, error) {
	if err := checkMarket(req.Market); err != nil {
		return fundamentalsResult{}, err
	}
	if len(req.Symbols) == 0 || len(req.Symbols) > maxBatch {
		return fundamentalsResult{}, invalid(fmt.Sprintf("symbols 须为 1–%d 只", maxBatch))
	}
	orig := map[string]string{}
	var syms []string
	for _, raw := range req.Symbols {
		sym := normalizeSymbol(raw)
		if sym == "" {
			return fundamentalsResult{}, invalid(fmt.Sprintf("代码 %q 不合法", truncate(raw, 40)))
		}
		if _, dup := orig[sym]; !dup {
			orig[sym] = raw
			syms = append(syms, sym)
		}
	}
	qs, err := s.tencentQuotes(ctx, syms)
	if err != nil && len(qs) == 0 {
		return fundamentalsResult{}, asRPCError("美股估值", err)
	}
	res := fundamentalsResult{Items: []fundamental{}}
	for _, sym := range syms {
		q, ok := qs[sym]
		if !ok {
			continue
		}
		res.Items = append(res.Items, fundamental{
			Symbol: orig[sym], MarketCap: q.MarketCap, PeTTM: q.PE, PB: q.PB, DividendYield: q.DivY, AsOf: q.Date,
		})
	}
	return res, nil
}

type calendarParams struct {
	Market string `json:"market"`
	From   string `json:"from"`
	To     string `json:"to"`
}

type calendarResult struct {
	Days []calDay `json:"days"`
}

func calendar(req calendarParams) (calendarResult, error) {
	if err := checkMarket(req.Market); err != nil {
		return calendarResult{}, err
	}
	from, err1 := time.Parse(time.DateOnly, req.From)
	to, err2 := time.Parse(time.DateOnly, req.To)
	if err1 != nil || err2 != nil || to.Before(from) {
		return calendarResult{}, invalid("日历区间不合法")
	}
	if to.Sub(from) >= maxCalendarDays*24*time.Hour {
		return calendarResult{}, invalid(fmt.Sprintf("日历区间不能超过 %d 天", maxCalendarDays))
	}
	res := calendarResult{Days: []calDay{}}
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		res.Days = append(res.Days, nyseDay(d))
	}
	return res, nil
}

func validDate(s string) bool {
	_, err := time.Parse(time.DateOnly, s)
	return err == nil
}
