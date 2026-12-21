package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Yahoo quoteSummary：财报日（calendarEvents）、一致预期（earningsTrend）、评级分布（recommendationTrend）、
// 目标价与财报币种（financialData），一次请求取完，events.upcoming 与 estimates.snapshot 共用这份缓存。
//
// 实测（2026-12-21）：
//   - 不带 crumb 返回 401 Invalid Crumb。先请求 fc.yahoo.com（404，但会种 .yahoo.com 的 cookie），
//     再取 query2 的 /v1/test/getcrumb，带上 cookie 和 crumb 后 200。UA 沿用插件现有的，换 UA 会 429。
//   - ETF（QQQ、SPY）返回 404 "No fundamentals data found"：这只本来就没有，不算失败。
//   - calendarEvents.earnings：earningsDate 是 Unix 秒的数组（两个元素时是预估区间），isEarningsDateEstimate 标预估。
//   - 中概股的预期按财报币种（BABA 为 CNY，financialData.financialCurrency），目标价是交易币种（USD）。
//   - 缺失的数值是 {}（没有 raw）。

const summaryModules = "calendarEvents,recommendationTrend,financialData,earningsTrend"

type yNum struct {
	Raw *float64 `json:"raw"`
}

func (n yNum) val() *float64 {
	if n.Raw == nil || math.IsNaN(*n.Raw) || math.IsInf(*n.Raw, 0) {
		return nil
	}
	v := *n.Raw
	return &v
}

type ySummaryResp struct {
	QuoteSummary struct {
		Result []ySummary `json:"result"`
		Error  *struct {
			Code        string `json:"code"`
			Description string `json:"description"`
		} `json:"error"`
	} `json:"quoteSummary"`
}

type ySummary struct {
	CalendarEvents *struct {
		Earnings struct {
			EarningsDate           []yNum `json:"earningsDate"`
			IsEarningsDateEstimate *bool  `json:"isEarningsDateEstimate"`
			EarningsAverage        yNum   `json:"earningsAverage"`
			RevenueAverage         yNum   `json:"revenueAverage"`
		} `json:"earnings"`
	} `json:"calendarEvents"`
	RecommendationTrend *struct {
		Trend []struct {
			Period     string `json:"period"`
			StrongBuy  yRaw   `json:"strongBuy"`
			Buy        yRaw   `json:"buy"`
			Hold       yRaw   `json:"hold"`
			Sell       yRaw   `json:"sell"`
			StrongSell yRaw   `json:"strongSell"`
		} `json:"trend"`
	} `json:"recommendationTrend"`
	FinancialData *struct {
		TargetMeanPrice   yNum   `json:"targetMeanPrice"`
		TargetHighPrice   yNum   `json:"targetHighPrice"`
		TargetLowPrice    yNum   `json:"targetLowPrice"`
		FinancialCurrency string `json:"financialCurrency"`
	} `json:"financialData"`
	EarningsTrend *struct {
		Trend []struct {
			Period           string `json:"period"`
			EndDate          string `json:"endDate"`
			EarningsEstimate struct {
				Avg yNum `json:"avg"`
			} `json:"earningsEstimate"`
			RevenueEstimate struct {
				Avg yNum `json:"avg"`
			} `json:"revenueEstimate"`
		} `json:"trend"`
	} `json:"earningsTrend"`
}

// yRaw 兼容评级人数写成数字或 {raw: n} 两种写法。
type yRaw struct{ v *float64 }

func (r *yRaw) UnmarshalJSON(b []byte) error {
	if string(bytes.TrimSpace(b)) == "null" {
		return nil // null 解到 float64 会得到 0，缺失不能当 0
	}
	var f float64
	if err := json.Unmarshal(b, &f); err == nil {
		r.v = &f
		return nil
	}
	var n yNum
	if err := json.Unmarshal(b, &n); err == nil {
		r.v = n.val()
	}
	return nil
}

// summaryData 是解析后的一份 quoteSummary（只留协议需要的）。
type summaryData struct {
	earnings  *earningsDate // nil：Yahoo 没给财报日
	estimates *estimateItem // nil：一项预期都没有
}

type earningsDate struct {
	Date, DateEnd string
	Estimated     *bool // nil：Yahoo 没说是不是预估
	Timing        string
}

type summaryEntry struct {
	at      time.Time // 最近一次成功（含确认“没有”）的时间
	ok      bool
	none    bool // Yahoo 404：这只没有基本面数据（ETF 等）
	data    summaryData
	failAt  time.Time // 最近一次失败；晚于 at 时表示“当前在失败”
	failMsg string
}

