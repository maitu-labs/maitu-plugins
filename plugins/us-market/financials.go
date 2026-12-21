package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 东财美股 F10 主要指标：datacenter.eastmoney.com/securities/api/data/v1/get?reportName=RPT_USF10_FN_GMAININDICATOR
// （和 A 股研报用的 datacenter-web 不是同一个主机）。实测（2026-12-21）：
//   - 按 SECURITY_CODE 过滤即可，不用管交易所后缀（AAPL.O、BABA.N、ACU.A）。
//     类股（BRK.B）按 BRK_B、BRK.B、BRK-B 都查不到（9201），按“没有”处理。
//   - 同一报告期有多行：DATE_TYPE 为“单季报”（单季）、“年报”（全年）、“累计季报”（年初至今累计）等。
//     只交回单季（Q）和全年（FY），其余分不清口径的不返回。AAPL 2026-09-26：单季营收 1144.77 亿、全年 4788.34 亿。
//   - 币种跟着数据走（CURRENCY_ABBR：BABA 为 CNY）。同比、ROE、毛利率是百分数；单季行的 ROE 是单季的，不年化。
//   - ETF、指数返回 {"success":false,"code":9201,"message":"返回数据为空"}：这只没有，不算失败。
// 插件自己限速（宿主的东财进程级限速管不到插件进程）：每分钟最多 6 次，403 立即熔断 10 分钟，结果缓存 7 天。

const (
	finLimitMax     = 12
	finLimitDefault = 8
	finPageSize     = 40 // 单季、累计、全年混在一起，40 行约覆盖 12 个单季
)

type finParams struct {
	Market string `json:"market"`
	Symbol string `json:"symbol"`
	Limit  int    `json:"limit"`
}

type finRow struct {
	PeriodEnd    string   `json:"periodEnd"`
	PeriodType   string   `json:"periodType"`
	Revenue      *float64 `json:"revenue"`
	RevenueYoY   *float64 `json:"revenueYoY"`
	NetIncome    *float64 `json:"netIncome"`
	NetIncomeYoY *float64 `json:"netIncomeYoY"`
	EPS          *float64 `json:"eps"`
	ROE          *float64 `json:"roe"`
	GrossMargin  *float64 `json:"grossMargin"`
	Currency     *string  `json:"currency"`
	Source       *string  `json:"source"`
}

type finResult struct {
	Items []finRow `json:"items"`
}

func (s *service) financialsQuarterly(ctx context.Context, req finParams) (finResult, error) {
	if err := checkMarket(req.Market); err != nil {
		return finResult{}, err
	}
	sym := normalizeSymbol(req.Symbol)
	if sym == "" {
		return finResult{}, invalid(fmt.Sprintf("代码 %q 不合法", truncate(req.Symbol, 40)))
	}
	limit := req.Limit
	if limit == 0 {
		limit = finLimitDefault
	}
	if limit < 1 || limit > finLimitMax {
		return finResult{}, invalid(fmt.Sprintf("limit 须为 1–%d", finLimitMax))
	}
	res := finResult{Items: []finRow{}}
	if _, isIndex := indexOf(sym); isIndex {
		return res, nil
	}
	rows, err := s.research.fin.get(ctx, sym, s.f.now, s.research.fastWait, func(bctx context.Context) ([]finRow, time.Duration, error) {
		rows, err := s.fetchFinancials(bctx, sym)
		if err == nil && len(rows) == 0 {
			return rows, financialsNoneTTL, nil
		}
		return rows, financialsTTL, err
	})
	if err != nil {
		return finResult{}, slowError("美股季度财务", s.emData.host, err)
	}
	res.Items = append(res.Items, rows[:min(limit, len(rows))]...)
	return res, nil
}

