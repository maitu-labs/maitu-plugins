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

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
)

// 数据集 ID 与行结构由宿主定义（sdk/schema/datasets.json），这里只按宿主的字段名填值：
// 上游是 null 的字段直接不写（宿主按“缺失”处理，不补 0）；宿主必填字段（代码、日期等）拿不到的行整行丢掉，
// 免得一行坏数据让宿主拒绝整页。
const (
	dsLimitUp     = "cn.limit_up_pool"
	dsLimitDown   = "cn.limit_down_pool"
	dsLimitBreak  = "cn.limit_break_pool"
	dsLadder      = "cn.limit_ladder"
	dsStats       = "cn.limit_stats"
	dsAnomaly     = "cn.anomaly_reason"
	dsBoardList   = "cn.board_list"
	dsBoardMember = "cn.board_members"
	dsFinancials  = "cn.financials"
	dsIndicators  = "cn.financial_indicators"
)

const (
	poolPageSize     = 200 // 涨跌停池单页上限（接口允许 1..200）
	anomalyMaxRows   = 5000
	boardMemberRows  = 20000
	financialsCodes  = 10 // 财报批量接口单次最多 10 个代码
	anomalyCodesMax  = 50 // 按股票查当日异动单次最多 50 个代码
	anomalyRangeDays = 3  // 区间异动按 3 天一段（文档建议 1–3 天）
)

type datasetInfo struct {
	ID      string `json:"id"`
	History string `json:"history"`
}

type datasetListResult struct {
	Datasets []datasetInfo `json:"datasets"`
}

type fetchReq struct {
	Dataset string            `json:"dataset"`
	Date    string            `json:"date,omitempty"`
	From    string            `json:"from,omitempty"`
	To      string            `json:"to,omitempty"`
	Cursor  string            `json:"cursor,omitempty"`
	Params  map[string]string `json:"params,omitempty"`
}

type row map[string]any

type fetchResult struct {
	Rows       []row  `json:"rows"`
	NextCursor string `json:"nextCursor,omitempty"`
	AsOf       int64  `json:"asOf,omitempty"`
}

type datasetDef struct {
	history string
	fetch   func(ctx context.Context, c *client, req fetchReq) (fetchResult, error)
}

func datasetDefs() map[string]datasetDef {
	return map[string]datasetDef{
		dsLimitUp:     {"date", poolFetcher(dsLimitUp, "/api/a-share/special-data/limit-up-pool")},
		dsLimitDown:   {"date", poolFetcher(dsLimitDown, "/api/a-share/special-data/limit-down-pool")},
		dsLimitBreak:  {"date", poolFetcher(dsLimitBreak, "/api/a-share/special-data/limit-break-pool")},
		dsLadder:      {"date", fetchLadder},
		dsStats:       {"date", fetchStats},
		dsAnomaly:     {"range", fetchAnomaly},
		dsBoardList:   {"none", fetchBoardList},
		dsBoardMember: {"none", fetchBoardMembers},
		dsFinancials:  {"range", fetchFinancials},
		dsIndicators:  {"none", fetchIndicators},
	}
}

func datasetList() datasetListResult {
	defs := datasetDefs()
	out := make([]datasetInfo, 0, len(defs))
	for id, d := range defs {
		out = append(out, datasetInfo{ID: id, History: d.history})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return datasetListResult{Datasets: out}
}

// ---- 行字段工具 ----

func (r row) num(k string, v *float64) {
	if v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) {
		r[k] = *v
	}
}

func (r row) int(k string, v *int64) {
	if v != nil {
		r[k] = *v
	}
}

func (r row) str(k string, v *string) {
	if v != nil {
		if s := strings.TrimSpace(*v); s != "" {
			r[k] = s
		}
	}
}

func (r row) boolean(k string, v *bool) {
	if v != nil {
		r[k] = *v
	}
}

func (r row) time(k string, v *string) {
	if s, ok := hhmm(v); ok {
		r[k] = s
	}
}

func emptyResult() fetchResult { return fetchResult{Rows: []row{}} }

func asOf(ts *int64) int64 {
	if ts == nil || *ts < 0 {
		return 0
	}
	return *ts
}

func today(c *client) string { return c.now().In(shanghai).Format(time.DateOnly) }

