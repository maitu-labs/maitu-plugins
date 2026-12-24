package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
	"github.com/maitu-labs/maitu-plugins/sdk/schema"
)

// researchFake 用录下来的真实返回（testdata/，2026-12-21 实测）模拟 Yahoo quoteSummary（含 cookie 与 crumb）、
// 腾讯资讯、东财美股 F10。CI 不连真实服务。
type researchFake struct {
	t  *testing.T
	mu sync.Mutex

	hits map[string]int

	crumb         string // 当前有效的 crumb
	alwaysBad     bool   // quoteSummary 一律 401（crumb 重取后也不行）
	summaryStatus int    // 非 0 时 quoteSummary 直接回这个状态码
	newsDelay     time.Duration
}

const fakeCookie = "A3=fake-cookie"

func newResearchFake(t *testing.T) *researchFake {
	return &researchFake{t: t, hits: map[string]int{}, crumb: "crumbA1"}
}

func (f *researchFake) hit(k string) {
	f.mu.Lock()
	f.hits[k]++
	f.mu.Unlock()
}

func (f *researchFake) hitsOf(k string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[k]
}

func (f *researchFake) setCrumb(c string) {
	f.mu.Lock()
	f.crumb = c
	f.mu.Unlock()
}

func (f *researchFake) file(w http.ResponseWriter, name string, status int) {
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		f.t.Errorf("缺少录制样本 %s", name)
		http.Error(w, "missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func (f *researchFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	hasCookie := strings.Contains(r.Header.Get("Cookie"), fakeCookie)
	f.mu.Lock()
	crumb, alwaysBad, status, delay := f.crumb, f.alwaysBad, f.summaryStatus, f.newsDelay
	f.mu.Unlock()
	if ua := r.Header.Get("User-Agent"); ua != userAgent {
		f.t.Errorf("UA 被换掉了：%q", ua)
	}
	switch {
	case p == "/":
		f.hit("fc")
		http.SetCookie(w, &http.Cookie{Name: "A3", Value: "fake-cookie", Path: "/"})
		http.NotFound(w, r)
	case p == "/v1/test/getcrumb":
		f.hit("getcrumb")
		if !hasCookie {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, crumb)
	case strings.HasPrefix(p, "/v10/finance/quoteSummary/"):
		f.hit("summary")
		sym := strings.TrimPrefix(p, "/v10/finance/quoteSummary/")
		f.hit("summary:" + sym)
		if got := r.URL.Query().Get("modules"); got != summaryModules {
			f.t.Errorf("modules = %q", got)
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if alwaysBad || !hasCookie || r.URL.Query().Get("crumb") != crumb {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"finance":{"result":null,"error":{"code":"Unauthorized","description":"Invalid Crumb"}}}`)
			return
		}
		if _, err := os.Stat("testdata/qs_" + sym + ".json"); err != nil {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"quoteSummary":{"result":null,"error":{"code":"Not Found","description":"No fundamentals data found for symbol: %s"}}}`, sym)
			return
		}
		st := http.StatusOK
		if sym == "QQQ" {
			st = http.StatusNotFound
		}
		f.file(w, "qs_"+sym+".json", st)
	case p == "/ifzqgtimg/appstock/news/info/search":
		f.hit("news")
		if hasCookie {
			f.t.Errorf("资讯请求不应带 Yahoo 的 cookie")
		}
		if delay > 0 {
			time.Sleep(delay)
		}
		code := r.URL.Query().Get("symbol") // usAAPL.OQ
		sym := strings.TrimPrefix(code, "us")
		if i := strings.LastIndex(sym, "."); i > 0 {
			sym = sym[:i]
		}
		f.file(w, "tn_"+sym+".json", http.StatusOK)
	case p == "/securities/api/data/v1/get":
		f.hit("em")
		q := r.URL.Query()
		if q.Get("reportName") != "RPT_USF10_FN_GMAININDICATOR" {
			f.t.Errorf("reportName = %q", q.Get("reportName"))
		}
		filter := q.Get("filter")
		for _, sym := range []string{"AAPL", "BABA", "ACU"} {
			if filter == `(SECURITY_CODE="`+sym+`")` {
				f.file(w, "em_"+sym+".json", http.StatusOK)
				return
			}
		}
		f.file(w, "em_QQQ.json", http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

// researchService 起两个假服务：行情（腾讯报价用来学交易所和中文名）与 0.2 的新上游。
func researchService(t *testing.T, at time.Time, opt options) (*researchFake, *fakeUpstreams, *service, *fakeClock) {
	t.Helper()
	clock := &fakeClock{t: at}
	quotes := newFake(t, clock)
	qsrv := httptest.NewServer(quotes)
	t.Cleanup(qsrv.Close)
	rf := newResearchFake(t)
	rsrv := httptest.NewServer(rf)
	t.Cleanup(rsrv.Close)
	b := bases{Yahoo: qsrv.URL, TencentQt: qsrv.URL, TencentK: qsrv.URL, Smartbox: qsrv.URL, EMDelay: qsrv.URL, EMHis: qsrv.URL, Nasdaq: qsrv.URL,
		YahooSummary: rsrv.URL, YahooFC: rsrv.URL, TencentNews: rsrv.URL, EMData: rsrv.URL}
	opt.client, opt.now, opt.noLimit, opt.manualQueue = qsrv.Client(), clock.now, true, true
	_, s := newPlugin(b, opt)
	return rf, quotes, s, clock
}

// 2026-12-21 20:00 北京时间（美东 07:00，盘前）。
var researchNow = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

// partition 检查每个请求代码恰好落在四个列表之一。
func partition(t *testing.T, req []string, items []string, none, pending []string, failed []failedSymbol) map[string]string {
	t.Helper()
	where := map[string]string{}
	put := func(sym, list string) {
		if prev, ok := where[sym]; ok {
			t.Fatalf("%s 同时出现在 %s 和 %s", sym, prev, list)
		}
		where[sym] = list
	}
	for _, s := range items {
		put(s, "items")
	}
	for _, s := range none {
		put(s, "none")
	}
	for _, s := range pending {
		put(s, "pending")
	}
	for _, f := range failed {
		put(f.Symbol, "failed")
		if f.Reason == "" || f.At == "" {
			t.Fatalf("failed 要带原因和时间：%+v", f)
		}
	}
	for _, s := range req {
		if _, ok := where[s]; !ok {
			t.Fatalf("%s 没有落在任何列表里", s)
		}
	}
	distinct := map[string]bool{}
	for _, s := range req {
		distinct[s] = true
	}
	if len(where) != len(distinct) {
		t.Fatalf("返回了没请求的代码：%v", where)
	}
	return where
}

func events(t *testing.T, s *service, syms ...string) (eventsResult, map[string]string) {
	t.Helper()
	r, err := s.eventsUpcoming(context.Background(), batchParams{Market: "US", Symbols: syms})
	if err != nil {
		t.Fatal(err)
	}
	var items []string
	for _, it := range r.Items {
		items = append(items, it.Symbol)
	}
	return r, partition(t, syms, items, r.None, r.Pending, r.Failed)
}

func estimates(t *testing.T, s *service, syms ...string) (estimatesResult, map[string]string) {
	t.Helper()
	r, err := s.estimatesSnapshot(context.Background(), batchParams{Market: "US", Symbols: syms})
	if err != nil {
		t.Fatal(err)
	}
	var items []string
	for _, it := range r.Items {
		items = append(items, it.Symbol)
	}
	return r, partition(t, syms, items, r.None, r.Pending, r.Failed)
}

func TestSummaryColdStartThenCache(t *testing.T) {
	rf, _, s, clock := researchService(t, researchNow, options{})
	syms := []string{"AAPL", "BABA", "QQQ", "SPX", "ACU"}

	_, where := events(t, s, syms...)
	want := map[string]string{"AAPL": "pending", "BABA": "pending", "QQQ": "pending", "SPX": "none", "ACU": "pending"}
	if !mapsEqual(where, want) {
		t.Fatalf("冷启动：%v", where)
	}
	if rf.hitsOf("summary") != 0 {
		t.Fatal("请求里不能打上游")
	}
	// 同一批代码只排一次队。
	_, _ = estimates(t, s, syms...)
	if n := len(s.research.queue); n != 4 {
		t.Fatalf("队列应有 4 只，得到 %d", n)
	}
	s.drainSummary(context.Background())
	if rf.hitsOf("summary") != 4 || rf.hitsOf("getcrumb") != 1 || rf.hitsOf("fc") != 1 {
		t.Fatalf("上游请求次数不对：%v", rf.hits)
	}

	ev, where := events(t, s, syms...)
	want = map[string]string{"AAPL": "items", "BABA": "items", "QQQ": "none", "SPX": "none", "ACU": "items"}
	if !mapsEqual(where, want) {
		t.Fatalf("取到后：%v", where)
	}
	got := map[string]eventItem{}
	for _, it := range ev.Items {
		got[it.Symbol] = it
	}
	// AAPL：2027-01-28 21:00 UTC = 美东 16:00 → 盘后；BABA、ACU：美东 08:30 → 盘前。都是预估。
	if a := got["AAPL"]; a.Date != "2027-01-28" || !isTrue(a.Estimated) || a.Timing != "amc" || a.Type != "earnings" || a.Source != "yahoo" || a.AsOf != researchNow.Format(time.RFC3339) {
		t.Fatalf("AAPL 财报日：%+v", a)
	}
	if b := got["BABA"]; b.Date != "2027-02-17" || b.Timing != "bmo" || !isTrue(b.Estimated) {
		t.Fatalf("BABA 财报日：%+v", b)
	}
	if c := got["ACU"]; c.Date != "2027-02-25" || c.Timing != "bmo" {
		t.Fatalf("ACU 财报日：%+v", c)
	}

	es, where := estimates(t, s, syms...)
	want = map[string]string{"AAPL": "items", "BABA": "items", "QQQ": "none", "SPX": "none", "ACU": "items"}
	if !mapsEqual(where, want) {
		t.Fatalf("一致预期：%v", where)
	}
	est := map[string]estimateItem{}
	for _, it := range es.Items {
		est[it.Symbol] = it
	}
	a := est["AAPL"]
	if a.Period == nil || *a.Period != "2026-12-31" || a.EpsEstimate == nil || *a.EpsEstimate != 2.91853 ||
		a.RevenueEstimate == nil || *a.RevenueEstimate != 156576228620 || a.Currency == nil || *a.Currency != "USD" ||
		a.Ratings == nil || *a.Ratings != (ratings{StrongBuy: 6, Buy: 20, Hold: 12, Sell: 3, StrongSell: 3}) ||
		a.TargetMean == nil || *a.TargetMean != 350.33212 || a.TargetHigh == nil || *a.TargetHigh != 425 ||
		a.TargetLow == nil || *a.TargetLow != 250 || a.TargetCurrency == nil || *a.TargetCurrency != "USD" ||
		a.Source == nil || *a.Source != "yahoo" || a.AsOf == nil {
		t.Fatalf("AAPL 一致预期：%s", mustJSON(t, a))
	}
	// BABA：预期按财报币种 CNY，目标价按交易币种 USD。
	if b := est["BABA"]; b.Currency == nil || *b.Currency != "CNY" || b.TargetCurrency == nil || *b.TargetCurrency != "USD" || *b.EpsEstimate != 15.01108 {
		t.Fatalf("BABA 一致预期：%s", mustJSON(t, b))
	}
	// ACU：calendarEvents 的 EPS 是 {}，earningsTrend 0q 有 0.57。
	if c := est["ACU"]; c.EpsEstimate == nil || *c.EpsEstimate != 0.57 || c.Ratings == nil || c.Ratings.Hold != 1 {
		t.Fatalf("ACU 一致预期：%s", mustJSON(t, c))
	}

	// 12 小时内不再打上游。
	clock.add(11 * time.Hour)
	_, _ = events(t, s, syms...)
	_, _ = estimates(t, s, syms...)
	if rf.hitsOf("summary") != 4 || len(s.research.queue) != 0 {
		t.Fatalf("缓存期内又打了上游：%v，队列 %v", rf.hits, s.research.queue)
	}
	// 过期后重新排队（宿主沿用上次的数据）。
	clock.add(2 * time.Hour)
	_, where = events(t, s, "AAPL", "QQQ")
	if where["AAPL"] != "pending" || where["QQQ"] != "pending" {
		t.Fatalf("过期后应 pending：%v", where)
	}
}

// 过去的财报日不交：美东 2027-02-20 时 AAPL（01-28）、BABA（02-17）已过，答 none；ACU（02-25）照交。
// 一致预期不受影响。
func TestSummaryDropsPastEarnings(t *testing.T) {
	_, _, s, _ := researchService(t, time.Date(2027, 2, 20, 17, 0, 0, 0, time.UTC), options{})
	_, _ = events(t, s, "AAPL", "BABA", "ACU")
	s.drainSummary(context.Background())
	ev, where := events(t, s, "AAPL", "BABA", "ACU")
	if where["AAPL"] != "none" || where["BABA"] != "none" || where["ACU"] != "items" || ev.Items[0].Date != "2027-02-25" {
		t.Fatalf("过去的财报日应答 none：%v %s", where, mustJSON(t, ev.Items))
	}
	if _, where := estimates(t, s, "AAPL", "BABA", "ACU"); where["AAPL"] != "items" || where["BABA"] != "items" {
		t.Fatalf("一致预期照交：%v", where)
	}
}

func TestSummaryCrumbRefreshOnce(t *testing.T) {
	rf, _, s, clock := researchService(t, researchNow, options{})
	_, _ = events(t, s, "AAPL")
	s.drainSummary(context.Background())
	rf.setCrumb("crumbB2") // Yahoo 换了 crumb：内存里的旧 crumb（还没到 6 小时）回 401
	clock.add(time.Hour)
	s.enqueue("AAPL")
	s.drainSummary(context.Background())
	_, where := events(t, s, "AAPL")
	if where["AAPL"] != "items" {
		t.Fatalf("重取 crumb 后应取到：%v", where)
	}
	if rf.hitsOf("getcrumb") != 2 || rf.hitsOf("summary") != 3 {
		t.Fatalf("应重取一次 crumb 并重试一次：%v", rf.hits)
	}
	if _, cooling := s.ySum.cooling(clock.now()); cooling {
		t.Fatal("重取成功不应熔断")
	}
}

func TestSummaryCrumbBrokenTripsBreaker(t *testing.T) {
	rf, _, s, clock := researchService(t, researchNow, options{})
	rf.mu.Lock()
	rf.alwaysBad = true
	rf.mu.Unlock()
	_, _ = events(t, s, "AAPL", "BABA")
	s.drainSummary(context.Background())
	// AAPL：401 → 重取 crumb → 仍 401 → 熔断；BABA 在熔断期间不发请求。
	if rf.hitsOf("summary") != 2 || rf.hitsOf("summary:BABA") != 0 {
		t.Fatalf("熔断后不应再请求：%v", rf.hits)
	}
	ev, where := events(t, s, "AAPL", "BABA", "SPX")
	if where["AAPL"] != "failed" || where["BABA"] != "failed" || where["SPX"] != "none" {
		t.Fatalf("熔断期间应答 failed：%v", where)
	}
	for _, f := range ev.Failed {
		if f.Symbol == "AAPL" && !strings.Contains(f.Reason, "crumb") {
			t.Fatalf("原因要写明 crumb：%+v", f)
		}
		if f.Symbol == "BABA" && !strings.Contains(f.Reason, "query2.finance.yahoo.com 熔断中") {
			t.Fatalf("原因要写明哪个上游熔断：%+v", f)
		}
	}
	if len(s.research.queue) != 0 {
		t.Fatalf("熔断期间不排队：%v", s.research.queue)
	}
	h := health(s)
	if h.Status != mtplugin.StatusDegraded || !strings.Contains(h.Message, "query2.finance.yahoo.com 熔断中") {
		t.Fatalf("health.check 要写明哪个上游：%+v", h)
	}
	// 报价用的 Yahoo chart 不受影响。
	if _, cooling := s.yahoo.cooling(clock.now()); cooling {
		t.Fatal("quoteSummary 熔断不能连累报价")
	}
	// 冷却与失败保留期都过了：重新排队。
	clock.add(11 * time.Minute)
	_, where = events(t, s, "AAPL", "BABA")
	if where["AAPL"] != "pending" || where["BABA"] != "pending" {
		t.Fatalf("冷却结束后应重新排队：%v", where)
	}
}

func TestSummaryRateLimited(t *testing.T) {
	rf, _, s, _ := researchService(t, researchNow, options{})
	rf.mu.Lock()
	rf.summaryStatus = http.StatusTooManyRequests
	rf.mu.Unlock()
	_, _ = estimates(t, s, "AAPL")
	s.drainSummary(context.Background())
	r, where := estimates(t, s, "AAPL")
	if where["AAPL"] != "failed" || !strings.Contains(r.Failed[0].Reason, "限流") {
		t.Fatalf("429 应答 failed 并写明限流：%+v", r)
	}
}

func TestSummaryStaleCacheServedWhileRetrying(t *testing.T) {
	rf, _, s, clock := researchService(t, researchNow, options{})
	_, _ = events(t, s, "AAPL")
	s.drainSummary(context.Background())
	clock.add(time.Hour)
	// 后台重取失败（比如被调用方手动触发）：保留期内答 failed，之后缓存还没过期就先答缓存并排队重取。
	rf.mu.Lock()
	rf.summaryStatus = http.StatusInternalServerError
	rf.mu.Unlock()
	s.enqueue("AAPL")
	s.drainSummary(context.Background())
	if _, where := events(t, s, "AAPL"); where["AAPL"] != "failed" {
		t.Fatalf("刚失败应答 failed：%v", where)
	}
	clock.add(summaryFailHold + time.Minute)
	if _, where := events(t, s, "AAPL"); where["AAPL"] != "items" || len(s.research.queue) != 1 {
		t.Fatalf("应先答缓存并排队重取：%v 队列 %v", where, s.research.queue)
	}
}

func TestSummaryInvalidParams(t *testing.T) {
	_, _, s, _ := researchService(t, researchNow, options{})
	for _, req := range []batchParams{
		{Market: "HK", Symbols: []string{"AAPL"}},
		{Market: "US"},
		{Market: "US", Symbols: []string{"<script>"}},
		{Market: "US", Symbols: make([]string, maxBatch+1)},
	} {
		if _, err := s.eventsUpcoming(context.Background(), req); !isCode(err, mtplugin.CodeInvalidParams) {
			t.Errorf("%+v 应回 -32602：%v", req, err)
		}
	}
	// 重复代码只出现一次。
	r, err := s.eventsUpcoming(context.Background(), batchParams{Market: "US", Symbols: []string{"AAPL", "AAPL"}})
	if err != nil || len(r.Pending) != 1 {
		t.Fatalf("重复代码：%+v %v", r, err)
	}
}

func TestParseEarningsDate(t *testing.T) {
	f := func(v float64) yNum { return yNum{Raw: &v} }
	tr := true
	// 区间：结束日不早于开始日，标预估，盘前盘后不知道。
	d := parseEarningsDate([]yNum{f(1801170000), f(1801170000 + 4*86400)}, nil)
	if d.Date != "2027-01-28" || d.DateEnd != "2027-02-01" || !isTrue(d.Estimated) || d.Timing != "" {
		t.Fatalf("区间：%+v", d)
	}
	// 美东 00:00 整：不知道盘前盘后。
	mid := float64(time.Date(2027, 1, 28, 0, 0, 0, 0, nyLoc).Unix())
	if d := parseEarningsDate([]yNum{f(mid)}, &tr); d.Timing != "" || d.Date != "2027-01-28" {
		t.Fatalf("零点：%+v", d)
	}
	// 盘中时刻：不知道盘前盘后；Yahoo 没给预估标记时写 null（不知道），不写 false。
	noon := float64(time.Date(2027, 1, 28, 12, 0, 0, 0, nyLoc).Unix())
	if d := parseEarningsDate([]yNum{f(noon)}, nil); d.Timing != "" || d.Estimated != nil {
		t.Fatalf("盘中：%+v", d)
	}
	// 公司已确认（isEarningsDateEstimate=false）才写 false。
	fa := false
	if d := parseEarningsDate([]yNum{f(noon)}, &fa); d.Estimated == nil || *d.Estimated {
		t.Fatalf("已确认：%+v", d)
	}
	if parseEarningsDate(nil, nil) != nil || parseEarningsDate([]yNum{{}}, nil) != nil {
		t.Fatal("没有日期应为 nil")
	}
}

func TestParseSummaryRejectsJunk(t *testing.T) {
	if _, err := parseSummary([]byte(`<html>`)); err == nil {
		t.Fatal("HTML 应报错")
	}
	if _, err := parseSummary([]byte(`{"quoteSummary":{"result":[]}}`)); err == nil {
		t.Fatal("空结果应报错")
	}
	// 非有限数、负的评级人数、负目标价都丢掉。
	d, err := parseSummary([]byte(`{"quoteSummary":{"result":[{"recommendationTrend":{"trend":[{"period":"0m","strongBuy":-1,"buy":2,"hold":0,"sell":0,"strongSell":0}]},
		"financialData":{"targetMeanPrice":{"raw":-5},"financialCurrency":"usd!"},"earningsTrend":{"trend":[{"period":"0q","endDate":"bad","earningsEstimate":{"avg":{"raw":1.5}},"revenueEstimate":{"avg":{}}}]}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	// 评级人数是 null 时不当 0（整组不给）。
	d2, err := parseSummary([]byte(`{"quoteSummary":{"result":[{"recommendationTrend":{"trend":[{"period":"0m","strongBuy":null,"buy":2,"hold":1,"sell":0,"strongSell":0}]}}]}}`))
	if err != nil || d2.estimates != nil {
		t.Fatalf("评级有 null 时不应给出评级：%+v %v", d2.estimates, err)
	}
	e := d.estimates
	if e == nil || e.Ratings != nil || e.TargetMean != nil || e.Currency != nil || e.Period != nil || e.EpsEstimate == nil || *e.EpsEstimate != 1.5 || e.TargetCurrency != nil {
		t.Fatalf("不可信输入：%s", mustJSON(t, e))
	}
}

func TestNewsList(t *testing.T) {
	rf, quotes, s, clock := researchService(t, researchNow, options{})
	r, err := s.newsList(context.Background(), newsParams{Market: "US", Symbol: "AAPL", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Items) != 5 || r.Query.NameCn != "苹果" || r.Query.Symbol != "AAPL" {
		t.Fatalf("AAPL 资讯：%s", mustJSON(t, r))
	}
	first := r.Items[0]
	wantTS := time.Date(2026, 12, 21, 20, 58, 15, 0, shLoc).UnixMilli()
	if !strings.HasPrefix(first.Title, "爱施德") || first.PublishedAt != wantTS || first.Lang != "zh" ||
		!strings.HasPrefix(first.URL, "https://") || first.Source != "每日经济新闻" ||
		!slices.Equal(first.Mentions, []string{"002416.SZ", "AAPL"}) || first.ID == "" {
		t.Fatalf("第一条：%s", mustJSON(t, first))
	}
	// 插件不做相关性过滤：顺带提及的“爱施德”也原样交回。10 分钟内不再请求。
	if _, err := s.newsList(context.Background(), newsParams{Market: "US", Symbol: "AAPL"}); err != nil || rf.hitsOf("news") != 1 {
		t.Fatalf("缓存：%v %v", err, rf.hits)
	}
	clock.add(11 * time.Minute)
	r, _ = s.newsList(context.Background(), newsParams{Market: "US", Symbol: "AAPL"})
	if rf.hitsOf("news") != 2 || len(r.Items) != 20 {
		t.Fatalf("过期后应重取，默认 20 条：%d %v", len(r.Items), rf.hits)
	}
	_ = quotes

	// ACU：腾讯按名称匹配，串到印度 ACME Solar，插件照样交回（过滤在宿主）。
	s.venues.learn("ACU", venueOther)
	r, err = s.newsList(context.Background(), newsParams{Market: "US", Symbol: "ACU", Limit: 30})
	if err != nil || len(r.Items) != 20 || r.Query.NameCn != "" {
		t.Fatalf("ACU：%v %s", err, mustJSON(t, r))
	}
	for _, it := range r.Items {
		for _, m := range it.Mentions {
			if !symbolRE.MatchString(m) {
				t.Fatalf("mentions 格式不对：%v", it.Mentions)
			}
		}
	}

	// 指数不请求；limit 超界回 -32602。
	if r, err := s.newsList(context.Background(), newsParams{Market: "US", Symbol: "SPX"}); err != nil || len(r.Items) != 0 {
		t.Fatalf("指数：%v %+v", err, r)
	}
	if _, err := s.newsList(context.Background(), newsParams{Market: "US", Symbol: "AAPL", Limit: 31}); !isCode(err, mtplugin.CodeInvalidParams) {
		t.Fatalf("limit 31 应回 -32602：%v", err)
	}
}

func TestNewsSlowUpstreamAnswersWithin3s(t *testing.T) {
	rf, _, s, _ := researchService(t, researchNow, options{fastWait: 50 * time.Millisecond})
	rf.mu.Lock()
	rf.newsDelay = time.Second
	rf.mu.Unlock()
	start := time.Now()
	_, err := s.newsList(context.Background(), newsParams{Market: "US", Symbol: "BABA"})
	if !isCode(err, mtplugin.CodeUpstreamUnavailable) {
		t.Fatalf("等不到应回 -32003：%v", err)
	}
	if time.Since(start) > 900*time.Millisecond { // 只等 fastWait（50 毫秒），不等上游的 1 秒
		t.Fatal("等太久了")
	}
	// 后台请求照常完成并写缓存，下次直接答，不再请求。
	deadline := time.Now().Add(15 * time.Second)
	for {
		r, err := s.newsList(context.Background(), newsParams{Market: "US", Symbol: "BABA"})
		if err == nil {
			if len(r.Items) == 0 || r.Query.NameCn != "阿里巴巴" {
				t.Fatalf("BABA：%s", mustJSON(t, r))
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("后台请求没有写进缓存")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := rf.hitsOf("news"); n != 1 {
		t.Fatalf("同一只只应请求一次，得到 %d", n)
	}
}

func TestTencentMentions(t *testing.T) {
	got := tencentMentions("sz002416,usAAPL,pt02GN2210,hk09988,sh600519,bj830799,usBRK.B,cs932087,usJPM-C,usAAPL,,us^GSPC")
	want := []string{"002416.SZ", "AAPL", "09988.HK", "600519.SH", "830799.BJ", "BRK.B", "JPM-C"}
	if !slices.Equal(got, want) {
		t.Fatalf("mentions = %v", got)
	}
	if tencentMentions("") != nil {
		t.Fatal("空串应为 nil")
	}
	var many []string
	for i := range 30 {
		many = append(many, fmt.Sprintf("sz%06d", i))
	}
	if n := len(tencentMentions(strings.Join(many, ","))); n != newsMentionsMax {
		t.Fatalf("最多 %d 个，得到 %d", newsMentionsMax, n)
	}
}

func TestParseTencentNewsUntrusted(t *testing.T) {
	body := []byte(`{"code":0,"data":{"data":[
		{"time":"2026-12-21 10:00:00","id":"a1","title":"  苹果\u0000发布 \u200b ","url":"javascript:alert(1)","src":"\u200c某媒体"},
		{"time":"2026-12-21 10:00:00","id":"a1","title":"重复 ID","url":"https://x.example/1"},
		{"time":"坏时间","id":"a2","title":"时间不对"},
		{"time":"2026-12-21 10:00:00","id":"a3","title":""},
		{"time":"2026-12-21 10:00:00","id":"a4","title":"` + strings.Repeat("长", 300) + `","url":"http://x.example/4"}]}}`)
	items, err := parseTencentNews(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Title != "苹果发布" || items[0].URL != "" || items[0].Source != "某媒体" ||
		len([]rune(items[1].Title)) != 200 || items[1].URL != "http://x.example/4" {
		t.Fatalf("不可信输入：%s", mustJSON(t, items))
	}
	if _, err := parseTencentNews([]byte(`{"code":-1,"msg":"err"}`)); err == nil {
		t.Fatal("code 非 0 应报错")
	}
}

func TestFinancials(t *testing.T) {
	rf, _, s, clock := researchService(t, researchNow, options{})
	r, err := s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "AAPL", Limit: 12})
	if err != nil {
		t.Fatal(err)
	}
	// AAPL 2026-09-26：单季 1144.77 亿、全年 4788.34 亿两行；单季在前。
	if len(r.Items) < 3 || r.Items[0].PeriodEnd != "2026-09-26" || r.Items[0].PeriodType != "Q" || *r.Items[0].Revenue != 114477000000 ||
		r.Items[1].PeriodEnd != "2026-09-26" || r.Items[1].PeriodType != "FY" || *r.Items[1].Revenue != 478834000000 {
		t.Fatalf("AAPL：%s", mustJSON(t, r.Items))
	}
	q := r.Items[0]
	if *q.RevenueYoY != 11.7219370328 || *q.NetIncome != 30711000000 || *q.EPS != 2.11 || *q.ROE != 27.9682896732 ||
		*q.GrossMargin != 47.8873485504 || *q.Currency != "USD" || *q.Source != "eastmoney" {
		t.Fatalf("AAPL 单季字段：%s", mustJSON(t, q))
	}
	// BABA：累计季报不返回；币种 CNY；按报告期从新到旧。
	r, err = s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "BABA"})
	if err != nil || len(r.Items) != finLimitDefault {
		t.Fatalf("BABA：%v %d", err, len(r.Items))
	}
	for i, it := range r.Items {
		if *it.Currency != "CNY" {
			t.Fatalf("BABA 币种：%s", mustJSON(t, it))
		}
		if it.PeriodEnd == "2026-09-30" && it.PeriodType == "Q" && *it.Revenue != 271519000000 {
			t.Fatalf("BABA 2026-09-30 应是单季 2715.19 亿，不是累计：%s", mustJSON(t, it))
		}
		if i > 0 && it.PeriodEnd > r.Items[i-1].PeriodEnd {
			t.Fatal("要按报告期从新到旧")
		}
	}
	// ACU：2025-12-31 单季的 EPS 是 null，不当 0。
	r, _ = s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "ACU", Limit: 12})
	found := false
	for _, it := range r.Items {
		if it.PeriodEnd == "2025-12-31" && it.PeriodType == "Q" {
			found = true
			if it.EPS != nil || it.Revenue == nil {
				t.Fatalf("ACU 缺失值：%s", mustJSON(t, it))
			}
		}
	}
	if !found {
		t.Fatalf("ACU 缺 2025-12-31 单季：%s", mustJSON(t, r.Items))
	}
	// QQQ：东财 9201 返回数据为空 → 空列表，缓存一天。
	r, err = s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "QQQ"})
	if err != nil || len(r.Items) != 0 {
		t.Fatalf("QQQ：%v %+v", err, r)
	}
	hits := rf.hitsOf("em")
	_, _ = s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "QQQ"})
	_, _ = s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "AAPL", Limit: 4})
	if rf.hitsOf("em") != hits {
		t.Fatal("缓存期内不应再请求")
	}
	clock.add(25 * time.Hour)
	_, _ = s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "QQQ"})
	_, _ = s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "AAPL"})
	if rf.hitsOf("em") != hits+1 {
		t.Fatalf("空结果缓存一天、有数据的缓存 7 天：%d → %d", hits, rf.hitsOf("em"))
	}
	if _, err := s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "AAPL", Limit: 13}); !isCode(err, mtplugin.CodeInvalidParams) {
		t.Fatalf("limit 13 应回 -32602：%v", err)
	}
	if r, err := s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "NDX"}); err != nil || len(r.Items) != 0 || rf.hitsOf("em") != hits+1 {
		t.Fatalf("指数不请求：%v %+v", err, r)
	}
}

func TestEMOpt(t *testing.T) {
	for _, raw := range []string{"", "null", " null ", `"-"`, `"abc"`, `{}`, `"NaN"`} {
		if v := emOpt(json.RawMessage(raw)); v != nil {
			t.Errorf("%q 应为 nil，得到 %v", raw, *v)
		}
	}
	for raw, want := range map[string]float64{"0": 0, "2.11": 2.11, `"3.5"`: 3.5, "-1.2": -1.2} {
		if v := emOpt(json.RawMessage(raw)); v == nil || *v != want {
			t.Errorf("%q 应为 %v", raw, want)
		}
	}
}

func TestFinancialsBlockedTripsOnlyF10(t *testing.T) {
	_, _, s, clock := researchService(t, researchNow, options{})
	s.f.blocked = map[string]bool{"eastmoney-f10": true}
	_, err := s.financialsQuarterly(context.Background(), finParams{Market: "US", Symbol: "AAPL"})
	if !isCode(err, mtplugin.CodeUpstreamUnavailable) {
		t.Fatalf("403 应回 -32003：%v", err)
	}
	if _, cooling := s.emData.cooling(clock.now()); !cooling {
		t.Fatal("403 应立即熔断")
	}
	if _, cooling := s.emDelay.cooling(clock.now()); cooling {
		t.Fatal("F10 熔断不能连累东财报价")
	}
	if h := health(s); !strings.Contains(h.Message, "datacenter.eastmoney.com 熔断中") {
		t.Fatalf("health.check：%+v", h)
	}
}

// 按宿主的方式走一遍 0.2 的四个方法，回包逐个用协议 Schema 校验。
func TestResearchContract(t *testing.T) {
	_, _, s, _ := researchService(t, researchNow, options{})
	s.drainSummary(context.Background())
	calls := []struct{ method, params, def string }{
		{"initialize", `{"protocol":2,"hostVersion":"main-abc1234","config":{}}`, ""},
		{"events.upcoming", `{"market":"US","symbols":["AAPL","QQQ","SPX"]}`, "events.upcoming"},
		{"estimates.snapshot", `{"market":"US","symbols":["AAPL","QQQ","SPX"]}`, "estimates.snapshot"},
		{"news.list", `{"market":"US","symbol":"AAPL","limit":20}`, "news.list"},
		{"financials.quarterly", `{"market":"US","symbol":"AAPL","limit":8}`, "financials.quarterly"},
		{"financials.quarterly", `{"market":"US","symbol":"QQQ"}`, "financials.quarterly"},
		{"health.check", `{}`, ""},
		{"shutdown", `null`, ""},
	}
	s.p.MaxConcurrency = 1 // 请求一次全喂进去、按顺序核对响应；并行见 concurrent_test.go
	run := func() []rpcResp {
		var in strings.Builder
		for i, c := range calls {
			fmt.Fprintf(&in, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`+"\n", i+1, c.method, c.params)
			if c.def != "" {
				if err := schema.ValidateJSON(schema.MarketSource, c.def+".params", []byte(c.params)); err != nil {
					t.Fatalf("%s 参数不符合 Schema：%v", c.method, err)
				}
			}
		}
		var out bytes.Buffer
		if err := s.p.ServeIO(context.Background(), strings.NewReader(in.String()), &out); err != nil {
			t.Fatal(err)
		}
		var rs []rpcResp
		for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			var r rpcResp
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatal(err)
			}
			rs = append(rs, r)
		}
		if len(rs) != len(calls) {
			t.Fatalf("应有 %d 条响应", len(calls))
		}
		return rs
	}
	check := func(rs []rpcResp) {
		for i, c := range calls {
			r := rs[i]
			if c.method == "initialize" {
				for _, cap := range []string{"events", "estimates", "news", "financials"} {
					if !strings.Contains(string(r.Result), `"`+cap+`"`) {
						t.Fatalf("initialize 缺能力 %s：%s", cap, r.Result)
					}
				}
			}
			if c.def == "" {
				continue
			}
			if r.Error != nil {
				t.Fatalf("%s 失败：%+v", c.method, r.Error)
			}
			if err := schema.ValidateJSON(schema.MarketSource, c.def+".result", r.Result); err != nil {
				t.Fatalf("%s 回包不符合 Schema：%v\n%s", c.method, err, r.Result)
			}
		}
	}
	check(run()) // 冷启动：pending
	s.drainSummary(context.Background())
	rs := run()
	check(rs) // 取到之后：items
	if !strings.Contains(string(rs[1].Result), `"date":"2027-01-28"`) || !strings.Contains(string(rs[2].Result), `"targetCurrency":"USD"`) {
		t.Fatalf("取到后应有数据：%s %s", rs[1].Result, rs[2].Result)
	}
}

