package main

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 标的清单：纳斯达克官方目录 nasdaqlisted.txt / otherlisted.txt（官方、免费、每日更新，有英文名、交易所、是否 ETF、
// 是否测试证券，没有中文名），每天最多拉一次。中文名靠腾讯批量报价补：常用的一批（指数、主要 ETF、中概股、大盘股）
// 在第一次取清单时批量补，其余的在报价、搜索时顺带记下。

const (
	listPageSize = 5000
	dirTTL       = 12 * time.Hour
)

type security struct {
	Symbol   string `json:"symbol"`
	Exchange string `json:"exchange,omitempty"`
	NameCn   string `json:"nameCn,omitempty"`
	NameEn   string `json:"nameEn,omitempty"`
	Type     string `json:"type"`
	Currency string `json:"currency,omitempty"`
	Lot      int    `json:"lot,omitempty"`
	Delisted bool   `json:"delisted,omitempty"`
}

// popularSymbols 是第一次取清单时批量补中文名的常用标的（腾讯两次批量请求）。
var popularSymbols = []string{
	"SPX", "NDX", "DJI", "IXIC",
	"QQQ", "SPY", "DIA", "IWM", "VOO", "VTI", "SOXX", "SMH", "XLK", "TQQQ", "SQQQ", "ARKK", "TLT", "GLD",
	"KWEB", "FXI", "MCHI", "ASHR", "CQQQ", "YINN",
	"BABA", "PDD", "JD", "BIDU", "NIO", "XPEV", "LI", "BILI", "NTES", "TCOM", "TME", "ZTO", "YUMC", "BEKE",
	"IQ", "FUTU", "TAL", "EDU", "VIPS", "HTHT", "WB", "LU", "QFIN", "ATHM", "MNSO", "ZK",
	"AAPL", "MSFT", "NVDA", "AMZN", "GOOGL", "GOOG", "META", "TSLA", "AVGO", "BRK.B", "TSM", "ASML", "JPM",
	"V", "MA", "NFLX", "AMD", "INTC", "QCOM", "MU", "ARM", "ORCL", "CRM", "ADBE", "PLTR", "COIN", "MSTR",
	"COST", "WMT", "LLY", "UNH", "XOM", "KO", "PEP", "MCD", "DIS", "NKE", "SBUX", "BA",
}

// otherlisted.txt 的交易所代码。
var otherExchanges = map[string]struct {
	name  string
	venue venue
}{
	"N": {"NYSE", venueNYSE},
	"A": {"NYSE American", venueOther},
	"P": {"NYSE Arca", venueOther},
	"Z": {"Cboe BZX", venueOther},
	"V": {"IEX", venueOther},
	"M": {"NYSE Texas", venueOther},
}

type dirEntry struct {
	security
	venue venue
}

// parseNasdaqListed 解析 nasdaqlisted.txt：Symbol|Security Name|Market Category|Test Issue|Financial Status|Round Lot Size|ETF|NextShares
func parseNasdaqListed(text string) []dirEntry {
	var out []dirEntry
	for _, line := range dirLines(text, "Symbol|") {
		f := strings.Split(line, "|")
		if len(f) < 7 || f[3] == "Y" {
			continue
		}
		if e, ok := makeEntry(f[0], f[1], f[6] == "Y", "NASDAQ", venueNasdaq); ok {
			out = append(out, e)
		}
	}
	return out
}

// parseOtherListed 解析 otherlisted.txt：ACT Symbol|Security Name|Exchange|CQS Symbol|ETF|Round Lot Size|Test Issue|NASDAQ Symbol
func parseOtherListed(text string) []dirEntry {
	var out []dirEntry
	for _, line := range dirLines(text, "ACT Symbol|") {
		f := strings.Split(line, "|")
		if len(f) < 7 || f[6] == "Y" {
			continue
		}
		ex, ok := otherExchanges[f[2]]
		if !ok {
			continue
		}
		if e, ok := makeEntry(f[0], f[1], f[4] == "Y", ex.name, ex.venue); ok {
			out = append(out, e)
		}
	}
	return out
}

