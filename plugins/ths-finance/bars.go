package main

import (
	"math"
	"strconv"

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
)

// stock_source 角色：只给宿主做日线交叉核对和补缺，数据全部来自本地 Parquet 缓存，不逐只请求同花顺。

const maxBatchCodes = 500

type stockBar struct {
	Date  string  `json:"date"`
	Close float64 `json:"close"`
	Mult  float64 `json:"mult"`
}

type stockExt struct {
	Date   string  `json:"date"`
	Open   float64 `json:"open"`
	High   float64 `json:"high"`
	Low    float64 `json:"low"`
	Volume float64 `json:"volume"`
	Amount float64 `json:"amount"`
}

type barsResult struct {
	Bars  []stockBar `json:"bars"`
	Ext   []stockExt `json:"ext,omitempty"`
	Error string     `json:"error,omitempty"`
}

type barsReq struct {
	Code string `json:"code"`
	From string `json:"from"`
	To   string `json:"to"`
}

type batchReq struct {
	Requests []struct {
		Code string `json:"code"`
		From string `json:"from"`
	} `json:"requests"`
	To string `json:"to"`
}

type batchResult struct {
	Items map[string]barsResult `json:"items"`
}

const errNotCovered = "同花顺日线缓存里没有这个代码"

// barsFor 合并全量与增量，算除权乘数，再按 [from, to] 截取。found 为 false 表示缓存里完全没有这个代码。
func barsFor(full, tenD []barRec, evs []adjEvent, from, to int32) (barsResult, bool) {
	all := mergeBars(full, tenD)
	if len(all) == 0 {
		return barsResult{Bars: []stockBar{}}, false
	}
	// 只保留有成交的交易日（宿主口径：停牌日不出现）；成交量缺失时无法判断，保留。
	traded := all[:0:0]
	for _, r := range all {
		if r.close > 0 && (math.IsNaN(r.volume) || r.volume > 0) {
			traded = append(traded, r)
		}
	}
	mults := exRightsMults(traded, evs)
	res := barsResult{Bars: []stockBar{}}
	for i, r := range traded {
		if (from != 0 && r.date < from) || (to != 0 && r.date > to) {
			continue
		}
		d := dayString(r.date)
		res.Bars = append(res.Bars, stockBar{Date: d, Close: r.close, Mult: mults[i]})
		if finite(r.open, r.high, r.low, r.volume, r.amount) {
			res.Ext = append(res.Ext, stockExt{Date: d, Open: r.open, High: r.high, Low: r.low, Volume: r.volume, Amount: r.amount})
		}
	}
	return res, true
}

func finite(vs ...float64) bool {
	for _, v := range vs {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

// exRightsMults 按交易所除权公式给每根日线算乘数（与宿主 tdx / tencent 口径一致）：
// 参考价 = (前收 − 每股派现 + 配股比例 × 配股价) ÷ (1 + 每股送转 + 配股比例)，乘数 = 前收 ÷ 参考价；
// 除权事件计入其后第一个交易日，第一根之前的事件没有前收，忽略。
func exRightsMults(bars []barRec, evs []adjEvent) []float64 {
	out := make([]float64, len(bars))
	k := 0
	for i, b := range bars {
		m := 1.0
		for ; k < len(evs) && evs[k].date <= b.date; k++ {
			if i > 0 && evs[k].date > bars[i-1].date {
				m *= evs[k].mult(bars[i-1].close)
			}
		}
		out[i] = math.Round(m*1e6) / 1e6
	}
	return out
}

func (e adjEvent) mult(prevClose float64) float64 {
	den := 1 + e.bonus + e.allotRatio
	ref := (prevClose - e.dividend + e.allotRatio*e.allotPrc) / den
	if den <= 0 || ref <= 0 || !finite(ref) {
		return 1
	}
	return prevClose / ref
}

func parseBarDate(s string) (int32, error) {
	if s == "" {
		return 0, nil
	}
	d, ok := dayFromString(s)
	if !ok {
		return 0, mtplugin.InvalidParams("日期格式应为 YYYY-MM-DD")
	}
	return d, nil
}

func codeKey(code string) (uint32, bool) {
	if !code6RE.MatchString(code) {
		return 0, false
	}
	n, _ := strconv.ParseUint(code, 10, 32)
	return uint32(n), true
}

// stocksBars 是单标的接口：缓存没就绪时回普通错误（-32000），宿主换别的源，不触发插件级冷却。
func (s *service) stocksBars(req barsReq) (barsResult, error) {
	if err := s.requireKey(); err != nil {
		return barsResult{}, err
	}
	key, ok := codeKey(req.Code)
	if !ok {
		return barsResult{}, mtplugin.InvalidParams("code 应为 6 位代码")
	}
	from, err := parseBarDate(req.From)
	if err != nil {
		return barsResult{}, err
	}
	to, err := parseBarDate(req.To)
	if err != nil {
		return barsResult{}, err
	}
	cache := s.barsCache()
	if !cache.isEnabled() {
		return barsResult{}, mtplugin.NewError(mtplugin.CodeServerError, "同花顺日线缓存未开启", nil)
	}
	st := cache.ensure()
	if !st.ready() {
		return barsResult{}, mtplugin.NewError(mtplugin.CodeServerError, "同花顺日线缓存准备中，稍后再试", nil)
	}
	full, err := cache.readCodes(st.full, []uint32{key})
	if err != nil {
		return barsResult{}, mtplugin.NewError(mtplugin.CodeServerError, err.Error(), nil)
	}
	res, _ := barsFor(full[key], st.tenD[key], st.adj[key], from, to)
	return res, nil
}

// stocksBarsBatch 是批量接口：缓存没就绪时省略全部代码（宿主逐只走其他源）；
// 缓存里完全没有的代码回 error，宿主同样会换源重试。
func (s *service) stocksBarsBatch(req batchReq) (batchResult, error) {
	if err := s.requireKey(); err != nil {
		return batchResult{}, err
	}
	if len(req.Requests) > maxBatchCodes {
		return batchResult{}, mtplugin.InvalidParams("单批最多 500 个代码")
	}
	to, err := parseBarDate(req.To)
	if err != nil {
		return batchResult{}, err
	}
	res := batchResult{Items: map[string]barsResult{}}
	cache := s.barsCache()
	if !cache.isEnabled() {
		return res, nil
	}
	st := cache.ensure()
	if !st.ready() {
		return res, nil
	}
	keys := make([]uint32, 0, len(req.Requests))
	for _, r := range req.Requests {
		if k, ok := codeKey(r.Code); ok {
			keys = append(keys, k)
		}
	}
	full, err := cache.readCodes(st.full, keys)
	if err != nil {
		return batchResult{}, mtplugin.NewError(mtplugin.CodeServerError, err.Error(), nil)
	}
	for _, r := range req.Requests {
		key, ok := codeKey(r.Code)
		if !ok {
			res.Items[r.Code] = barsResult{Bars: []stockBar{}, Error: "代码应为 6 位数字"}
			continue
		}
		from, ferr := parseBarDate(r.From)
		if ferr != nil {
			res.Items[r.Code] = barsResult{Bars: []stockBar{}, Error: "from 格式应为 YYYY-MM-DD"}
			continue
		}
		item, found := barsFor(full[key], st.tenD[key], st.adj[key], from, to)
		if !found {
			item.Error = errNotCovered
		}
		res.Items[r.Code] = item
	}
	return res, nil
}
