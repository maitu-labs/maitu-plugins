package main

import (
	"encoding/json"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
	"github.com/mistquay/market-thermometer-plugins/sdk/schema"
)

// hostDataset 是宿主 datasets.json 里的一个数据集定义。
type hostDataset struct {
	ID      string `json:"id"`
	MaxRows int    `json:"maxRows"`
	Fields  []struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Required bool   `json:"required"`
		MaxLen   int    `json:"maxLen"`
	} `json:"fields"`
}

func hostDatasets(t *testing.T) map[string]hostDataset {
	t.Helper()
	raw, err := fs.ReadFile(schema.FS(), "datasets.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Datasets []hostDataset `json:"datasets"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	out := map[string]hostDataset{}
	for _, d := range file.Datasets {
		out[d.ID] = d
	}
	return out
}

var (
	dateRE  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	timeRE  = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9](:[0-5][0-9])?$`)
	code6Re = regexp.MustCompile(`^[0-9]{6}$`)
)

// checkRows 按宿主的清洗规则（CleanRows）校验插件返回的行：不能有宿主不认识的字段（宿主会丢弃，
// 说明映射写错了），必填字段要在，类型要对，不能出现 null。
func checkRows(t *testing.T, id string, result json.RawMessage) []map[string]json.RawMessage {
	t.Helper()
	if err := schema.ValidateJSON(schema.DatasetSource, "dataset.fetch.result", result); err != nil {
		t.Fatalf("%s：结果不符合 dataset.fetch.result：%v（%s）", id, err, result)
	}
	ds, ok := hostDatasets(t)[id]
	if !ok {
		t.Fatalf("宿主 datasets.json 里没有 %s，请先同步主仓库的 Schema", id)
	}
	var res struct {
		Rows []map[string]json.RawMessage `json:"rows"`
	}
	_ = json.Unmarshal(result, &res)
	if len(res.Rows) > ds.MaxRows {
		t.Fatalf("%s：%d 行超过宿主上限 %d", id, len(res.Rows), ds.MaxRows)
	}
	for i, r := range res.Rows {
		known := map[string]bool{}
		for _, f := range ds.Fields {
			known[f.Name] = true
			v, has := r[f.Name]
			if !has {
				if f.Required {
					t.Fatalf("%s 第 %d 行缺必填字段 %s：%v", id, i+1, f.Name, r)
				}
				continue
			}
			if string(v) == "null" {
				t.Fatalf("%s 第 %d 行字段 %s 为 null：缺失应直接省略", id, i+1, f.Name)
			}
			var bad bool
			switch f.Type {
			case "number":
				var n float64
				bad = json.Unmarshal(v, &n) != nil
			case "int":
				var n float64
				bad = json.Unmarshal(v, &n) != nil || n != math.Trunc(n)
			case "bool":
				var b bool
				bad = json.Unmarshal(v, &b) != nil
			default:
				var s string
				if json.Unmarshal(v, &s) != nil {
					bad = true
					break
				}
				switch f.Type {
				case "date":
					bad = !dateRE.MatchString(s)
				case "time":
					bad = !timeRE.MatchString(s)
				case "code6":
					bad = !code6Re.MatchString(s)
				case "string":
					limit := f.MaxLen
					if limit == 0 {
						limit = 200
					}
					bad = s == "" || utf8.RuneCountInString(s) > limit*4 // 宿主会截断；这里只防明显错误
				}
			}
			if bad {
				t.Fatalf("%s 第 %d 行字段 %s 类型应为 %s：%s", id, i+1, f.Name, f.Type, v)
			}
		}
		for k := range r {
			if !known[k] {
				t.Fatalf("%s 第 %d 行有宿主不认识的字段 %s（宿主会丢弃，映射写错了？）", id, i+1, k)
			}
		}
	}
	return res.Rows
}

func (h *harness) fetch(req map[string]any) (json.RawMessage, []map[string]json.RawMessage) {
	h.t.Helper()
	r := h.call("dataset.fetch", req)
	if r.Error != nil {
		h.t.Fatalf("dataset.fetch %v 失败：%+v", req, r.Error)
	}
	return r.Result, checkRows(h.t, req["dataset"].(string), r.Result)
}

func str(v json.RawMessage) string {
	var s string
	_ = json.Unmarshal(v, &s)
	return s
}

func num(v json.RawMessage) float64 {
	var f float64
	_ = json.Unmarshal(v, &f)
	return f
}

func cursorOf(t *testing.T, result json.RawMessage) string {
	t.Helper()
	var r struct {
		NextCursor string `json:"nextCursor"`
		AsOf       int64  `json:"asOf"`
	}
	_ = json.Unmarshal(result, &r)
	return r.NextCursor
}

func asOfOf(result json.RawMessage) int64 {
	var r struct {
		AsOf int64 `json:"asOf"`
	}
	_ = json.Unmarshal(result, &r)
	return r.AsOf
}

func TestDatasetList(t *testing.T) {
	h := newHarness(t, day("2026-12-17 10:00"))
	h.initWithKey()
	r := h.call("dataset.list", map[string]any{})
	if r.Error != nil {
		t.Fatal(r.Error)
	}
	if err := schema.ValidateJSON(schema.DatasetSource, "dataset.list.result", r.Result); err != nil {
		t.Fatal(err)
	}
	var res datasetListResult
	_ = json.Unmarshal(r.Result, &res)
	host := hostDatasets(t)
	if len(res.Datasets) != 10 {
		t.Fatalf("应声明 10 个数据集：%s", r.Result)
	}
	for _, d := range res.Datasets {
		if _, ok := host[d.ID]; !ok {
			t.Fatalf("宿主没有定义数据集 %s", d.ID)
		}
	}
	if h.up.total() != 0 {
		t.Fatal("dataset.list 不应发外部请求")
	}
}

func TestLimitPools(t *testing.T) {
	h := newHarness(t, day("2026-12-17 16:00"))
	h.initWithKey()

	res, rows := h.fetch(map[string]any{"dataset": dsLimitUp, "date": "2026-12-17"})
	q, _ := url.ParseQuery(h.up.lastQuery("/api/a-share/special-data/limit-up-pool"))
	wantMs := strconv.FormatInt(time.Date(2026, 12, 17, 0, 0, 0, 0, shanghai).UnixMilli(), 10)
	if q.Get("date_ms") != wantMs || q.Get("page") != "1" || q.Get("size") != "200" {
		t.Fatalf("涨停池请求参数错误：%v（date_ms 应为上海零点 %s）", q, wantMs)
	}
	if h.up.headers[0].Get("X-api-key") != testKey {
		t.Fatal("请求头应带 X-api-key")
	}
	r := rows[0]
	if len(rows) != 1 || str(r["date"]) != "2026-12-17" || str(r["code"]) != "603986" || str(r["name"]) != "兆易创新" ||
		str(r["reason"]) != "存储芯片" || str(r["firstTime"]) != "09:34" || num(r["sealAmount"]) != 123456789.12 ||
		num(r["maxSealAmount"]) != 234567890.12 || str(r["boardText"]) != "2连板" || num(r["boardCount"]) != 2 ||
		num(r["price"]) != 118.23 || num(r["changePct"]) != 10.0008 || string(r["isSt"]) != "false" || string(r["isNew"]) != "false" {
		t.Fatalf("涨停池映射错误：%v", r)
	}
	if cursorOf(t, res) != "2" || asOfOf(res) != 1748102400000 {
		t.Fatalf("分页或数据时间错误：%s", res)
	}
	h.fetch(map[string]any{"dataset": dsLimitUp, "date": "2026-12-17", "cursor": "2"})
	if q, _ := url.ParseQuery(h.up.lastQuery("/api/a-share/special-data/limit-up-pool")); q.Get("page") != "2" {
		t.Fatalf("cursor 应翻到第 2 页：%v", q)
	}

	res, rows = h.fetch(map[string]any{"dataset": dsLimitDown}) // 省略 date：上海时间今天
	r = rows[0]
	if str(r["date"]) != "2026-12-17" || str(r["code"]) != "600000" || str(r["firstTime"]) != "09:35" || str(r["lastTime"]) != "14:56" ||
		num(r["turnover"]) != 4.2 || num(r["changePct"]) != -10 || cursorOf(t, res) != "" {
		t.Fatalf("跌停池映射错误：%v %s", r, res)
	}
	if _, has := r["reason"]; has {
		t.Fatal("上游没有的字段不能出现")
	}

	_, rows = h.fetch(map[string]any{"dataset": dsLimitBreak, "date": "2026-12-16"})
	r = rows[0]
	if str(r["code"]) != "000001" || num(r["openCount"]) != 3 || num(r["amount"]) != 1250000000 || num(r["turnover"]) != 8.1 || str(r["date"]) != "2026-12-16" {
		t.Fatalf("炸板池映射错误（成交额 → amount，换手率 → turnover）：%v", r)
	}

	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsLimitUp, "date": "2026/12/17"}), mtplugin.CodeInvalidParams)
}

func TestLadderAndStats(t *testing.T) {
	h := newHarness(t, day("2026-12-17 16:00"))
	h.initWithKey()
	_, rows := h.fetch(map[string]any{"dataset": dsLadder, "date": "2025-06-20"})
	if len(rows) != 1 || str(rows[0]["date"]) != "2025-06-20" || str(rows[0]["code"]) != "603986" || num(rows[0]["boardCount"]) != 2 {
		t.Fatalf("连板天梯映射错误：%v", rows)
	}
	if _, has := rows[0]["sealNextDay"]; has {
		t.Fatal("seal_nextday 为 null 时不能写 false")
	}
	if _, rows := h.fetch(map[string]any{"dataset": dsLadder, "date": "2025-06-19"}); len(rows) != 0 {
		t.Fatalf("其他日期应为空：%v", rows)
	}
	// 真 Key 实测：上游天梯的日期是 2026-12-18 这种带横杠的写法（文档示例是 20250620），同样要认。
	h.up.handle("/api/a-share/special-data/limit-up-ladder", func(w http.ResponseWriter, _ *http.Request) {
		writeEnvelope(w, 0, map[string]any{"timestamp": 1797500000000, "item": []map[string]any{{
			"date": "2026-12-18", "boards": map[string]any{"three_board": []map[string]any{
				{"thscode": "600877.SH", "ticker": "600877", "name": "电科芯片", "board_num": 3, "seal_nextday": nil},
			}},
		}}})
	})
	if _, rows := h.fetch(map[string]any{"dataset": dsLadder, "date": "2026-12-18"}); len(rows) != 1 || str(rows[0]["code"]) != "600877" || num(rows[0]["boardCount"]) != 3 {
		t.Fatalf("带横杠日期的天梯：%v", rows)
	}
	h.up.handle("/api/a-share/special-data/limit-up-ladder", nil)
	// 请求的那天没有数据时记一行诊断日志（只有上游给的日期），便于在插件页查原因。
	if logs := h.logs.String(); !strings.Contains(logs, "连板天梯：上游给了 1 天（20250620），没有 2025-06-19 的数据") {
		t.Fatalf("天梯没有请求日期时应记诊断日志：%s", logs)
	}

	_, rows = h.fetch(map[string]any{"dataset": dsStats, "date": "2026-10-12"})
	if q := h.up.lastQuery("/api/a-share/special-data/limit-up-statistics"); q != "date=2026-10-12" {
		t.Fatalf("涨停统计请求参数：%s", q)
	}
	r := rows[0]
	if len(rows) != 1 || str(r["date"]) != "2026-10-12" || num(r["limitUp"]) != 46 || num(r["limitBreak"]) != 25 ||
		num(r["touchedLimitUp"]) != 71 || num(r["sealRate"]) != 0.647887323943662 || num(r["maxBoard"]) != 10 ||
		num(r["promotion2"]) != 0.25 || num(r["promotion3"]) != 0.13 || string(r["promotion4"]) != "0" || num(r["promotion5Plus"]) != 0.75 {
		t.Fatalf("涨停统计映射错误：%v", r)
	}
	for _, k := range []string{"promotionRate", "limitDown"} {
		if _, has := r[k]; has {
			t.Fatalf("上游没有 %s，不能凑数", k)
		}
	}
	if _, rows := h.fetch(map[string]any{"dataset": dsStats, "date": "2026-10-13"}); len(rows) != 0 {
		t.Fatalf("上游回退到别的交易日时不能记到请求日期上：%v", rows)
	}
}

func TestAnomaly(t *testing.T) {
	// 样例的 timestamp 1751260800000 是上海时间 2025-06-30。
	h := newHarness(t, day("2025-06-30 15:00"))
	h.initWithKey()
	_, rows := h.fetch(map[string]any{"dataset": dsAnomaly, "date": "2025-06-30"})
	r := rows[0]
	if str(r["date"]) != "2025-06-30" || str(r["code"]) != "600519" || str(r["name"]) != "贵州茅台" || str(r["tag"]) != "大涨" ||
		str(r["keywords"]) != "白酒、消费" || !strings.HasPrefix(str(r["reason"]), "公司股价出现异动") {
		t.Fatalf("当日异动映射错误：%v", r)
	}
	h.fetch(map[string]any{"dataset": dsAnomaly, "params": map[string]string{"tags": "LIMIT_UP,SHARP_FALL"}})
	if q := h.up.lastQuery("/api/a-share/special-data/anomaly-analysis-list"); q != "tag_codes=LIMIT_UP%2CSHARP_FALL" {
		t.Fatalf("标签过滤参数：%s", q)
	}
	h.fetch(map[string]any{"dataset": dsAnomaly, "params": map[string]string{"codes": "600519,000001,920001,600519"}})
	if q, _ := url.ParseQuery(h.up.lastQuery("/api/a-share/special-data/anomaly-analysis-stock")); q.Get("thscodes") != "600519.SH,000001.SZ,920001.BJ" {
		t.Fatalf("按股票查当日异动的参数：%v", q)
	}
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsAnomaly, "date": "2025-06-27"}), mtplugin.CodeUnsupported)
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsAnomaly, "params": map[string]string{"codes": "60051"}}), mtplugin.CodeInvalidParams)

	// 个股区间：按 3 天一段翻页。
	res, rows := h.fetch(map[string]any{"dataset": dsAnomaly, "from": "2026-12-03", "to": "2026-12-07", "params": map[string]string{"code": "300033"}})
	q, _ := url.ParseQuery(h.up.lastQuery("/api/news/anomaly/analysis"))
	if q.Get("begin_date") != "2026-12-03" || q.Get("end_date") != "2026-12-05" || q.Get("thscode") != "300033.SZ" || cursorOf(t, res) != "2026-12-06" {
		t.Fatalf("区间第一段：%v %s", q, res)
	}
	ts := time.UnixMilli(1796218442659).In(shanghai)
	r = rows[0]
	if len(rows) != 1 || str(r["code"]) != "300033" || str(r["date"]) != ts.Format(time.DateOnly) || str(r["time"]) != ts.Format(time.TimeOnly) ||
		str(r["sourceId"]) != "22017513" || str(r["tag"]) != "大涨" || str(r["keywords"]) != "AI算力需求预期、低库存、矿端供应偏紧" {
		t.Fatalf("区间异动映射错误：%v", r)
	}
	res, _ = h.fetch(map[string]any{"dataset": dsAnomaly, "from": "2026-12-03", "to": "2026-12-07", "cursor": "2026-12-06", "params": map[string]string{"code": "300033"}})
	q, _ = url.ParseQuery(h.up.lastQuery("/api/news/anomaly/analysis"))
	if q.Get("begin_date") != "2026-12-06" || q.Get("end_date") != "2026-12-07" || cursorOf(t, res) != "" {
		t.Fatalf("区间第二段：%v %s", q, res)
	}
}

func TestBoards(t *testing.T) {
	h := newHarness(t, day("2026-12-17 10:00"))
	h.initWithKey()
	res, rows := h.fetch(map[string]any{"dataset": dsBoardList})
	if h.up.lastQuery("/api/a-share-index/catalog/ths-index-list") != "tag=cn_concept" || cursorOf(t, res) != "1" {
		t.Fatalf("板块列表第一页应为概念：%s", res)
	}
	if len(rows) != 2 || str(rows[0]["boardId"]) != "886042.TI" || str(rows[0]["name"]) != "白酒概念" || str(rows[0]["category"]) != "concept" {
		t.Fatalf("板块列表映射错误：%v", rows)
	}
	res, rows = h.fetch(map[string]any{"dataset": dsBoardList, "cursor": "3"})
	if h.up.lastQuery("/api/a-share-index/catalog/ths-index-list") != "tag=tszs" || cursorOf(t, res) != "" || str(rows[0]["category"]) != "style" {
		t.Fatalf("最后一页应为特色指数：%s", res)
	}
	h.fetch(map[string]any{"dataset": dsBoardList, "params": map[string]string{"category": "industry"}})
	if h.up.lastQuery("/api/a-share-index/catalog/ths-index-list") != "tag=industry" {
		t.Fatal("按类别取板块")
	}
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsBoardList, "params": map[string]string{"category": "x"}}), mtplugin.CodeInvalidParams)

	_, rows = h.fetch(map[string]any{"dataset": dsBoardMember, "params": map[string]string{"boardId": "886042.ti"}})
	if h.up.lastQuery("/api/a-share-index/constituents/ths-stock-list") != "thscode=886042.TI" {
		t.Fatal("板块代码应规范成大写")
	}
	if len(rows) != 2 || str(rows[1]["code"]) != "000858" || str(rows[1]["boardId"]) != "886042.TI" || str(rows[1]["name"]) != "五粮液" {
		t.Fatalf("板块成分映射错误：%v", rows)
	}
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsBoardMember}), mtplugin.CodeInvalidParams)
}

func TestFinancials(t *testing.T) {
	h := newHarness(t, day("2026-12-17 10:00"))
	h.initWithKey()
	res, rows := h.fetch(map[string]any{"dataset": dsFinancials, "params": map[string]string{"codes": "600519,000858"}})
	for _, p := range []string{"/api/a-share/financials/income-statements-batch", "/api/a-share/financials/balance-sheets-batch", "/api/a-share/financials/cash-flow-statements-batch"} {
		q, _ := url.ParseQuery(h.up.lastQuery(p))
		if q.Get("thscodes") != "600519.SH,000858.SZ" || q.Get("period") != "annual" || q.Get("limit") != "4" {
			t.Fatalf("%s 参数错误：%v", p, q)
		}
	}
	if len(rows) != 1 || cursorOf(t, res) != "" {
		t.Fatalf("三张表应按（代码，报告期）合并成一行，000858 是合法空组：%v", rows)
	}
	r := rows[0]
	if str(r["code"]) != "600519" || str(r["periodEnd"]) != "2024-12-31" || str(r["period"]) != "annual" || num(r["fiscalYear"]) != 2024 ||
		str(r["fiscalPeriod"]) != "FY" || str(r["reportDate"]) != "2024-12-31" || num(r["revenue"]) != 174144000000 || num(r["basicEps"]) != 68.5 ||
		num(r["interestExpense"]) != 0 || num(r["totalAssets"]) != 250000000000 || num(r["equity"]) != 190000000000 ||
		num(r["operatingCashFlow"]) != 92000000000 || num(r["investingCashFlow"]) != -3000000000 || num(r["netCashChange"]) != 24000000000 {
		t.Fatalf("财报映射错误：%v", r)
	}

	codes := "600000,600001,600002,600003,600004,600005,600006,600007,600008,600009,600010,600011"
	res, _ = h.fetch(map[string]any{"dataset": dsFinancials, "from": "2020-01-01", "to": "2024-12-31", "params": map[string]string{"codes": codes, "period": "quarterly"}})
	q, _ := url.ParseQuery(h.up.lastQuery("/api/a-share/financials/income-statements-batch"))
	if len(strings.Split(q.Get("thscodes"), ",")) != 10 || q.Get("start") == "" || q.Get("end") == "" || q.Has("limit") || q.Get("period") != "quarterly" || cursorOf(t, res) != "10" {
		t.Fatalf("超过 10 个代码应分页，区间模式不带 limit：%v %s", q, res)
	}
	h.fetch(map[string]any{"dataset": dsFinancials, "cursor": "10", "params": map[string]string{"codes": codes}})
	if q, _ := url.ParseQuery(h.up.lastQuery("/api/a-share/financials/income-statements-batch")); q.Get("thscodes") != "600010.SH,600011.SH" {
		t.Fatalf("第二页代码：%v", q)
	}
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsFinancials, "from": "2020-01-01", "params": map[string]string{"codes": "600519"}}), mtplugin.CodeInvalidParams)
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsFinancials, "params": map[string]string{"codes": "600519", "period": "monthly"}}), mtplugin.CodeInvalidParams)

	_, rows = h.fetch(map[string]any{"dataset": dsIndicators, "params": map[string]string{"code": "300033", "report": "2025-1"}})
	r = rows[0]
	if str(r["code"]) != "300033" || str(r["periodEnd"]) != "2025-03-31" || num(r["totalAssetsGrowth"]) != -16.0031 || num(r["grossMargin"]) != 89.12 {
		t.Fatalf("财务指标映射错误：%v", r)
	}
	if _, has := r["interestCoverage"]; has {
		t.Fatal("指标值为 null 时不能补 0")
	}
	h.fetch(map[string]any{"dataset": dsIndicators, "date": "2024-12-31", "params": map[string]string{"code": "300033"}})
	if q, _ := url.ParseQuery(h.up.lastQuery("/api/a-share/financials/indicators")); q.Get("report") != "2024-4" || q.Get("thscode") != "300033.SZ" {
		t.Fatalf("季末日期应换算成报告期：%v", q)
	}
	h.wantErr(h.call("dataset.fetch", map[string]any{"dataset": dsIndicators, "params": map[string]string{"code": "300033", "report": "2025-5"}}), mtplugin.CodeInvalidParams)
}

func TestCodeHelpers(t *testing.T) {
	for code, want := range map[string]string{
		"600519": "600519.SH", "688001": "688001.SH", "510300": "510300.SH", "900901": "900901.SH",
		"000001": "000001.SZ", "300033": "300033.SZ", "159915": "159915.SZ", "200002": "200002.SZ",
		"430047": "430047.BJ", "830799": "830799.BJ", "920001": "920001.BJ",
	} {
		if got, ok := thsCode(code); !ok || got != want {
			t.Errorf("%s → %s，期望 %s", code, got, want)
		}
	}
	if _, ok := thsCode("60051"); ok {
		t.Fatal("5 位代码应拒绝")
	}
	for _, in := range []string{"20250620", "2025-06-20", " 2025-06-20 "} {
		if d, ok := compactDate(in); !ok || d != "2025-06-20" {
			t.Fatalf("%q → %q", in, d)
		}
	}
	for _, in := range []string{"", "2025/06/20", "2025-6-20", "250620"} {
		if _, ok := compactDate(in); ok {
			t.Fatalf("%q 应拒绝", in)
		}
	}
	for in, want := range map[string]string{"2025-1": "2025-03-31", "2024-4": "2024-12-31"} {
		if got, ok := reportPeriodEnd(in); !ok || got != want {
			t.Fatalf("%s → %s", in, got)
		}
	}
	if _, ok := periodEndReport("2024-12-30"); ok {
		t.Fatal("非季末日期应拒绝")
	}
}