func dirLines(text, header string) []string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, header) || strings.HasPrefix(line, "File Creation Time") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// makeEntry 按名称分类，并去掉权证、权利、单位（这些在搜索里只会添乱）与优先股（ACT 代码带 $，宿主代码不允许）。
func makeEntry(sym, name string, etf bool, exchange string, v venue) (dirEntry, bool) {
	sym = strings.TrimSpace(sym)
	if strings.ContainsAny(sym, "$+=") || normalizeSymbol(sym) == "" || len(sym) > 12 {
		return dirEntry{}, false
	}
	lower := " " + strings.ToLower(name) + " "
	for _, w := range []string{" warrant", " right ", " rights ", " rights,", " unit ", " units ", " units,", " subunit"} {
		if strings.Contains(lower, w) {
			return dirEntry{}, false
		}
	}
	typ := "stock"
	switch {
	case etf:
		typ = "etf"
	case strings.Contains(lower, "american depositary") || strings.Contains(lower, " ads "):
		typ = "adr"
	case strings.Contains(lower, "preferred") || strings.Contains(lower, " notes ") || strings.Contains(lower, " notes,") ||
		strings.Contains(lower, "debenture") || strings.Contains(lower, "depositary shares"):
		typ = "other"
	case strings.Contains(lower, " fund"):
		typ = "fund" // 封闭式基金等；名字带 Trust 的多是 REIT 或银行（Northern Trust），按股票算
	}
	return dirEntry{security: security{
		Symbol: sym, Exchange: exchange, NameEn: shortEnName(name), Type: typ, Currency: "USD", Lot: 1,
	}, venue: v}, true
}

// shortEnName 去掉“ - Common Stock”“ Common Stock”“ Ordinary Shares”这类后缀，保留公司名。
func shortEnName(name string) string {
	name = strings.TrimSpace(name)
	if i := strings.Index(name, " - "); i > 0 {
		name = name[:i]
	}
	for _, cut := range []string{" American Depositary", " American depositary", " Sponsored ADR", " ADS,", " Depositary Shares"} {
		if i := strings.Index(name, cut); i > 0 {
			name = name[:i]
		}
	}
	for _, suf := range []string{" Common Stock", " Class A Common Stock", " Ordinary Shares", " Class A Ordinary Shares", " Common Shares"} {
		name = strings.TrimSuffix(name, suf)
	}
	r := []rune(strings.TrimSpace(name))
	if len(r) > 200 {
		r = r[:200]
	}
	return string(r)
}

// names 缓存中英文名（来自腾讯、东财、Yahoo、smartbox），进程内有效。
type names struct {
	mu sync.Mutex
	cn map[string]string
	en map[string]string
}