// reqDate 返回请求的单日（省略时为上海时间今天）。
func reqDate(c *client, req fetchReq) (string, time.Time, error) {
	d := req.Date
	if d == "" {
		d = today(c)
	}
	t, ok := parseDate(d)
	if !ok {
		return "", time.Time{}, mtplugin.InvalidParams("date 格式应为 YYYY-MM-DD")
	}
	return d, t, nil
}

func pageCursor(cursor string) (int, error) {
	if cursor == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 1 || n > 10000 {
		return 0, mtplugin.InvalidParams("cursor 不合法")
	}
	return n, nil
}

func offsetCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 0 {
		return 0, mtplugin.InvalidParams("cursor 不合法")
	}
	return n, nil
}

// ---- 涨停池 / 跌停池 / 炸板池 ----

type pagination struct {
	Total int `json:"total"`
	Pages int `json:"pages"`
	Size  int `json:"size"`
	Page  int `json:"page"`
}

type poolItem struct {
	Thscode          *string  `json:"thscode"`
	Ticker           *string  `json:"ticker"`
	Name             *string  `json:"name"`
	IsST             *bool    `json:"is_st"`
	IsNew            *bool    `json:"is_new"`
	LastPrice        *float64 `json:"last_price"`
	ChangePct        *float64 `json:"price_change_ratio_pct"`
	LimitUpTime      *string  `json:"limit_up_time"`
	LimitUpReason    *string  `json:"limit_up_reason"`
	ContinueDayText  *string  `json:"continue_day_text"`
	ContinueDayCnt   *int64   `json:"continue_day_cnt"`
	SealMoney        *float64 `json:"seal_money"`
	MaxSealMoney     *float64 `json:"max_seal_money"`
	FirstLimitTime   *string  `json:"first_limit_time"`
	LastLimitTime    *string  `json:"last_limit_time"`
	TurnoverRatioPct *float64 `json:"turnover_ratio_pct"`
	OpenTimes        *int64   `json:"open_times"`
	Turnover         *float64 `json:"turnover"` // 成交额（元），对应宿主的 amount
}

type poolData struct {
	Timestamp  *int64     `json:"timestamp"`
	Pagination pagination `json:"pagination"`
	Item       []poolItem `json:"item"`
}

func poolFetcher(id, path string) func(ctx context.Context, c *client, req fetchReq) (fetchResult, error) {
	return func(ctx context.Context, c *client, req fetchReq) (fetchResult, error) {
		date, day, err := reqDate(c, req)
		if err != nil {
			return fetchResult{}, err
		}
		page, err := pageCursor(req.Cursor)
		if err != nil {
			return fetchResult{}, err
		}
		q := url.Values{}
		q.Set("date_ms", strconv.FormatInt(dayMs(day), 10)) // 始终显式传日期：省略时上游回退到服务端当天
		q.Set("page", strconv.Itoa(page))
		q.Set("size", strconv.Itoa(poolPageSize))
		var data poolData
		if err := c.get(ctx, path, q, id, &data); err != nil {
			return fetchResult{}, err
		}
		res := fetchResult{Rows: make([]row, 0, len(data.Item)), AsOf: asOf(data.Timestamp)}
		for _, it := range data.Item {
			code, ok := code6(it.Ticker, it.Thscode)
			if !ok {
				continue
			}
			r := row{"date": date, "code": code}
			r.str("name", it.Name)
			r.str("reason", it.LimitUpReason)
			if it.LimitUpTime != nil {
				r.time("firstTime", it.LimitUpTime)
			} else {
				r.time("firstTime", it.FirstLimitTime)
			}
			r.time("lastTime", it.LastLimitTime)
			r.num("sealAmount", it.SealMoney)
			r.num("maxSealAmount", it.MaxSealMoney)
			r.str("boardText", it.ContinueDayText)
			r.int("boardCount", it.ContinueDayCnt)
			r.int("openCount", it.OpenTimes)
			r.num("changePct", it.ChangePct)
			r.num("price", it.LastPrice)
			r.num("amount", it.Turnover)
			r.num("turnover", it.TurnoverRatioPct)
			r.boolean("isSt", it.IsST)
			r.boolean("isNew", it.IsNew)
			res.Rows = append(res.Rows, r)
		}
		if data.Pagination.Pages > page && len(data.Item) > 0 {
			res.NextCursor = strconv.Itoa(page + 1)
		}
		return res, nil
	}
}