func TestManifestDeclaresResearchCapabilities(t *testing.T) {
	var m struct {
		Version        string   `json:"version"`
		Capabilities   []string `json:"capabilities"`
		MinHostVersion string   `json:"minHostVersion"`
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"events", "estimates", "news", "financials"} {
		if !slices.Contains(m.Capabilities, c) {
			t.Fatalf("清单缺能力 %s", c)
		}
	}
	if m.MinHostVersion != "" {
		t.Fatal("只加能力，不抬 minHostVersion：老主程序不认识新能力名时不调用")
	}
}

func isTrue(b *bool) bool { return b != nil && *b }

func isCode(err error, code int) bool {
	var e *mtplugin.Error
	return errors.As(err, &e) && e.Code == code
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	keys := make([]string, 0, len(a))
	for k := range a {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if a[k] != b[k] {
			return false
		}
	}
	return true
}

// 后台取 quoteSummary 时 panic：进程不退，这只答 failed（插件内部错误）、清出队列，报价照常。
func TestSummaryWorkerRecoversPanic(t *testing.T) {
	_, _, s, _ := researchService(t, researchNow, options{})
	s.research.summaryFetch = func(context.Context, string) (summaryData, error) { panic("上游格式变了") }
	// 走真正的后台协程（不是测试用的 drainSummary）。
	s.research.mu.Lock()
	s.research.manual, s.research.pace = false, time.Millisecond
	s.research.mu.Unlock()
	if _, where := events(t, s, "AAPL"); where["AAPL"] != "pending" {
		t.Fatalf("冷启动应 pending：%v", where)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		r, where := events(t, s, "AAPL")
		if where["AAPL"] == "failed" {
			if r.Failed[0].Reason != "插件内部错误" {
				t.Fatalf("原因：%+v", r.Failed[0])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("panic 后应答 failed：%v", where)
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.research.mu.Lock()
	queued := len(s.research.queued)
	s.research.mu.Unlock()
	if queued != 0 {
		t.Fatal("panic 后要清出队列")
	}
	// 进程还在，报价照常。
	if r, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL", "BABA"}}); err != nil || len(r.Items) != 2 {
		t.Fatalf("报价应照常：%v %+v", err, r)
	}
}

// 后台现取资讯、季度财务时 panic：等待的调用拿到错误（宿主看到 -32003），flight 清掉，同一个 key 下次能重新取。
func TestSlowCacheRecoversPanic(t *testing.T) {
	var logged []string
	var mu sync.Mutex
	c := slowCache[int]{logf: func(f string, a ...any) { mu.Lock(); logged = append(logged, fmt.Sprintf(f, a...)); mu.Unlock() }}
	_, err := c.get(context.Background(), "AAPL", time.Now, 5*time.Second, func(context.Context) (int, time.Duration, error) {
		panic("index out of range")
	})
	if err != errInternal {
		t.Fatalf("panic 应变成 errInternal：%v", err)
	}
	if e := slowError("美股资讯", "proxy.finance.qq.com", err); !isCode(e, mtplugin.CodeUpstreamUnavailable) || strings.Contains(e.Error(), "index out of range") {
		t.Fatalf("应回 -32003，且不把 panic 文字交给宿主：%v", e)
	}
	c.mu.Lock()
	inflight, cached := len(c.flight), len(c.m)
	c.mu.Unlock()
	if inflight != 0 || cached != 0 {
		t.Fatalf("flight 要清掉、不写缓存：%d %d", inflight, cached)
	}
	v, err := c.get(context.Background(), "AAPL", time.Now, 5*time.Second, func(context.Context) (int, time.Duration, error) { return 7, time.Minute, nil })
	if err != nil || v != 7 {
		t.Fatalf("下次应能重新取：%v %v", v, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logged) != 1 || !strings.Contains(logged[0], "panic") {
		t.Fatalf("应记一行日志：%v", logged)
	}
}

// 缓存满了只淘汰最旧的一条。
func TestCachesEvictOldestOnly(t *testing.T) {
	c := slowCache[int]{m: map[string]slowEntry[int]{}, flight: map[string]*flight[int]{}}
	base := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for i := range researchCacheMax {
		c.m[fmt.Sprintf("S%03d", i)] = slowEntry[int]{at: base.Add(time.Duration(i+1) * time.Minute), ttl: time.Hour}
	}
	c.m["S100"] = slowEntry[int]{at: base, ttl: time.Hour} // 最旧
	now := func() time.Time { return base.Add(time.Hour) }
	if _, err := c.get(context.Background(), "NEW", now, 5*time.Second, func(context.Context) (int, time.Duration, error) { return 1, time.Hour, nil }); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	_, oldKept := c.m["S100"]
	_, newKept := c.m["NEW"]
	n := len(c.m)
	c.mu.Unlock()
	if oldKept || !newKept || n != researchCacheMax {
		t.Fatalf("应只淘汰最旧的一条：旧 %v 新 %v 共 %d", oldKept, newKept, n)
	}

	m := map[string]*summaryEntry{
		"A": {at: base.Add(2 * time.Hour)},
		"B": {at: base, failAt: base.Add(3 * time.Hour)}, // 最近失败过，不算旧
		"C": {at: base.Add(time.Hour)},
	}
	evictOldestSummary(m)
	if _, ok := m["C"]; ok || len(m) != 2 {
		t.Fatalf("应淘汰 C：%v", m)
	}
}

// 同一只的两种写法（aapl 与 AAPL）都要回报，否则宿主会把没回报的那种记成“插件没有回报这只”。
func TestBatchReportsEverySpelling(t *testing.T) {
	_, _, s, _ := researchService(t, researchNow, options{})
	if _, where := events(t, s, "aapl", "AAPL", "AAPL"); where["aapl"] != "pending" || where["AAPL"] != "pending" {
		t.Fatalf("两种写法都要回报：%v", where)
	}
	s.drainSummary(context.Background())
	ev, where := events(t, s, "aapl", "AAPL")
	if where["aapl"] != "items" || where["AAPL"] != "items" || len(ev.Items) != 2 {
		t.Fatalf("取到后两种写法都给：%v", where)
	}
	if _, where := estimates(t, s, "AAPL", "aapl"); where["aapl"] != "items" || where["AAPL"] != "items" {
		t.Fatalf("一致预期两种写法都给：%v", where)
	}
}

// 资讯学交易所后缀走独立的限速桶：资讯这边被拒不连累报价，报价被拒也不挡资讯。
func TestNewsVenueUsesOwnBucket(t *testing.T) {
	_, _, s, clock := researchService(t, researchNow, options{})
	s.f.blocked = map[string]bool{"tencent-venue": true}
	if _, err := s.newsList(context.Background(), newsParams{Market: "US", Symbol: "BABA"}); !isCode(err, mtplugin.CodeUpstreamUnavailable) {
		t.Fatalf("学不到后缀应回 -32003：%v", err)
	}
	if _, cooling := s.tencentQt.cooling(clock.now()); cooling {
		t.Fatal("资讯学后缀被拒，不能把报价的腾讯也熔断")
	}
	r0, err := s.quotes(context.Background(), quotesParams{Market: "US", Symbols: []string{"AAPL", "BABA"}})
	if err != nil || len(r0.Items) != 2 {
		t.Fatalf("报价应照常：%v %+v", err, r0)
	}
	for _, q := range r0.Items {
		if q.Source != srcTencent {
			t.Fatalf("报价应照常走腾讯：%+v", q)
		}
	}

	_, _, s2, _ := researchService(t, researchNow, options{})
	s2.f.blocked = map[string]bool{srcTencent: true} // 报价的腾讯被拒
	r, err := s2.newsList(context.Background(), newsParams{Market: "US", Symbol: "AAPL", Limit: 3})
	if err != nil || len(r.Items) != 3 || r.Query.NameCn != "苹果" {
		t.Fatalf("资讯不受报价桶影响：%v %+v", err, r)
	}
}
