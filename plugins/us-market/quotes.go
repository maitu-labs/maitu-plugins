package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// 报价主备路由（方案 8.4，按 2026-12-17 盘中实测定）：
//   - 批量（自选、指数）：腾讯 → 东财 push2delay → Yahoo（逐只，最多 maxYahooFill 只）；
//   - 单只（看盘页当前那一只）：Yahoo → 东财 → 腾讯。
//
// 防止“悄悄变成延迟”：常规时段内每 5 分钟用 QQQ、TSLA 做一次三方比对（Yahoo 当天 1 分钟线做价格对齐，
// 腾讯、Yahoo 再看成交时间戳；东财的时间戳是服务器时间，只能靠价格，行情太平时判断不了就不改计数）。某个源连续 3 次落后另外两家超过 1 分钟，
// 就标记为“延迟”并降到最后；连续 3 次正常后恢复。被标记的源给出的报价 delayed=true，delaySec 为估计的落后秒数。

const (
	srcYahoo     = "yahoo"
	srcTencent   = "tencent"
	srcEastmoney = "eastmoney"

	maxYahooFill  = 5
	behindSec     = 60 // 落后另外两家超过这么多秒算一次“落后”
	behindStreak  = 3
	recoverStreak = 3
	maxAlignLag   = 20  // 价格对齐最多回看的分钟数
	minNearBp     = 5.0 // 判定落后时，0–1 分钟对齐误差的下限（基点）
	maxBestBp     = 4.0 // 判定落后时，最优对齐误差的上限（基点）
	minRangeBp    = 8.0 // 最近 20 分钟波动不到这么多基点时，价格对齐下不了结论
)

// refSymbols 是三方比对用的参考标的：QQQ 代表大盘，TSLA 波动大，行情平淡时也更容易对齐出结论。
var refSymbols = []string{"QQQ", "TSLA"}

var sourceLabel = map[string]string{srcYahoo: "Yahoo", srcTencent: "腾讯", srcEastmoney: "东财"}

type quote struct {
	Symbol    string  `json:"symbol"`
	Price     float64 `json:"price"`
	PrevClose float64 `json:"prevClose,omitempty"`
	Open      float64 `json:"open,omitempty"`
	High      float64 `json:"high,omitempty"`
	Low       float64 `json:"low,omitempty"`
	Volume    float64 `json:"volume,omitempty"`
	Amount    float64 `json:"amount,omitempty"`
	TS        int64   `json:"ts"`
	Delayed   bool    `json:"delayed"`
	DelaySec  int     `json:"delaySec,omitempty"`
	Session   string  `json:"session,omitempty"`
	Source    string  `json:"source,omitempty"`
}

type quotesParams struct {
	Market  string   `json:"market"`
	Symbols []string `json:"symbols"`
}

type quotesResult struct {
	AsOf        int64   `json:"asOf"`
	PollHintSec int     `json:"pollHintSec,omitempty"`
	Items       []quote `json:"items"`
}

func (s *service) quotes(ctx context.Context, req quotesParams) (quotesResult, error) {
	if err := checkMarket(req.Market); err != nil {
		return quotesResult{}, err
	}
	if len(req.Symbols) == 0 {
		return quotesResult{}, invalid("symbols 不能为空")
	}
	if len(req.Symbols) > maxBatch {
		return quotesResult{}, invalid(fmt.Sprintf("一次最多 %d 只", maxBatch))
	}
	// 统一代码 → 宿主原样传来的代码（回包必须用宿主的写法）。
	orig := map[string]string{}
	var syms []string
	for _, raw := range req.Symbols {
		sym := normalizeSymbol(raw)
		if sym == "" {
			return quotesResult{}, invalid(fmt.Sprintf("代码 %q 不合法", truncate(raw, 40)))
		}
		if _, dup := orig[sym]; !dup {
			orig[sym] = raw
			syms = append(syms, sym)
		}
	}
	now := s.f.now()
	sess := sessionAt(now)
	if sess == sessRegular {
		if s.syncCheck {
			s.maybeCheck(ctx)
		} else {
			s.checkInBackground()
		}
	}

	order := []string{srcTencent, srcEastmoney, srcYahoo}
	if len(syms) == 1 {
		order = []string{srcYahoo, srcEastmoney, srcTencent}
	}
	order = s.mon.demote(order)

	got := map[string]quote{}
	var errs, limited []string
	for _, src := range order {
		missing := slices.DeleteFunc(slices.Clone(syms), func(sym string) bool { _, ok := got[sym]; return ok })
		if len(missing) == 0 {
			break
		}
		qs, err := s.fetchQuotes(ctx, src, missing, len(syms) > 1)
		for sym, q := range qs {
			got[sym] = q
		}
		if err != nil {
			errs = append(errs, sourceLabel[src]+"："+err.Error())
			if errors.Is(err, errLimited) {
				limited = append(limited, src)
			}
		}
	}
	if len(got) == 0 && len(limited) > 0 {
		// 有源只是额度用完：等最先补上的那个，等不到再报错
		wctx, cancel := context.WithTimeout(patientFor(ctx, quoteTokenWait), quoteTokenWait)
		for _, src := range limited {
			if qs, _ := s.fetchQuotes(wctx, src, syms, len(syms) > 1); len(qs) > 0 {
				got = qs
				break
			}
		}
		cancel()
		if len(got) == 0 {
			return quotesResult{}, asRPCError("美股报价", errLimited)
		}
	}
	if len(got) == 0 && len(errs) > 0 {
		return quotesResult{}, asRPCError("美股报价全部失败", fmt.Errorf("%s", strings.Join(errs, "；")))
	}

	res := quotesResult{AsOf: now.UnixMilli(), PollHintSec: pollHint(sess), Items: []quote{}}
	for _, sym := range syms {
		q, ok := got[sym]
		if !ok {
			continue
		}
		q.Symbol = orig[sym]
		q.Session = sessClosed
		q.Delayed, q.DelaySec = false, 0
		if sess == sessRegular {
			q.Session = sessRegular
			q.Delayed, q.DelaySec = s.mon.delay(q.Source)
		}
		res.Items = append(res.Items, q)
	}
	return res, nil
}