// ---- 协议结构 ----

type batchParams struct {
	Market  string   `json:"market"`
	Symbols []string `json:"symbols"`
}

type failedSymbol struct {
	Symbol string `json:"symbol"`
	Reason string `json:"reason"`
	At     string `json:"at"`
}

type eventItem struct {
	Symbol    string `json:"symbol"`
	Type      string `json:"type"`
	Date      string `json:"date"`
	DateEnd   string `json:"dateEnd,omitempty"`
	Estimated *bool  `json:"estimated"`
	Timing    string `json:"timing"`
	AsOf      string `json:"asOf"`
	Source    string `json:"source"`
}

type eventsResult struct {
	Items   []eventItem    `json:"items"`
	None    []string       `json:"none"`
	Pending []string       `json:"pending"`
	Failed  []failedSymbol `json:"failed"`
}

type ratings struct {
	StrongBuy  int `json:"strongBuy"`
	Buy        int `json:"buy"`
	Hold       int `json:"hold"`
	Sell       int `json:"sell"`
	StrongSell int `json:"strongSell"`
}

type estimateItem struct {
	Symbol          string   `json:"symbol"`
	Period          *string  `json:"period"`
	EpsEstimate     *float64 `json:"epsEstimate"`
	RevenueEstimate *float64 `json:"revenueEstimate"`
	Currency        *string  `json:"currency"`
	Ratings         *ratings `json:"ratings"`
	TargetMean      *float64 `json:"targetMean"`
	TargetHigh      *float64 `json:"targetHigh"`
	TargetLow       *float64 `json:"targetLow"`
	TargetCurrency  *string  `json:"targetCurrency"`
	AsOf            *string  `json:"asOf"`
	Source          *string  `json:"source"`
}

type estimatesResult struct {
	Items   []estimateItem `json:"items"`
	None    []string       `json:"none"`
	Pending []string       `json:"pending"`
	Failed  []failedSymbol `json:"failed"`
}

// ---- 解析 ----