func (n *names) learnCn(sym, name string) {
	name = strings.TrimSpace(name)
	if sym == "" || name == "" || !strings.ContainsFunc(name, func(r rune) bool { return r >= 0x4E00 && r <= 0x9FFF }) {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cn == nil {
		n.cn = map[string]string{}
	}
	if len([]rune(name)) > 100 {
		name = string([]rune(name)[:100])
	}
	n.cn[sym] = name
}

func (n *names) learnEn(sym, name string) {
	name = strings.TrimSpace(name)
	if sym == "" || name == "" {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.en == nil {
		n.en = map[string]string{}
	}
	if _, ok := n.en[sym]; !ok {
		n.en[sym] = shortEnName(name)
	}
}

func (n *names) get(sym string) (cn, en string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cn[sym], n.en[sym]
}

// directory 是缓存的官方目录（含主要指数）。
type directory struct {
	loading sync.Mutex // 同时来的请求只下载一次目录
	mu      sync.Mutex
	entries []dirEntry
	bySym   map[string]int
	loaded  time.Time
	warmed  bool // 常用标的的中文名补过没有
}

func indexEntries() []dirEntry {
	out := make([]dirEntry, 0, len(usIndices))
	for _, ix := range usIndices {
		out = append(out, dirEntry{security: security{Symbol: ix.Symbol, Exchange: "INDEX", NameCn: ix.NameCn, NameEn: ix.NameEn, Type: "index", Currency: "USD"}})
	}
	return out
}

// loadDirectory 返回目录（过期才重新拉取；拉取失败时继续用旧的）。
func (s *service) loadDirectory(ctx context.Context) ([]dirEntry, error) {
	s.dir.loading.Lock()
	defer s.dir.loading.Unlock()
	s.dir.mu.Lock()
	fresh := s.dir.entries != nil && s.f.now().Sub(s.dir.loaded) < dirTTL
	entries := s.dir.entries
	s.dir.mu.Unlock()
	if fresh {
		return entries, nil
	}
	nl, err1 := s.f.get(ctx, s.nasdaq, "/dynamic/SymDir/nasdaqlisted.txt")
	var ol []byte
	var err2 error
	if err1 == nil {
		ol, err2 = s.f.get(ctx, s.nasdaq, "/dynamic/SymDir/otherlisted.txt")
	}
	if err1 != nil || err2 != nil {
		if entries != nil {
			return entries, nil
		}
		return nil, asRPCError("纳斯达克官方目录", firstErr(err1, err2))
	}
	all := append(indexEntries(), parseNasdaqListed(string(nl))...)
	all = append(all, parseOtherListed(string(ol))...)
	if len(all) < 1000 {
		s.f.markBad(s.nasdaq)
		if entries != nil {
			return entries, nil
		}
		return nil, asRPCError("纳斯达克官方目录", fmt.Errorf("只解析出 %d 条，格式可能变了", len(all)))
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Symbol < all[j].Symbol })
	by := make(map[string]int, len(all))
	dedup := all[:0]
	for _, e := range all {
		if _, dup := by[e.Symbol]; dup {
			continue
		}
		by[e.Symbol] = len(dedup)
		dedup = append(dedup, e)
		s.venues.learn(e.Symbol, e.venue)
	}
	s.dir.mu.Lock()
	s.dir.entries, s.dir.bySym, s.dir.loaded = dedup, by, s.f.now()
	s.dir.mu.Unlock()
	return dedup, nil
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// warmNames 第一次取清单时，用腾讯批量报价给常用标的补中文名（失败不影响清单）。
func (s *service) warmNames(ctx context.Context) {
	s.dir.mu.Lock()
	done := s.dir.warmed
	s.dir.warmed = true
	s.dir.mu.Unlock()
	if done {
		return
	}
	if _, err := s.tencentQuotes(ctx, popularSymbols); err != nil {
		s.p.Logf("补常用标的中文名失败：%v", err)
		s.dir.mu.Lock()
		s.dir.warmed = false
		s.dir.mu.Unlock()
	}
}

func (s *service) withNames(e security) security {
	cn, en := s.names.get(e.Symbol)
	if cn != "" {
		e.NameCn = cn
	}
	if e.NameEn == "" {
		e.NameEn = en
	}
	return e
}

type listParams struct {
	Market string `json:"market"`
	Cursor string `json:"cursor"`
}

type listResult struct {
	Items      []security `json:"items"`
	NextCursor string     `json:"nextCursor,omitempty"`
}

func (s *service) list(ctx context.Context, req listParams) (listResult, error) {
	if err := checkMarket(req.Market); err != nil {
		return listResult{}, err
	}
	offset := 0
	if req.Cursor != "" {
		n, err := strconv.Atoi(req.Cursor)
		if err != nil || n < 0 {
			return listResult{}, invalid("cursor 不合法")
		}
		offset = n
	}
	ctx = patient(ctx)
	entries, err := s.loadDirectory(ctx)
	if err != nil {
		return listResult{}, err
	}
	if offset == 0 {
		s.warmNames(ctx)
	}
	res := listResult{Items: []security{}}
	if offset >= len(entries) {
		return res, nil
	}
	end := min(offset+listPageSize, len(entries))
	for _, e := range entries[offset:end] {
		res.Items = append(res.Items, s.withNames(e.security))
	}
	if end < len(entries) {
		res.NextCursor = strconv.Itoa(end)
	}
	return res, nil
}

type searchParams struct {
	Market string `json:"market"`
	Q      string `json:"q"`
	Limit  int    `json:"limit"`
}

type searchResult struct {
	Items []security `json:"items"`
}

// search：代码精确匹配 > 代码前缀 > 中文名包含 > 英文名包含；搜索词含中文、或本地结果不够时再问腾讯 smartbox（结果缓存 10 分钟）。
func (s *service) search(ctx context.Context, req searchParams) (searchResult, error) {
	if err := checkMarket(req.Market); err != nil {
		return searchResult{}, err
	}
	q := strings.TrimSpace(req.Q)
	if q == "" || len([]rune(q)) > 50 {
		return searchResult{}, invalid("搜索词须为 1–50 个字符")
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 100)
	entries, dirErr := s.loadDirectory(ctx)
	upper := strings.ToUpper(q)
	hasCJK := strings.ContainsFunc(q, func(r rune) bool { return r >= 0x4E00 && r <= 0x9FFF })

	type scored struct {
		sec   security
		score int
	}
	var hits []scored
	seen := map[string]bool{}
	add := func(sec security, score int) {
		if seen[sec.Symbol] {
			return
		}
		seen[sec.Symbol] = true
		hits = append(hits, scored{sec, score})
	}
	for _, e := range entries {
		sec := s.withNames(e.security)
		switch {
		case sec.Symbol == upper || normalizeSymbol(q) == sec.Symbol:
			add(sec, 0)
		case strings.HasPrefix(sec.Symbol, upper) && !hasCJK:
			add(sec, 1)
		case sec.NameCn != "" && strings.Contains(sec.NameCn, q):
			add(sec, 2)
		case !hasCJK && len(q) >= 2 && strings.Contains(strings.ToUpper(sec.NameEn), upper):
			add(sec, 3)
		}
	}
	if hasCJK || len(hits) < limit/2 {
		if smart, err := s.cachedSmartbox(ctx, q); err == nil {
			for _, h := range smart {
				sec := security{Symbol: h.Symbol, Type: "stock", Currency: "USD", Lot: 1, NameCn: h.NameCn}
				if h.ETF {
					sec.Type = "etf"
				}
				if idx, ok := s.dirIndex(h.Symbol); ok {
					sec = s.withNames(entries[idx].security)
				}
				// 中文搜索以 smartbox 为主（排在代码匹配之后）；英文搜索时它只是补充，排在本地匹配之后。
				if hasCJK {
					add(sec, 2)
				} else {
					add(sec, 4)
				}
			}
		}
	}
	if len(hits) == 0 && dirErr != nil {
		return searchResult{}, dirErr
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score < hits[j].score })
	res := searchResult{Items: []security{}}
	for _, h := range hits {
		if len(res.Items) >= limit {
			break
		}
		res.Items = append(res.Items, h.sec)
	}
	return res, nil
}

func (s *service) dirIndex(sym string) (int, bool) {
	s.dir.mu.Lock()
	defer s.dir.mu.Unlock()
	i, ok := s.dir.bySym[sym]
	return i, ok
}

type smartCacheEntry struct {
	at   time.Time
	hits []smartHit
}

func (s *service) cachedSmartbox(ctx context.Context, q string) ([]smartHit, error) {
	key := strings.ToLower(q)
	s.smartMu.Lock()
	if e, ok := s.smartCache[key]; ok && s.f.now().Sub(e.at) < 10*time.Minute {
		s.smartMu.Unlock()
		return e.hits, nil
	}
	s.smartMu.Unlock()
	hits, err := s.smartbox(ctx, q)
	if err != nil {
		return nil, err
	}
	s.smartMu.Lock()
	if len(s.smartCache) > 500 {
		clear(s.smartCache)
	}
	s.smartCache[key] = smartCacheEntry{at: s.f.now(), hits: slices.Clone(hits)}
	s.smartMu.Unlock()
	return hits, nil
}

// venueOf 返回代码的交易所大类：先查已知（目录、之前的回包），不知道就用腾讯批量报价问一次（回包带后缀）。
func (s *service) venueOf(ctx context.Context, sym string) venue {
	if _, ok := indexOf(sym); ok {
		return venueUnknown
	}
	if v := s.venues.get(sym); v != venueUnknown {
		return v
	}
	if _, err := s.tencentQuotes(ctx, []string{sym}); err == nil {
		return s.venues.get(sym)
	}
	return venueUnknown
}