// pollHint 是建议的轮询间隔：常规时段 15 秒，盘前盘后 60 秒（只显示常规时段价格），休市 300 秒。
func pollHint(sess string) int {
	switch sess {
	case sessRegular:
		return 15
	case sessPre, sessPost:
		return 60
	}
	return 300
}

// fetchQuotes 从一个源取一批报价（经过测试用的延迟模拟）。batch 表示宿主这次请求的是批量（Yahoo 只是兜底，缓存可以久一点）。
func (s *service) fetchQuotes(ctx context.Context, src string, syms []string, batch bool) (map[string]quote, error) {
	out := map[string]quote{}
	switch src {
	case srcTencent:
		qs, err := s.tencentQuotes(ctx, syms)
		for sym, q := range qs {
			out[sym] = q.quote
		}
		if err != nil {
			return s.sim.apply(src, out, s.f.now()), err
		}
	case srcEastmoney:
		qs, err := s.emQuotes(ctx, syms)
		if err != nil {
			return nil, err
		}
		for sym, q := range qs {
			out[sym] = q.quote
		}
	case srcYahoo:
		var lastErr error
		for i, sym := range syms {
			if i >= maxYahooFill || ctx.Err() != nil {
				break
			}
			ttl := yahooQuoteTTL
			if batch {
				ttl = yahooFillQuoteTTL
			}
			q, _, err := s.yahooQuote(ctx, sym, ttl)
			if err != nil {
				lastErr = err
				continue
			}
			out[sym] = q
		}
		if len(out) == 0 && lastErr != nil {
			return nil, lastErr
		}
	}
	return s.sim.apply(src, out, s.f.now()), nil
}

// ---- 三方比对 ----

type srcState struct {
	behind, ok int
	delayed    bool
	lagSec     int
	lastLag    int
	seen       bool
}

type monitor struct {
	mu      sync.Mutex
	last    time.Time
	running bool
	st      map[string]*srcState
	summary string // 最近一次比对的白话结果，进 health.check
}

func (m *monitor) state(src string) *srcState {
	if m.st == nil {
		m.st = map[string]*srcState{}
	}
	s := m.st[src]
	if s == nil {
		s = &srcState{}
		m.st[src] = s
	}
	return s
}

// demote 把被标记延迟的源挪到最后（相对顺序不变）。
func (m *monitor) demote(order []string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := slices.Clone(order)
	sort.SliceStable(out, func(i, j int) bool {
		return !m.state(out[i]).delayed && m.state(out[j]).delayed
	})
	return out
}

func (m *monitor) delay(src string) (bool, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state(src)
	if !st.delayed {
		return false, 0
	}
	return true, st.lagSec
}

func (m *monitor) delayedSources() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, src := range []string{srcYahoo, srcTencent, srcEastmoney} {
		if st := m.state(src); st.delayed {
			out = append(out, fmt.Sprintf("%s报价落后约 %d 秒，已标记延迟并降为备用", sourceLabel[src], st.lagSec))
		}
	}
	return out
}

// checkInBackground 在后台做三方比对：它要等三个源都答完，放在报价请求里会让那一次报价慢上几秒。
func (s *service) checkInBackground() {
	go func() {
		defer func() {
			if v := recover(); v != nil { // 解析的是上游返回，出错不能带走整个插件进程
				s.p.Logf("三方比对时 panic：%s", truncate(fmt.Sprint(v), 200))
				s.mon.mu.Lock()
				s.mon.running = false
				s.mon.mu.Unlock()
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), quoteBudget)
		defer cancel()
		s.maybeCheck(ctx)
	}()
}