// ---- 连板天梯（上游固定返回近 30 个交易日）----

type ladderStock struct {
	Thscode     *string `json:"thscode"`
	Ticker      *string `json:"ticker"`
	Name        *string `json:"name"`
	BoardNum    *int64  `json:"board_num"`
	SealNextDay *bool   `json:"seal_nextday"`
}

type ladderData struct {
	Timestamp *int64 `json:"timestamp"`
	Item      []struct {
		Date   string                   `json:"date"`
		Boards map[string][]ladderStock `json:"boards"`
	} `json:"item"`
}

// 板位键对应的连板数（board_num 缺失时兜底；seven_over 记为 7）。
var ladderLevels = []struct {
	key   string
	level int64
}{{"two_board", 2}, {"three_board", 3}, {"four_board", 4}, {"five_board", 5}, {"six_board", 6}, {"seven_over", 7}}

func fetchLadder(ctx context.Context, c *client, req fetchReq) (fetchResult, error) {
	for _, d := range []string{req.Date, req.From, req.To} {
		if _, ok := parseDate(d); d != "" && !ok {
			return fetchResult{}, mtplugin.InvalidParams("日期格式应为 YYYY-MM-DD")
		}
	}
	var data ladderData
	if err := c.get(ctx, "/api/a-share/special-data/limit-up-ladder", nil, dsLadder, &data); err != nil {
		return fetchResult{}, err
	}
	res := fetchResult{Rows: []row{}, AsOf: asOf(data.Timestamp)}
	for _, day := range data.Item {
		date, ok := compactDate(day.Date)
		if !ok || (req.Date != "" && date != req.Date) || (req.From != "" && date < req.From) || (req.To != "" && date > req.To) {
			continue
		}
		for _, lv := range ladderLevels {
			for _, s := range day.Boards[lv.key] {
				code, ok := code6(s.Ticker, s.Thscode)
				if !ok {
					continue
				}
				n := lv.level
				if s.BoardNum != nil && *s.BoardNum > 0 {
					n = *s.BoardNum
				}
				r := row{"date": date, "boardCount": n, "code": code}
				r.str("name", s.Name)
				r.boolean("sealNextDay", s.SealNextDay)
				res.Rows = append(res.Rows, r)
			}
		}
	}
	if len(res.Rows) == 0 && req.Date != "" {
		// T3 实测（2026-12-18）：真 Key 下当天和前一天的天梯都解析出 0 行，原因要看上游实际给了哪些日期（只记日期，不记内容）。
		var dates []string
		for _, day := range data.Item {
			dates = append(dates, clip(strings.TrimSpace(day.Date), 12))
		}
		if len(dates) > 6 {
			dates = append(dates[:3], append([]string{"…"}, dates[len(dates)-3:]...)...)
		}
		logf("连板天梯：上游给了 %d 天（%s），没有 %s 的数据", len(data.Item), strings.Join(dates, ","), req.Date)
	}
	return res, nil
}

// ---- 涨停强度与晋级统计 ----

type statsData struct {
	Timestamp      *int64   `json:"timestamp"`
	TradeDate      *string  `json:"trade_date"`
	SealRate       *float64 `json:"seal_rate"`
	OpenCount      *int64   `json:"open_stock_count"`
	LimitUpCount   *int64   `json:"limit_up_stock_count"`
	TouchedLimitUp *int64   `json:"touched_limit_up_stock_count"`
	PageBoards     []struct {
		Level         string   `json:"board_level"`
		StockCount    *int64   `json:"stock_count"`
		PromotionRate *float64 `json:"promotion_rate"`
	} `json:"page_boards"`
	ExactBoards []struct {
		BoardNum   *int64 `json:"board_num"`
		StockCount *int64 `json:"stock_count"`
	} `json:"exact_boards"`
}