func (s *service) fetchFinancials(ctx context.Context, sym string) ([]finRow, error) {
	code := strings.ReplaceAll(sym, ".", "_")
	q := url.Values{}
	q.Set("reportName", "RPT_USF10_FN_GMAININDICATOR")
	q.Set("columns", "ALL")
	q.Set("filter", `(SECURITY_CODE="`+code+`")`)
	q.Set("pageNumber", "1")
	q.Set("pageSize", strconv.Itoa(finPageSize))
	q.Set("sortTypes", "-1")
	q.Set("sortColumns", "REPORT_DATE")
	q.Set("source", "SECURITIES")
	q.Set("client", "PC")
	body, err := s.f.get(patient(ctx), s.emData, "/securities/api/data/v1/get?"+q.Encode())
	if err != nil {
		return nil, err
	}
	rows, err := parseEMFinancials(body, code)
	if err != nil {
		s.f.markBad(s.emData)
		return nil, err
	}
	return rows, nil
}

// emEmptyCode 是东财“返回数据为空”的业务码（ETF、指数、没有财报的代码）。
const emEmptyCode = 9201

func parseEMFinancials(body []byte, code string) ([]finRow, error) {
	var r struct {
		Success bool   `json:"success"`
		Code    int    `json:"code"`
		Message string `json:"message"`
		Result  *struct {
			Data []map[string]json.RawMessage `json:"data"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("东财美股财务返回不是合法 JSON")
	}
	if r.Result == nil {
		if r.Code == emEmptyCode {
			return []finRow{}, nil
		}
		return nil, fmt.Errorf("东财美股财务返回格式不对（code %d）", r.Code)
	}
	str := func(m map[string]json.RawMessage, k string) string {
		var s string
		_ = json.Unmarshal(m[k], &s)
		return strings.TrimSpace(s)
	}
	src := srcEastmoney
	type key struct{ end, typ string }
	seen := map[key]bool{}
	out := []finRow{}
	for _, m := range r.Result.Data {
		if !strings.EqualFold(str(m, "SECURITY_CODE"), code) {
			continue
		}
		end := str(m, "REPORT_DATE")
		if len(end) >= 10 {
			end = end[:10]
		}
		if !validDate(end) {
			continue
		}
		var typ string
		switch str(m, "DATE_TYPE") {
		case "单季报":
			typ = "Q"
		case "年报":
			typ = "FY"
		default:
			continue // 累计季报、中报等口径分不清，不返回
		}
		k := key{end, typ}
		if seen[k] {
			continue
		}
		seen[k] = true
		row := finRow{
			PeriodEnd: end, PeriodType: typ,
			Revenue: emOpt(m["OPERATE_INCOME"]), RevenueYoY: emOpt(m["OPERATE_INCOME_YOY"]),
			NetIncome: emOpt(m["PARENT_HOLDER_NETPROFIT"]), NetIncomeYoY: emOpt(m["PARENT_HOLDER_NETPROFIT_YOY"]),
			EPS: emOpt(m["BASIC_EPS"]), ROE: emOpt(m["ROE_AVG"]), GrossMargin: emOpt(m["GROSS_PROFIT_RATIO"]),
			Source: &src,
		}
		if c := strings.ToUpper(str(m, "CURRENCY_ABBR")); isCurrency(c) {
			row.Currency = &c
		}
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].PeriodEnd != out[j].PeriodEnd {
			return out[i].PeriodEnd > out[j].PeriodEnd
		}
		return out[i].PeriodType == "Q" && out[j].PeriodType == "FY"
	})
	if len(out) > finLimitMax {
		out = out[:finLimitMax]
	}
	return out, nil
}

// emOpt 解析东财可缺失的数值：null、"-"、非数字都是 nil（不当 0）。
func emOpt(raw json.RawMessage) *float64 {
	if t := strings.TrimSpace(string(raw)); t == "" || t == "null" {
		return nil // 注意：json.Unmarshal 把 null 解到 float64 不报错、得到 0，必须先挡掉
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return nil
		}
		f = v
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return &f
}
