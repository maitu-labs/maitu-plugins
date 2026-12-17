package main

import (
	"regexp"
	"strings"
	"sync"
)

// venue 是换算各上游代码写法时需要的交易所大类：
// 东财 secid 前缀 105 / 106 / 107，腾讯 K 线后缀 .OQ / .N / .AM。
// 实测（2026-12-17 盘中，测试机）：NYSE American（ACU）、NYSE Arca（SPY、KWEB）、Cboe BZX（AAAU）
// 在东财都是 107、在腾讯都是 .AM。
type venue int

const (
	venueUnknown venue = iota
	venueNasdaq
	venueNYSE
	venueOther // NYSE American、NYSE Arca、Cboe BZX、IEX 等
)

// 统一写法：类别 us + 代码，类股用点号（BRK.B）。宿主 Schema 的代码首字符不能是 ^，
// 所以指数用行业通用代码（SPX、NDX、DJI、IXIC、SOX），同时接受 Yahoo 写法（^GSPC）作为输入。
var symbolRE = regexp.MustCompile(`^[A-Za-z0-9^][A-Za-z0-9._^=-]{0,31}$`)

// usIndex 是主要指数：宿主代码 → 各上游写法。
type usIndex struct {
	Symbol  string // 宿主代码
	Yahoo   string // Yahoo 写法
	Tencent string // 腾讯报价写法（不带 us 前缀），空表示腾讯没有
	EM      string // 东财 secid，空表示东财没有
	NameCn  string
	NameEn  string
}

// 实测：腾讯 usINX/usNDX/usDJI/usIXIC 可用、usSOX 无数据；东财 100.SPX、100.NDX100、100.DJIA、
// 100.NDX（东财的 NDX 实为纳斯达克综合指数）可用，费城半导体没有。
var usIndices = []usIndex{
	{Symbol: "SPX", Yahoo: "^GSPC", Tencent: "INX", EM: "100.SPX", NameCn: "标普500", NameEn: "S&P 500 Index"},
	{Symbol: "NDX", Yahoo: "^NDX", Tencent: "NDX", EM: "100.NDX100", NameCn: "纳斯达克100", NameEn: "Nasdaq 100 Index"},
	{Symbol: "DJI", Yahoo: "^DJI", Tencent: "DJI", EM: "100.DJIA", NameCn: "道琼斯", NameEn: "Dow Jones Industrial Average"},
	{Symbol: "IXIC", Yahoo: "^IXIC", Tencent: "IXIC", EM: "100.NDX", NameCn: "纳斯达克综合", NameEn: "Nasdaq Composite Index"},
	{Symbol: "SOX", Yahoo: "^SOX", NameCn: "费城半导体", NameEn: "PHLX Semiconductor Index"},
}

func indexOf(symbol string) (usIndex, bool) {
	s := strings.ToUpper(symbol)
	for _, ix := range usIndices {
		if ix.Symbol == s || ix.Yahoo == s || "^"+ix.Symbol == s {
			return ix, true
		}
	}
	return usIndex{}, false
}

// normalizeSymbol 把宿主传入的代码规范成统一写法（大写；^GSPC 与 GSPC 都指标普500）。
// 返回空串表示不合法。
func normalizeSymbol(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if !symbolRE.MatchString(s) {
		return ""
	}
	if ix, ok := indexOf(s); ok {
		return ix.Symbol
	}
	if strings.HasPrefix(s, "^") {
		return ""
	}
	return s
}

// yahooSymbol：BRK.B → BRK-B，指数 → ^GSPC。
func yahooSymbol(sym string) string {
	if ix, ok := indexOf(sym); ok {
		return ix.Yahoo
	}
	return strings.ReplaceAll(sym, ".", "-")
}

// tencentQuoteCode：腾讯批量报价写法，不需要交易所（usAAPL、usBRK.B、指数 usINX）。空表示腾讯没有。
func tencentQuoteCode(sym string) string {
	if ix, ok := indexOf(sym); ok {
		if ix.Tencent == "" {
			return ""
		}
		return "us" + ix.Tencent
	}
	return "us" + sym
}

// tencentKlineCode：腾讯 K 线需要交易所后缀（usAAPL.OQ、usBABA.N、usSPY.AM）。
func tencentKlineCode(sym string, v venue) string {
	if _, ok := indexOf(sym); ok {
		return "" // 指数日 K 走 Yahoo，腾讯 K 线的指数写法没有实测过
	}
	switch v {
	case venueNasdaq:
		return "us" + sym + ".OQ"
	case venueNYSE:
		return "us" + sym + ".N"
	case venueOther:
		return "us" + sym + ".AM"
	}
	return ""
}

// emSecIDs：东财 secid。类股点号换成下划线（BRK.B → 106.BRK_B）。交易所未知时返回三个候选，
// 东财批量接口只回存在的那个。
func emSecIDs(sym string, v venue) []string {
	if ix, ok := indexOf(sym); ok {
		if ix.EM == "" {
			return nil
		}
		return []string{ix.EM}
	}
	code := strings.ReplaceAll(sym, ".", "_")
	switch v {
	case venueNasdaq:
		return []string{"105." + code}
	case venueNYSE:
		return []string{"106." + code}
	case venueOther:
		return []string{"107." + code}
	}
	return []string{"105." + code, "106." + code, "107." + code}
}

// emSymbol 把东财返回的代码（f12）还原成统一写法。
func emSymbol(market int, code string) string {
	if market == 100 {
		for _, ix := range usIndices {
			if ix.EM == "100."+code {
				return ix.Symbol
			}
		}
		return ""
	}
	return strings.ReplaceAll(strings.ToUpper(code), "_", ".")
}

func venueFromEM(market int) venue {
	switch market {
	case 105:
		return venueNasdaq
	case 106:
		return venueNYSE
	case 107:
		return venueOther
	}
	return venueUnknown
}

// splitTencentCode 拆开腾讯带后缀的代码：AAPL.OQ → AAPL, nasdaq；BRK.B.N → BRK.B, nyse；.INX → 指数。
func splitTencentCode(code string) (string, venue) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if strings.HasPrefix(code, ".") {
		t := strings.TrimPrefix(code, ".")
		for _, ix := range usIndices {
			if ix.Tencent == t {
				return ix.Symbol, venueUnknown
			}
		}
		return "", venueUnknown
	}
	for suffix, v := range map[string]venue{".OQ": venueNasdaq, ".N": venueNYSE, ".AM": venueOther} {
		if strings.HasSuffix(code, suffix) {
			return strings.TrimSuffix(code, suffix), v
		}
	}
	return code, venueUnknown
}

// venues 记录每只代码的交易所大类：来自纳斯达克官方目录（权威），以及腾讯、东财回包里顺带的后缀。
type venues struct {
	mu sync.Mutex
	m  map[string]venue
}

func (v *venues) get(sym string) venue {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.m[sym]
}

func (v *venues) learn(sym string, x venue) {
	if x == venueUnknown || sym == "" {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.m == nil {
		v.m = map[string]venue{}
	}
	v.m[sym] = x
}