func fetchStats(ctx context.Context, c *client, req fetchReq) (fetchResult, error) {
	q := url.Values{}
	if req.Date != "" {
		if _, ok := parseDate(req.Date); !ok {
			return fetchResult{}, mtplugin.InvalidParams("date 格式应为 YYYY-MM-DD")
		}
		q.Set("date", req.Date)
	}
	var data statsData
	if err := c.get(ctx, "/api/a-share/special-data/limit-up-statistics", q, dsStats, &data); err != nil {
		return fetchResult{}, err
	}
	date := ""
	if data.TradeDate != nil {
		date = strings.TrimSpace(*data.TradeDate)
	}
	if _, ok := parseDate(date); !ok || (req.Date != "" && date != req.Date) {
		// 上游对非交易日回退到最近交易日：日期对不上就不返回，免得把别的交易日记到请求的日期上。
		return fetchResult{Rows: []row{}, AsOf: asOf(data.Timestamp)}, nil
	}
	r := row{"date": date}
	r.int("limitUp", data.LimitUpCount)
	r.int("limitBreak", data.OpenCount)
	r.num("sealRate", data.SealRate)
	r.int("touchedLimitUp", data.TouchedLimitUp)
	var maxBoard int64
	for _, b := range data.ExactBoards {
		if b.BoardNum != nil && b.StockCount != nil && *b.StockCount > 0 && *b.BoardNum > maxBoard {
			maxBoard = *b.BoardNum
		}
	}
	promo := map[string]string{"two": "promotion2", "three": "promotion3", "four": "promotion4", "five_plus": "promotion5Plus"}
	for _, b := range data.PageBoards {
		if k, ok := promo[b.Level]; ok {
			r.num(k, b.PromotionRate)
		}
		if b.Level == "one" && maxBoard == 0 && b.StockCount != nil && *b.StockCount > 0 {
			maxBoard = 1
		}
	}
	if maxBoard > 0 {
		r["maxBoard"] = maxBoard
	}
	return fetchResult{Rows: []row{r}, AsOf: asOf(data.Timestamp)}, nil
}

// ---- 异动原因 ----

type anomalyItem struct {
	StockName       *string  `json:"stock_name"`
	AnalysisContent *string  `json:"analysis_content"`
	KeywordList     []string `json:"keyword_list"`
	Thscode         *string  `json:"thscode"`
	TagName         *string  `json:"tag_name"`
}

type anomalyData struct {
	Timestamp *int64        `json:"timestamp"`
	Item      []anomalyItem `json:"item"`
}

type anomalyRangeItem struct {
	AnalysisID      *string  `json:"analysis_id"`
	AnalysisContent *string  `json:"analysis_content"`
	KeyWordList     []string `json:"key_word_list"`
	TagName         *string  `json:"tag_name"`
	CreateTime      *int64   `json:"create_time"`
	LastAnomalyTime *int64   `json:"last_anomaly_time"`
}

type anomalyRangeData struct {
	Items        []anomalyRangeItem `json:"items"`
	WasTruncated bool               `json:"was_truncated"`
}