// maybeCheck 到时间就做一次三方比对（同一时刻只跑一个）。
func (s *service) maybeCheck(ctx context.Context) {
	s.mon.mu.Lock()
	due := !s.mon.running && s.f.now().Sub(s.mon.last) >= s.checkEvery
	if due {
		s.mon.running = true
		s.mon.last = s.f.now()
	}
	s.mon.mu.Unlock()
	if !due {
		return
	}
	done := s.checkFreshness(ctx)
	s.mon.mu.Lock()
	s.mon.running = false
	if !done {
		// 没比成（例如 Yahoo 令牌刚被别的调用用完）：1 分钟后再试，而不是等满一个周期。
		s.mon.last = s.f.now().Add(min(time.Minute, s.checkEvery) - s.checkEvery)
	}
	s.mon.mu.Unlock()
}

// obs 是一个源在一次比对里的结论：lag 为估计的落后秒数；known 为 false 表示这次判断不了
// （东财只能靠价格，行情太平时落后几分钟的价格和现价几乎一样）。
type obs struct {
	lag   int
	known bool
}

// checkFreshness 并行取三个源的参考标的（QQQ、TSLA）报价与 Yahoo 当天 1 分钟线，估计每个源落后多少秒。
// 腾讯、东财各一次批量请求，Yahoo 每只一次（10 秒缓存）。返回 false 表示这次没能比对（数据不够）。
func (s *service) checkFreshness(ctx context.Context) bool {
	type ysample struct {
		q    quote
		bars []ohlcv
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		yq   = map[string]ysample{}
		srcQ = map[string]map[string]quote{}
	)
	for _, sym := range refSymbols {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q, b, err := s.yahooQuote(ctx, sym, yahooQuoteTTL)
			if err != nil || len(b) == 0 {
				return
			}
			qs := s.sim.apply(srcYahoo, map[string]quote{sym: q}, s.f.now())
			mu.Lock()
			yq[sym] = ysample{q: qs[sym], bars: b}
			mu.Unlock()
		}()
	}
	for _, src := range []string{srcTencent, srcEastmoney} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			qs, _ := s.fetchQuotes(ctx, src, refSymbols, false)
			mu.Lock()
			srcQ[src] = qs
			mu.Unlock()
		}()
	}
	wg.Wait()
	now := s.f.now()
	if len(yq) == 0 {
		s.p.Logf("三方比对跳过：Yahoo 1 分钟线取不到，1 分钟后重试")
		return false
	}
	srcQ[srcYahoo] = map[string]quote{}
	for sym, y := range yq {
		srcQ[srcYahoo][sym] = y.q
	}
	all := map[string]obs{}
	for _, src := range []string{srcYahoo, srcTencent, srcEastmoney} {
		qs := srcQ[src]
		if len(qs) == 0 {
			continue
		}
		var o obs
		tsLag := math.MaxInt
		for sym, q := range qs {
			if y, ok := yq[sym]; ok {
				if l, conclusive := priceLagMin(y.bars, q.Price, now); conclusive {
					o.known = true
					o.lag = max(o.lag, l*60)
				}
			}
			tsLag = min(tsLag, int(now.Sub(time.UnixMilli(q.TS)).Seconds()))
		}
		// 腾讯、Yahoo 的时间戳是真实成交时间，总能判断；东财 f124 是服务器时间，只能靠价格。
		if src != srcEastmoney {
			o.lag = max(o.lag, tsLag)
			o.known = true
		}
		o.lag = max(o.lag, 0)
		all[src] = o
	}
	return s.updateStates(all)
}