// isCurrency：三位大写字母的币种代码（USD、CNY）。
func isCurrency(s string) bool {
	if len(s) != 3 {
		return false
	}
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

func parseSummary(body []byte) (summaryData, error) {
	var r ySummaryResp
	if err := json.Unmarshal(body, &r); err != nil {
		return summaryData{}, fmt.Errorf("Yahoo quoteSummary 返回不是合法 JSON")
	}
	if len(r.QuoteSummary.Result) == 0 {
		return summaryData{}, fmt.Errorf("Yahoo quoteSummary 没有返回数据")
	}
	y := r.QuoteSummary.Result[0]
	var out summaryData
	if ce := y.CalendarEvents; ce != nil {
		out.earnings = parseEarningsDate(ce.Earnings.EarningsDate, ce.Earnings.IsEarningsDateEstimate)
	}

	est := estimateItem{}
	have := false
	setNum := func(dst **float64, n yNum) {
		if v := n.val(); v != nil {
			*dst, have = v, true
		}
	}
	if et := y.EarningsTrend; et != nil {
		for _, t := range et.Trend {
			if t.Period != "0q" {
				continue
			}
			setNum(&est.EpsEstimate, t.EarningsEstimate.Avg)
			setNum(&est.RevenueEstimate, t.RevenueEstimate.Avg)
			if validDate(t.EndDate) && (est.EpsEstimate != nil || est.RevenueEstimate != nil) {
				p := t.EndDate
				est.Period = &p
			}
		}
	}
	if est.EpsEstimate == nil && est.RevenueEstimate == nil && y.CalendarEvents != nil {
		// earningsTrend 没有本季时退回 calendarEvents 里下一次财报的预期（不知道对应哪个财季，period 留空）。
		setNum(&est.EpsEstimate, y.CalendarEvents.Earnings.EarningsAverage)
		setNum(&est.RevenueEstimate, y.CalendarEvents.Earnings.RevenueAverage)
	}
	if rt := y.RecommendationTrend; rt != nil {
		for _, t := range rt.Trend {
			if t.Period != "0m" {
				continue
			}
			n := func(x yRaw) (int, bool) {
				if x.v == nil || *x.v < 0 || *x.v > 1e5 || *x.v != math.Trunc(*x.v) {
					return 0, false
				}
				return int(*x.v), true
			}
			var rr ratings
			var ok [5]bool
			rr.StrongBuy, ok[0] = n(t.StrongBuy)
			rr.Buy, ok[1] = n(t.Buy)
			rr.Hold, ok[2] = n(t.Hold)
			rr.Sell, ok[3] = n(t.Sell)
			rr.StrongSell, ok[4] = n(t.StrongSell)
			if ok == [5]bool{true, true, true, true, true} && rr.StrongBuy+rr.Buy+rr.Hold+rr.Sell+rr.StrongSell > 0 {
				est.Ratings, have = &rr, true
			}
		}
	}
	if fd := y.FinancialData; fd != nil {
		for _, x := range []struct {
			dst **float64
			n   yNum
		}{{&est.TargetMean, fd.TargetMeanPrice}, {&est.TargetHigh, fd.TargetHighPrice}, {&est.TargetLow, fd.TargetLowPrice}} {
			if v := x.n.val(); v != nil && *v > 0 {
				*x.dst, have = v, true
			}
		}
		if c := strings.ToUpper(strings.TrimSpace(fd.FinancialCurrency)); isCurrency(c) && (est.EpsEstimate != nil || est.RevenueEstimate != nil) {
			est.Currency = &c
		}
	}
	if est.TargetMean != nil || est.TargetHigh != nil || est.TargetLow != nil {
		usd := "USD" // 目标价是交易币种；本插件只覆盖美国上市的证券
		est.TargetCurrency = &usd
	}
	if have {
		out.estimates = &est
	}
	return out, nil
}

// parseEarningsDate：日期按美东当地日期；两个元素时第二个是预估区间的结束日。
// timing 由 Yahoo 给的时刻推断（美东 09:30 前为盘前 bmo，16:00 及以后为盘后 amc，其余或 00:00 整、区间时留空）。
func parseEarningsDate(dates []yNum, estimate *bool) *earningsDate {
	var ts []int64
	for _, d := range dates {
		if v := d.val(); v != nil && *v > 0 && *v < 4e9 {
			ts = append(ts, int64(*v))
		}
	}
	if len(ts) == 0 {
		return nil
	}
	start := time.Unix(ts[0], 0).In(nyLoc)
	// estimated：Yahoo 给了 isEarningsDateEstimate 就照它写 true / false；给的是区间一律 true；
	// 都没有时写 null（协议：不知道，宿主按“日期待确认”处理，不当作已确认）。
	ed := &earningsDate{Date: start.Format(time.DateOnly)}
	if estimate != nil {
		v := *estimate
		ed.Estimated = &v
	}
	if len(ts) > 1 {
		end := time.Unix(ts[len(ts)-1], 0).In(nyLoc).Format(time.DateOnly)
		if end > ed.Date {
			ed.DateEnd = end
			t := true
			ed.Estimated = &t
		}
	}
	if ed.DateEnd == "" {
		mins := start.Hour()*60 + start.Minute()
		switch {
		case mins == 0:
		case mins < 9*60+30:
			ed.Timing = "bmo"
		case mins >= 16*60:
			ed.Timing = "amc"
		}
	}
	return ed
}

// ---- crumb 与抓取 ----

const crumbTTL = 6 * time.Hour

// yahooCrumb 返回内存里的 crumb；没有、过期或 force 时重新种 cookie 再取。crumb 与 cookie 只放内存，不打印。
func (s *service) yahooCrumb(ctx context.Context, force bool) (string, error) {
	r := &s.research
	r.authMu.Lock()
	defer r.authMu.Unlock()
	now := s.f.now()
	if !force && r.crumb != "" && now.Sub(r.crumbAt) < crumbTTL {
		return r.crumb, nil
	}
	r.crumb = ""
	// fc.yahoo.com 回 404 是正常的，只为种 cookie。网络错误才算失败。
	if st, _, err := s.f.fetchRaw(ctx, r.jar, s.yFC, s.yFC.base+"/", patientWait); err != nil {
		return "", fmt.Errorf("取 Yahoo cookie 失败：%w", err)
	} else if st >= 500 || st == http.StatusForbidden || st == http.StatusTooManyRequests {
		s.f.fail(s.yFC, st)
		return "", fmt.Errorf("取 Yahoo cookie 失败（HTTP %d）", st)
	}
	s.f.ok(s.yFC)
	st, body, err := s.f.fetchRaw(ctx, r.jar, s.ySum, s.ySum.base+"/v1/test/getcrumb", patientWait)
	if err != nil {
		return "", fmt.Errorf("取 Yahoo crumb 失败：%w", err)
	}
	crumb := strings.TrimSpace(string(body))
	if st != http.StatusOK || crumb == "" || len(crumb) > 64 || strings.ContainsAny(crumb, " \t\r\n<>{}\"") {
		s.f.fail(s.ySum, st)
		return "", fmt.Errorf("取 Yahoo crumb 失败（HTTP %d）", st)
	}
	r.crumb, r.crumbAt = crumb, now
	return crumb, nil
}

func (s *service) dropCrumb() {
	s.research.authMu.Lock()
	s.research.crumb = ""
	s.research.authMu.Unlock()
}

var errNoFundamentals = errors.New("Yahoo 没有这只的基本面数据")

// fetchSummary 取一只的 quoteSummary。crumb 失效（401）时重取一次 crumb 再试，仍失效就熔断 10 分钟。
func (s *service) fetchSummary(ctx context.Context, sym string) (summaryData, error) {
	for attempt := 0; attempt < 2; attempt++ {
		crumb, err := s.yahooCrumb(ctx, attempt > 0)
		if err != nil {
			return summaryData{}, err
		}
		q := url.Values{}
		q.Set("modules", summaryModules)
		q.Set("crumb", crumb)
		u := s.ySum.base + "/v10/finance/quoteSummary/" + url.PathEscape(yahooSymbol(sym)) + "?" + q.Encode()
		st, body, err := s.f.fetchRaw(ctx, s.research.jar, s.ySum, u, patientWait)
		if err != nil {
			return summaryData{}, err
		}
		switch {
		case st == http.StatusOK:
			d, err := parseSummary(body)
			if err != nil {
				s.f.markBad(s.ySum)
				return summaryData{}, err
			}
			s.f.ok(s.ySum)
			return d, nil
		case st == http.StatusNotFound && bytes.Contains(body, []byte("No fundamentals data")):
			s.f.ok(s.ySum)
			return summaryData{}, errNoFundamentals
		case st == http.StatusUnauthorized:
			s.dropCrumb()
			if attempt == 0 {
				continue
			}
			s.f.trip(s.ySum, "crumb 重取后仍然失效（HTTP 401）")
			return summaryData{}, fmt.Errorf("Yahoo crumb 失效（重取后仍是 HTTP 401）")
		default:
			s.f.fail(s.ySum, st)
			return summaryData{}, &upstreamError{host: s.ySum.host, status: st}
		}
	}
	return summaryData{}, fmt.Errorf("Yahoo crumb 失效")
}

// ---- 后台队列 ----

// enqueue 把一只排进后台队列；队列已满返回 false。
func (s *service) enqueue(sym string) bool {
	r := &s.research
	r.mu.Lock()
	if r.queued[sym] {
		r.mu.Unlock()
		return true
	}
	if len(r.queue) >= summaryQueueMax {
		r.mu.Unlock()
		return false
	}
	r.queue = append(r.queue, sym)
	r.queued[sym] = true
	start := !r.started && !r.manual
	if start {
		r.started = true
	}
	r.mu.Unlock()
	if start {
		go s.summaryWorker()
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return true
}

func (s *service) popQueue() (string, bool) {
	r := &s.research
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.queue) == 0 {
		return "", false
	}
	sym := r.queue[0]
	r.queue = r.queue[1:]
	return sym, true
}

func (s *service) finishQueued(sym string) {
	r := &s.research
	r.mu.Lock()
	delete(r.queued, sym)
	r.mu.Unlock()
}

// summaryWorker 一只一只取，两只之间隔 pace；熔断期间等到冷却结束再继续（期间请求会答 failed）。
func (s *service) summaryWorker() {
	for {
		sym, ok := s.popQueue()
		if !ok {
			<-s.research.wake
			continue
		}
		if _, cooling := s.ySum.cooling(s.f.now()); cooling {
			s.finishQueued(sym) // 熔断中不取：清出队列，这期间的请求答 failed，冷却后再排
			continue
		}
		s.processSummary(context.Background(), sym)
		time.Sleep(s.research.pace)
	}
}

// drainSummary 是测试用：同步处理完队列里的每一只。
func (s *service) drainSummary(ctx context.Context) {
	for {
		sym, ok := s.popQueue()
		if !ok {
			return
		}
		if _, cooling := s.ySum.cooling(s.f.now()); cooling {
			s.finishQueued(sym)
			continue
		}
		s.processSummary(ctx, sym)
	}
}

// processSummary 取一只并写缓存。它跑在后台协程里，解析的是上游返回：任何 panic 都在这里接住，
// 这只记成失败、清出队列，不能把整个插件进程（连同报价）带走。
func (s *service) processSummary(ctx context.Context, sym string) {
	defer func() {
		if v := recover(); v != nil {
			s.p.Logf("Yahoo quoteSummary %s 处理时 panic：%s", sym, truncate(fmt.Sprint(v), 200))
			s.recordSummary(sym, summaryData{}, errInternal)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, backgroundTimeout)
	defer cancel()
	fetch := s.research.summaryFetch
	if fetch == nil {
		fetch = s.fetchSummary
	}
	d, err := fetch(ctx, sym)
	s.recordSummary(sym, d, err)
	if err != nil && !errors.Is(err, errNoFundamentals) {
		s.p.Logf("Yahoo quoteSummary %s 失败：%s", sym, failReason(err))
	}
}

// errInternal 是后台协程 panic 后记下的失败原因。
var errInternal = errors.New("插件内部错误")

// recordSummary 把一次取数结果写进缓存，并把这只清出队列。
func (s *service) recordSummary(sym string, d summaryData, err error) {
	now := s.f.now()
	r := &s.research
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.summary[sym]
	if e == nil {
		if len(r.summary) >= researchCacheMax {
			evictOldestSummary(r.summary)
		}
		e = &summaryEntry{}
		r.summary[sym] = e
	}
	switch {
	case err == nil:
		e.at, e.ok, e.none, e.data = now, true, false, d
	case errors.Is(err, errNoFundamentals):
		e.at, e.ok, e.none, e.data = now, true, true, summaryData{}
	default:
		e.failAt, e.failMsg = now, failReason(err)
	}
	delete(r.queued, sym)
}

// evictOldestSummary 缓存满时只淘汰最久没更新的一只（不整张清空，免得全部重新排队）。
func evictOldestSummary(m map[string]*summaryEntry) {
	var oldest string
	var at time.Time
	for sym, e := range m {
		t := e.at
		if e.failAt.After(t) {
			t = e.failAt
		}
		if oldest == "" || t.Before(at) {
			oldest, at = sym, t
		}
	}
	delete(m, oldest)
}

// failReason 把错误写成给主人看的一句话（只到主机名，不带地址、crumb 或 cookie）。
func failReason(err error) string {
	var ue *upstreamError
	if errors.As(err, &ue) && ue.status != 0 {
		switch ue.status {
		case http.StatusTooManyRequests:
			return ue.host + " 限流（HTTP 429）"
		case http.StatusForbidden:
			return ue.host + " 拒绝访问（HTTP 403）"
		}
		return fmt.Sprintf("%s 返回 HTTP %d", ue.host, ue.status)
	}
	return truncate(err.Error(), 200)
}

// ---- 方法 ----

// summaryState 是一只代码此刻落在四个列表的哪一个。
type summaryState int

const (
	stateItem summaryState = iota
	stateNone
	statePending
	stateFailed
)

// classify 只读缓存、必要时排队，不打上游。
func (s *service) classify(sym string, now time.Time) (summaryState, *summaryEntry, failedSymbol) {
	if _, isIndex := indexOf(sym); isIndex {
		return stateNone, nil, failedSymbol{}
	}
	r := &s.research
	r.mu.Lock()
	var snap *summaryEntry
	if e := r.summary[sym]; e != nil {
		c := *e
		snap = &c
	}
	r.mu.Unlock()
	if snap != nil && snap.ok && now.Sub(snap.at) < summaryTTL && !snap.failAt.After(snap.at) {
		if snap.none {
			return stateNone, nil, failedSymbol{}
		}
		return stateItem, snap, failedSymbol{}
	}
	if snap != nil && snap.failAt.After(snap.at) && now.Sub(snap.failAt) < summaryFailHold {
		return stateFailed, nil, failedSymbol{Reason: snap.failMsg, At: snap.failAt.UTC().Format(time.RFC3339)}
	}
	if until, cooling := s.ySum.cooling(now); cooling {
		reason := fmt.Sprintf("%s 熔断中，到 %s", s.ySum.host, until.UTC().Format("15:04 UTC"))
		at := now
		if snap != nil && !snap.failAt.IsZero() {
			reason += "；上次失败：" + snap.failMsg
			at = snap.failAt
		}
		return stateFailed, nil, failedSymbol{Reason: reason, At: at.UTC().Format(time.RFC3339)}
	}
	if snap != nil && snap.ok && now.Sub(snap.at) < summaryTTL {
		// 失败已过保留期、缓存还没过期：先答缓存，同时排队重取。
		s.enqueue(sym)
		if snap.none {
			return stateNone, nil, failedSymbol{}
		}
		return stateItem, snap, failedSymbol{}
	}
	if !s.enqueue(sym) {
		return stateFailed, nil, failedSymbol{Reason: "插件后台队列已满，稍后再试", At: now.UTC().Format(time.RFC3339)}
	}
	return statePending, nil, failedSymbol{}
}

// parseBatch 校验批量参数，返回去重后的统一写法，以及每只对应的宿主原写法（可能不止一种，如 aapl 与 AAPL，
// 每种写法都要回报，否则宿主会把没回报的那种记成“插件没有回报这只”）。
func parseBatch(req batchParams) ([]string, map[string][]string, error) {
	if err := checkMarket(req.Market); err != nil {
		return nil, nil, err
	}
	if len(req.Symbols) == 0 || len(req.Symbols) > maxBatch {
		return nil, nil, invalid(fmt.Sprintf("symbols 须为 1–%d 只", maxBatch))
	}
	orig := map[string][]string{}
	var syms []string
	for _, raw := range req.Symbols {
		sym := normalizeSymbol(raw)
		if sym == "" {
			return nil, nil, invalid(fmt.Sprintf("代码 %q 不合法", truncate(raw, 40)))
		}
		if _, seen := orig[sym]; !seen {
			syms = append(syms, sym)
		}
		if !slices.Contains(orig[sym], raw) {
			orig[sym] = append(orig[sym], raw)
		}
	}
	return syms, orig, nil
}

// eventsUpcoming：每个请求代码恰好落在 items、none、pending、failed 之一。只回今天（美东）及以后的财报。
func (s *service) eventsUpcoming(_ context.Context, req batchParams) (eventsResult, error) {
	syms, orig, err := parseBatch(req)
	if err != nil {
		return eventsResult{}, err
	}
	now := s.f.now()
	today := nyDate(now)
	res := eventsResult{Items: []eventItem{}, None: []string{}, Pending: []string{}, Failed: []failedSymbol{}}
	for _, sym := range syms {
		st, e, f := s.classify(sym, now)
		for _, raw := range orig[sym] {
			switch st {
			case stateItem:
				ed := e.data.earnings
				if ed == nil || (ed.Date < today && (ed.DateEnd == "" || ed.DateEnd < today)) {
					res.None = append(res.None, raw)
					continue
				}
				res.Items = append(res.Items, eventItem{Symbol: raw, Type: "earnings", Date: ed.Date, DateEnd: ed.DateEnd,
					Estimated: ed.Estimated, Timing: ed.Timing, AsOf: e.at.UTC().Format(time.RFC3339), Source: srcYahoo})
			case stateNone:
				res.None = append(res.None, raw)
			case statePending:
				res.Pending = append(res.Pending, raw)
			case stateFailed:
				f.Symbol = raw
				res.Failed = append(res.Failed, f)
			}
		}
	}
	return res, nil
}

func (s *service) estimatesSnapshot(_ context.Context, req batchParams) (estimatesResult, error) {
	syms, orig, err := parseBatch(req)
	if err != nil {
		return estimatesResult{}, err
	}
	now := s.f.now()
	res := estimatesResult{Items: []estimateItem{}, None: []string{}, Pending: []string{}, Failed: []failedSymbol{}}
	for _, sym := range syms {
		st, e, f := s.classify(sym, now)
		for _, raw := range orig[sym] {
			switch st {
			case stateItem:
				if e.data.estimates == nil {
					res.None = append(res.None, raw)
					continue
				}
				it := *e.data.estimates
				it.Symbol = raw
				asOf, src := e.at.UTC().Format(time.RFC3339), srcYahoo
				it.AsOf, it.Source = &asOf, &src
				res.Items = append(res.Items, it)
			case stateNone:
				res.None = append(res.None, raw)
			case statePending:
				res.Pending = append(res.Pending, raw)
			case stateFailed:
				f.Symbol = raw
				res.Failed = append(res.Failed, f)
			}
		}
	}
	return res, nil
}