func keywords(list []string) *string {
	var parts []string
	for _, k := range list {
		if k = strings.TrimSpace(k); k != "" {
			parts = append(parts, k)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	s := strings.Join(parts, "、")
	return &s
}

func blank(s *string) bool { return s == nil || strings.TrimSpace(*s) == "" }

// fetchAnomaly 有三种取法：
//   - params.code（6 位）+ from/to（或 date）：个股区间，走 /api/news/anomaly/analysis，按 3 天一段用 cursor 翻页；
//   - params.codes（逗号分隔，最多 50 个）：这些股票当天的异动；
//   - 其余：当天全市场（params.tags 可按标签过滤）。上游全市场只有“当天”接口，过去日期不带 code 时返回 -32004。
func fetchAnomaly(ctx context.Context, c *client, req fetchReq) (fetchResult, error) {
	if code := strings.TrimSpace(req.Params["code"]); code != "" {
		return fetchAnomalyRange(ctx, c, req, code)
	}
	if req.From != "" || req.To != "" || (req.Date != "" && req.Date != today(c)) {
		return fetchResult{}, mtplugin.NewError(mtplugin.CodeUnsupported, "同花顺全市场异动原因只能查当天；历史异动请带 params.code 按个股查区间", nil)
	}
	var data anomalyData
	q := url.Values{}
	path := "/api/a-share/special-data/anomaly-analysis-list"
	if s := strings.TrimSpace(req.Params["codes"]); s != "" {
		codes, ok := parseCodes(s)
		if !ok || len(codes) > anomalyCodesMax {
			return fetchResult{}, mtplugin.InvalidParams(fmt.Sprintf("params.codes 应为逗号分隔的 6 位代码，最多 %d 个", anomalyCodesMax))
		}
		ths := make([]string, len(codes))
		for i, code := range codes {
			ths[i], _ = thsCode(code)
		}
		q.Set("thscodes", strings.Join(ths, ","))
		path = "/api/a-share/special-data/anomaly-analysis-stock"
	} else if tags := strings.TrimSpace(req.Params["tags"]); tags != "" {
		q.Set("tag_codes", tags)
	}
	if err := c.get(ctx, path, q, dsAnomaly, &data); err != nil {
		return fetchResult{}, err
	}
	date := today(c)
	if data.Timestamp != nil && *data.Timestamp > 0 {
		date = msDate(*data.Timestamp)
	}
	res := fetchResult{Rows: []row{}, AsOf: asOf(data.Timestamp)}
	for _, it := range data.Item {
		code, ok := code6(nil, it.Thscode)
		if !ok || blank(it.AnalysisContent) {
			continue
		}
		r := row{"date": date, "code": code}
		r.str("name", it.StockName)
		r.str("tag", it.TagName)
		r.str("reason", it.AnalysisContent)
		r.str("keywords", keywords(it.KeywordList))
		res.Rows = append(res.Rows, r)
		if len(res.Rows) >= anomalyMaxRows {
			break
		}
	}
	return res, nil
}

func fetchAnomalyRange(ctx context.Context, c *client, req fetchReq, code string) (fetchResult, error) {
	ths, ok := thsCode(code)
	if !ok {
		return fetchResult{}, mtplugin.InvalidParams("params.code 应为 6 位代码")
	}
	from, to := req.From, req.To
	if from == "" {
		from = req.Date
	}
	if to == "" {
		to = req.Date
	}
	if from == "" {
		from = today(c)
	}
	if to == "" {
		to = today(c)
	}
	if req.Cursor != "" {
		from = req.Cursor
	}
	start, ok1 := parseDate(from)
	end, ok2 := parseDate(to)
	if !ok1 || !ok2 {
		return fetchResult{}, mtplugin.InvalidParams("日期格式应为 YYYY-MM-DD")
	}
	if start.After(end) {
		return emptyResult(), nil
	}
	if end.Sub(start) > 400*24*time.Hour {
		return fetchResult{}, mtplugin.InvalidParams("个股异动区间最长 400 天")
	}
	chunkEnd := start.AddDate(0, 0, anomalyRangeDays-1)
	if chunkEnd.After(end) {
		chunkEnd = end
	}
	q := url.Values{}
	q.Set("begin_date", start.Format(time.DateOnly))
	q.Set("end_date", chunkEnd.Format(time.DateOnly))
	q.Set("thscode", ths)
	var data anomalyRangeData
	if err := c.get(ctx, "/api/news/anomaly/analysis", q, dsAnomaly, &data); err != nil {
		return fetchResult{}, err
	}
	if data.WasTruncated {
		logf("个股异动 %s %s–%s 的结果被上游截断", code, q.Get("begin_date"), q.Get("end_date"))
	}
	res := emptyResult()
	for _, it := range data.Items {
		ts := it.CreateTime
		if ts == nil || *ts <= 0 {
			ts = it.LastAnomalyTime
		}
		if ts == nil || *ts <= 0 || blank(it.AnalysisContent) {
			continue
		}
		r := row{"date": msDate(*ts), "code": code, "time": msTime(*ts)}
		r.str("tag", it.TagName)
		r.str("reason", it.AnalysisContent)
		r.str("keywords", keywords(it.KeyWordList))
		r.str("sourceId", it.AnalysisID)
		res.Rows = append(res.Rows, r)
	}
	if next := chunkEnd.AddDate(0, 0, 1); !next.After(end) {
		res.NextCursor = next.Format(time.DateOnly)
	}
	return res, nil
}

// ---- 同花顺板块 ----

// 宿主的 category 与上游 tag 的对应关系（按这个顺序翻页）。
var boardTags = []struct{ category, tag string }{
	{"concept", "cn_concept"}, {"industry", "industry"}, {"region", "region"}, {"style", "tszs"},
}

type boardData struct {
	Timestamp *int64 `json:"timestamp"`
	Item      []struct {
		Thscode *string `json:"thscode"`
		Ticker  *string `json:"ticker"`
		Name    *string `json:"name"`
	} `json:"item"`
}

func fetchBoardList(ctx context.Context, c *client, req fetchReq) (fetchResult, error) {
	tags := boardTags
	if cat := strings.TrimSpace(req.Params["category"]); cat != "" {
		tags = nil
		for _, t := range boardTags {
			if t.category == cat {
				tags = append(tags, t)
			}
		}
		if len(tags) == 0 {
			return fetchResult{}, mtplugin.InvalidParams("params.category 只能是 concept / industry / region / style")
		}
	}
	idx, err := offsetCursor(req.Cursor)
	if err != nil || idx >= len(tags) {
		return fetchResult{}, mtplugin.InvalidParams("cursor 不合法")
	}
	t := tags[idx]
	var data boardData
	if err := c.get(ctx, "/api/a-share-index/catalog/ths-index-list", url.Values{"tag": {t.tag}}, dsBoardList, &data); err != nil {
		return fetchResult{}, err
	}
	res := fetchResult{Rows: []row{}, AsOf: asOf(data.Timestamp)}
	for _, it := range data.Item {
		if it.Thscode == nil || !boardIDRE.MatchString(strings.TrimSpace(*it.Thscode)) || blank(it.Name) {
			continue
		}
		r := row{"boardId": strings.TrimSpace(*it.Thscode), "category": t.category}
		r.str("name", it.Name)
		res.Rows = append(res.Rows, r)
	}
	if idx+1 < len(tags) {
		res.NextCursor = strconv.Itoa(idx + 1)
	}
	return res, nil
}

func fetchBoardMembers(ctx context.Context, c *client, req fetchReq) (fetchResult, error) {
	id := strings.ToUpper(strings.TrimSpace(req.Params["boardId"]))
	if !boardIDRE.MatchString(id) {
		return fetchResult{}, mtplugin.InvalidParams("params.boardId 应为同花顺板块代码，如 886042.TI")
	}
	offset, err := offsetCursor(req.Cursor)
	if err != nil {
		return fetchResult{}, err
	}
	var data boardData
	if err := c.get(ctx, "/api/a-share-index/constituents/ths-stock-list", url.Values{"thscode": {id}}, dsBoardMember, &data); err != nil {
		return fetchResult{}, err
	}
	res := fetchResult{Rows: []row{}, AsOf: asOf(data.Timestamp)}
	var all []row
	for _, it := range data.Item {
		code, ok := code6(it.Ticker, it.Thscode)
		if !ok {
			continue
		}
		r := row{"boardId": id, "code": code}
		r.str("name", it.Name)
		all = append(all, r)
	}
	if offset < len(all) {
		end := min(offset+boardMemberRows, len(all))
		res.Rows = all[offset:end]
		if end < len(all) {
			res.NextCursor = strconv.Itoa(end)
		}
	}
	return res, nil
}

// ---- 财务报表（三张表合并成一行：一个代码一个报告期）----

// stmtItem 是报表的一行：元数据与数值科目都按字段名取，数值保持原始精度（null 不出现）。
type stmtItem map[string]json.RawMessage

type statementGroup struct {
	Thscode *string    `json:"thscode"`
	Item    []stmtItem `json:"item"`
}

func rawStr(v json.RawMessage) *string {
	var s *string
	if json.Unmarshal(v, &s) != nil {
		return nil
	}
	return s
}

func rawInt(v json.RawMessage) *int64 {
	var f *float64
	if json.Unmarshal(v, &f) != nil || f == nil || *f != math.Trunc(*f) || math.Abs(*f) > 1<<53 {
		return nil
	}
	n := int64(*f)
	return &n
}

func rawNum(v json.RawMessage) *float64 {
	var f *float64
	if json.Unmarshal(v, &f) != nil {
		return nil
	}
	return f
}

// 三张表的科目：上游字段名 → 宿主字段名。
var statementFields = []struct {
	path   string
	fields [][2]string
}{
	{"/api/a-share/financials/income-statements-batch", [][2]string{
		{"operating_income", "revenue"}, {"operating_costs", "operatingCost"}, {"operating_expenses", "totalOperatingCost"},
		{"sales_fee", "sellingExpense"}, {"manage_fee", "adminExpense"}, {"research_and_development_expenses", "rdExpense"},
		{"operating_profit", "operatingProfit"}, {"interest_expenses", "interestExpense"}, {"profit_total", "totalProfit"},
		{"income_tax_expense", "incomeTax"}, {"net_profit", "netProfit"}, {"parent_holder_net_profit", "parentNetProfit"},
		{"basic_eps", "basicEps"},
	}},
	{"/api/a-share/financials/balance-sheets-batch", [][2]string{
		{"assets_total", "totalAssets"}, {"total_current_assets", "currentAssets"}, {"non_current_nets_total", "nonCurrentAssets"},
		{"cash", "cash"}, {"accounts_receivable", "accountsReceivable"}, {"total_debt", "totalLiabilities"},
		{"holder_equity_total", "equity"},
	}},
	{"/api/a-share/financials/cash-flow-statements-batch", [][2]string{
		{"act_cash_flow_net", "operatingCashFlow"}, {"invest_cash_flow_net", "investingCashFlow"},
		{"financing_cash_flow_net", "financingCashFlow"}, {"pay_fixed_assets_etc_cash", "capex"},
		{"pay_dividends_profits_interest_cash", "dividendInterestPaid"}, {"cash_equivalents_net_addition", "netCashChange"},
	}},
}

type statementsData struct {
	Item []statementGroup `json:"item"`
}

func fetchFinancials(ctx context.Context, c *client, req fetchReq) (fetchResult, error) {
	codes, ok := parseCodes(req.Params["codes"])
	if !ok {
		return fetchResult{}, mtplugin.InvalidParams("params.codes 应为逗号分隔的 6 位代码")
	}
	period := strings.TrimSpace(req.Params["period"])
	if period == "" {
		period = "annual"
	}
	if period != "annual" && period != "quarterly" {
		return fetchResult{}, mtplugin.InvalidParams("params.period 只能是 annual 或 quarterly")
	}
	offset, err := offsetCursor(req.Cursor)
	if err != nil {
		return fetchResult{}, err
	}
	if offset >= len(codes) {
		return emptyResult(), nil
	}
	page := codes[offset:min(offset+financialsCodes, len(codes))]
	q := url.Values{}
	ths := make([]string, len(page))
	for i, code := range page {
		ths[i], _ = thsCode(code)
	}
	q.Set("thscodes", strings.Join(ths, ","))
	q.Set("period", period)
	switch {
	case req.From != "" && req.To != "":
		from, ok1 := parseDate(req.From)
		to, ok2 := parseDate(req.To)
		if !ok1 || !ok2 || from.After(to) {
			return fetchResult{}, mtplugin.InvalidParams("from/to 应为 YYYY-MM-DD 且 from 不晚于 to")
		}
		if to.Sub(from) > 3660*24*time.Hour {
			return fetchResult{}, mtplugin.InvalidParams("财报区间最长 10 年")
		}
		q.Set("start", strconv.FormatInt(dayMs(from), 10))
		q.Set("end", strconv.FormatInt(dayMs(to), 10))
	case req.From != "" || req.To != "":
		return fetchResult{}, mtplugin.InvalidParams("from 与 to 要同时给出")
	default:
		limit := 4
		if s := strings.TrimSpace(req.Params["limit"]); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 || n > 20 {
				return fetchResult{}, mtplugin.InvalidParams("params.limit 范围 1–20")
			}
			limit = n
		}
		q.Set("limit", strconv.Itoa(limit))
	}
	type key struct {
		code string
		end  int64
	}
	rows := map[key]row{}
	var keys []key
	for _, st := range statementFields {
		var data statementsData
		if err := c.get(ctx, st.path, q, dsFinancials, &data); err != nil {
			if upstreamCode(err) == 3001 { // 这批代码全部无效：当作没有数据
				continue
			}
			return fetchResult{}, err
		}
		for _, g := range data.Item {
			for _, it := range g.Item {
				code, ok := code6(rawStr(it["ticker"]), rawStr(it["thscode"]))
				end := rawInt(it["period_end_ms"])
				if !ok || end == nil || *end <= 0 {
					continue
				}
				k := key{code, *end}
				r := rows[k]
				if r == nil {
					r = row{"code": code, "periodEnd": msDate(*end)}
					r.str("period", rawStr(it["period"]))
					r.int("fiscalYear", rawInt(it["fiscal_year"]))
					r.str("fiscalPeriod", rawStr(it["fiscal_period"]))
					if rd := rawInt(it["report_date_ms"]); rd != nil && *rd > 0 {
						r["reportDate"] = msDate(*rd)
					}
					rows[k] = r
					keys = append(keys, k)
				}
				for _, f := range st.fields {
					r.num(f[1], rawNum(it[f[0]]))
				}
			}
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].code != keys[j].code {
			return keys[i].code < keys[j].code
		}
		return keys[i].end > keys[j].end
	})
	res := fetchResult{Rows: make([]row, 0, len(keys))}
	for _, k := range keys {
		res.Rows = append(res.Rows, rows[k])
	}
	if end := offset + len(page); end < len(codes) {
		res.NextCursor = strconv.Itoa(end)
	}
	return res, nil
}