// updateStates 按“落后另外两家超过 60 秒”更新连续计数。判断不了的源这次不改计数；
// 能判断的源不到 2 个时无法比对。
func (s *service) updateStates(all map[string]obs) bool {
	known := 0
	for _, o := range all {
		if o.known {
			known++
		}
	}
	if known < 2 {
		s.p.Logf("三方比对跳过：只有 %d 个源能判断", known)
		return false
	}
	s.mon.mu.Lock()
	defer s.mon.mu.Unlock()
	var parts []string
	for _, src := range []string{srcYahoo, srcTencent, srcEastmoney} {
		o, ok := all[src]
		st := s.mon.state(src)
		mark := ""
		if st.delayed {
			mark = "（延迟）"
		}
		switch {
		case !ok:
			parts = append(parts, sourceLabel[src]+" 无数据")
			continue
		case !o.known:
			parts = append(parts, sourceLabel[src]+" 行情太平无法判断"+mark)
			continue
		}
		minOther := math.MaxInt
		for other, x := range all {
			if other != src && x.known {
				minOther = min(minOther, x.lag)
			}
		}
		st.seen, st.lastLag = true, o.lag
		if o.lag-minOther > behindSec {
			st.behind++
			st.ok = 0
			if st.behind >= behindStreak {
				if !st.delayed {
					s.p.Logf("%s 连续 %d 次落后其他源超过 %d 秒（约 %d 秒），标记为延迟并降为备用", sourceLabel[src], st.behind, behindSec, o.lag)
				}
				st.delayed, st.lagSec = true, o.lag
			}
		} else {
			st.ok++
			st.behind = 0
			if st.delayed && st.ok >= recoverStreak {
				st.delayed, st.lagSec = false, 0
				s.p.Logf("%s 连续 %d 次与其他源一致，恢复正常", sourceLabel[src], st.ok)
			}
		}
		mark = ""
		if st.delayed {
			mark = "（延迟）"
		}
		parts = append(parts, fmt.Sprintf("%s %d 秒%s", sourceLabel[src], o.lag, mark))
	}
	s.mon.summary = "三方比对（" + strings.Join(refSymbols, "、") + "）：" + strings.Join(parts, "，")
	s.p.Logf("%s", s.mon.summary)
	return true
}

// priceLagMin 用 Yahoo 1 分钟线做价格对齐：假设某源落后 L 分钟，比较它的价格与“L 分钟前那根 1 分钟收盘价”，
// 取误差最小的 L。第二个返回值表示能不能下结论：最近 20 分钟的收盘价波动不到 minRangeBp 时，落后几分钟的价格和现价
// 分不出来，返回 false。能下结论时，只有“落后 ≥2 分钟”的匹配明显好于“0–1 分钟”才算落后（盘中实测：0 分钟滞后时
// 误差中位 1–2 个基点）：0–1 分钟的误差至少 minNearBp，且最优误差不到它的三分之一、本身不超过 maxBestBp。
// 再加上连续 3 次才标记，偶发误判不会触发降级。
func priceLagMin(bars []ohlcv, price float64, now time.Time) (int, bool) {
	if len(bars) == 0 || !(price > 0) {
		return 0, false
	}
	cur := now.Unix() / 60 * 60
	closeAt := func(t int64) (float64, bool) {
		// 取开始时间 ≤ t 的最后一根（停牌或无成交的分钟沿用上一根）。
		i := sort.Search(len(bars), func(i int) bool { return bars[i].T > t })
		if i == 0 {
			return 0, false
		}
		return bars[i-1].C, true
	}
	errs := make([]float64, 0, maxAlignLag+1)
	lo, hi := math.Inf(1), math.Inf(-1)
	for l := 0; l <= maxAlignLag; l++ {
		c, ok := closeAt(cur - int64(l)*60)
		if !ok {
			break
		}
		lo, hi = min(lo, c), max(hi, c)
		errs = append(errs, math.Abs(price-c)/c*1e4)
	}
	if len(errs) < 3 || (hi-lo)/lo*1e4 < minRangeBp {
		return 0, false
	}
	best := 0
	for l, e := range errs {
		if e < errs[best] {
			best = l
		}
	}
	near := min(errs[0], errs[1])
	if best >= 2 && near >= minNearBp && errs[best] <= near/3 && errs[best] <= maxBestBp {
		return best, true
	}
	return 0, true
}

// ---- 测试用的延迟模拟（US_MARKET_TEST_LAG=tencent:600）----
//
// 被模拟的源返回的是 lag 秒之前抓到的报价（价格和时间戳都是旧的），用来在真实行情下验证“变慢 → 标记延迟 → 降级”。
// 宿主只把清单声明过的环境变量传给插件，这个变量没有声明，所以只在手工联调时生效。

type simulator struct {
	mu   sync.Mutex
	lag  map[string]time.Duration
	hist map[string][]simRec // 源/代码 → 按时间排序的历史
}

type simRec struct {
	at time.Time
	q  quote
}

func (sm *simulator) apply(src string, qs map[string]quote, now time.Time) map[string]quote {
	if sm == nil || sm.lag[src] <= 0 {
		return qs
	}
	lag := sm.lag[src]
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.hist == nil {
		sm.hist = map[string][]simRec{}
	}
	out := map[string]quote{}
	for sym, q := range qs {
		key := src + "/" + sym
		h := append(sm.hist[key], simRec{at: now, q: q})
		for len(h) > 1 && now.Sub(h[1].at) >= lag+2*time.Minute {
			h = h[1:]
		}
		if len(h) > 2000 {
			h = h[len(h)-2000:]
		}
		sm.hist[key] = h
		pick := h[0]
		for _, r := range h {
			if now.Sub(r.at) >= lag {
				pick = r
			}
		}
		out[sym] = pick.q
	}
	return out
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