// ---- 财务指标 ----

var indicatorFields = map[string]string{
	"total_assets_growth_ratio":             "totalAssetsGrowth",
	"net_profit_yoy_growth_ratio":           "netProfitYoy",
	"operating_income_yoy_growth_ratio":     "revenueYoy",
	"operating_profit_yoy_growth_ratio":     "operatingProfitYoy",
	"sale_gross_margin":                     "grossMargin",
	"sale_net_interest_ratio":               "netMargin",
	"total_assets_net_ratio":                "roa",
	"index_deduct_weighted_avg_roe":         "roeDeducted",
	"index_weighted_avg_roe":                "roe",
	"current_ratio":                         "currentRatio",
	"quick_ratio":                           "quickRatio",
	"assets_debt_ratio":                     "debtRatio",
	"cash_ratio":                            "cashRatio",
	"earned_interest_multiple":              "interestCoverage",
	"long_term_debt_equity_ratio":           "longTermDebtEquity",
	"total_assets_turnover_ratio":           "totalAssetTurnover",
	"inventory_turnover_ratio":              "inventoryTurnover",
	"current_assets_turnover_ratio":         "currentAssetTurnover",
	"receive_account_turnover_ratio":        "receivableTurnover",
	"cash_operating_index":                  "cashOperatingIndex",
	"operating_cash_flow_net_divide_income": "salesCashRatio",
	"net_profit_cash_content":               "profitCashContent",
	"operating_cash_net_yoy_growth_ratio":   "operatingCashGrowth",
	"cash_meet_invest_ratio":                "cashInvestRatio",
}

type indicatorsData struct {
	Thscode   *string `json:"thscode"`
	Report    *string `json:"report"`
	Abilities []struct {
		Ability    string `json:"ability"`
		Indicators []struct {
			IndexID string  `json:"index_id"`
			Value   *string `json:"value"`
		} `json:"indicators"`
	} `json:"abilities"`
}

// fetchIndicators 按 params.code + params.report（如 2025-1）取一期；也接受 date 为季末日期代替 report。
func fetchIndicators(ctx context.Context, c *client, req fetchReq) (fetchResult, error) {
	code := strings.TrimSpace(req.Params["code"])
	ths, ok := thsCode(code)
	if !ok {
		return fetchResult{}, mtplugin.InvalidParams("params.code 应为 6 位代码")
	}
	report := strings.TrimSpace(req.Params["report"])
	if report == "" && req.Date != "" {
		report, _ = periodEndReport(req.Date)
	}
	periodEnd, ok := reportPeriodEnd(report)
	if !ok {
		return fetchResult{}, mtplugin.InvalidParams("params.report 应为 yyyy-1 / yyyy-2 / yyyy-3 / yyyy-4，或用季末日期作 date")
	}
	var data indicatorsData
	if err := c.get(ctx, "/api/a-share/financials/indicators", url.Values{"thscode": {ths}, "report": {report}}, dsIndicators, &data); err != nil {
		return fetchResult{}, err
	}
	r := row{"code": code, "periodEnd": periodEnd}
	for _, a := range data.Abilities {
		for _, ind := range a.Indicators {
			k, ok := indicatorFields[ind.IndexID]
			if !ok || ind.Value == nil {
				continue
			}
			v, err := strconv.ParseFloat(strings.TrimSpace(*ind.Value), 64)
			if err != nil {
				continue
			}
			r.num(k, &v)
		}
	}
	if len(r) == 2 {
		return emptyResult(), nil // 这一期一个指标都没有：不返回只有代码和日期的空行
	}
	return fetchResult{Rows: []row{r}}, nil
}
