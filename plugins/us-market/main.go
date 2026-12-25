// us-market 是美股行情插件（market_source，协议 v2）：报价、日 K、分钟 K、公司行动、估值快照、
// 标的清单与中文搜索、NYSE 交易日历。全部用免费公开源做主备路由，并持续三方比对新鲜度。
//
// 插件不落库：日线、清单由宿主入库；插件只在内存里缓存官方目录（12 小时）、名称和搜索结果。
package main

import (
	"context"
	_ "embed"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
)

//go:embed plugin.json
var manifest []byte

const maxBatch = 50 // 与 plugin.json 的 maxBatch 一致

// bases 是各上游的地址前缀（测试时换成本地假服务）。
type bases struct {
	Yahoo, TencentQt, TencentK, Smartbox, EMDelay, EMHis, Nasdaq string
	// 0.2 新增：Yahoo quoteSummary（含取 crumb）、种 cookie 的 fc.yahoo.com、腾讯资讯、东财美股 F10。
	YahooSummary, YahooFC, TencentNews, EMData string
}

var prodBases = bases{
	Yahoo:     "https://query1.finance.yahoo.com",
	TencentQt: "https://qt.gtimg.cn",
	TencentK:  "https://web.ifzq.gtimg.cn",
	Smartbox:  "https://smartbox.gtimg.cn",
	EMDelay:   "https://push2delay.eastmoney.com",
	EMHis:     "https://push2his.eastmoney.com",
	Nasdaq:    "https://www.nasdaqtrader.com",

	YahooSummary: "https://query2.finance.yahoo.com",
	YahooFC:      "https://fc.yahoo.com",
	TencentNews:  "https://proxy.finance.qq.com",
	EMData:       "https://datacenter.eastmoney.com",
}

type service struct {
	p *mtplugin.Plugin
	f *fetcher

	yahoo, tencentQt, tencentK, smart, emDelay, emHis, nasdaq *upstream

	// 0.2：财报日、一致预期、资讯、季度财务。各用独立的上游（独立限速与熔断），出问题不连累报价。
	ySum, yFC, tNews, emData *upstream
	qtAux                    *upstream // 资讯要交易所后缀时问腾讯报价用：同一主机，但独立限速桶，不占报价的令牌
	research                 research

	names  names
	venues venues
	dir    directory

	smartMu    sync.Mutex
	smartCache map[string]smartCacheEntry

	yahooMu      sync.Mutex
	yahooCache   map[string]yahooCacheEntry
	yahooFlights map[string]*yahooFlight
	yahooEvents  map[string]yahooEventsEntry // 日线请求顺带的拆股分红（bars.go）

	mon        monitor
	sim        *simulator
	checkEvery time.Duration
	syncCheck  bool

	cfgMu         sync.Mutex
	provider      string
	overseasProxy *url.URL
	proxyErr      error
}

// options 是测试与手工联调用的参数（正式运行时为零值）。
type options struct {
	client     *http.Client
	now        func() time.Time
	blocked    map[string]bool          // 源名 → 按 HTTP 403 处理
	lag        map[string]time.Duration // 源名 → 模拟落后多久
	checkEvery time.Duration
	noLimit    bool // 测试用：不限速
	syncCheck  bool // 测试用：三方比对在报价请求里做完，不放后台

	summaryPace time.Duration // 后台取 quoteSummary 的间隔（默认 summaryPaceDefault）
	manualQueue bool          // 测试用：不起后台协程，由测试调用 drainSummary 逐只处理
	fastWait    time.Duration // news.list、financials.quarterly 现取时最多等多久（默认 fastWaitDefault）
}

func newService(p *mtplugin.Plugin, b bases, opt options) *service {
	useHostProxy := opt.client == nil
	if opt.client == nil {
		opt.client = &http.Client{Timeout: requestTimeout}
	}
	if opt.now == nil {
		opt.now = time.Now
	}
	if opt.checkEvery <= 0 {
		opt.checkEvery = 5 * time.Minute
	}
	mk := func(name, host, base, referer string, perMin float64, burst, failMax int, cooldown time.Duration) *upstream {
		if opt.noLimit {
			perMin, burst = 60000, 1000
		}
		return &upstream{name: name, host: host, base: strings.TrimSuffix(base, "/"), referer: referer,
			limiter: mtplugin.NewLimiter(perMin, burst), failMax: failMax, cooldown: cooldown}
	}
	s := &service{
		p: p,
		f: &fetcher{client: opt.client, health: p.Health, now: opt.now, logf: p.Logf, blocked: opt.blocked},
		// 每个源每分钟个位数请求。报价轮询 15 秒一次（腾讯批量每分钟 4 次）+ 每 5 分钟一次三方比对。
		yahoo:      mk(srcYahoo, "query1.finance.yahoo.com", b.Yahoo, "", 9, 6, 3, 2*time.Minute),
		tencentQt:  mk(srcTencent, "qt.gtimg.cn", b.TencentQt, "https://gu.qq.com/", 9, 5, 3, 2*time.Minute),
		tencentK:   mk("tencent-kline", "web.ifzq.gtimg.cn", b.TencentK, "https://gu.qq.com/", 6, 3, 3, 5*time.Minute),
		smart:      mk("tencent-search", "smartbox.gtimg.cn", b.Smartbox, "https://gu.qq.com/", 6, 3, 3, 5*time.Minute),
		emDelay:    mk(srcEastmoney, "push2delay.eastmoney.com", b.EMDelay, "https://quote.eastmoney.com/", 8, 4, 3, 2*time.Minute),
		emHis:      mk("eastmoney-his", "push2his.eastmoney.com", b.EMHis, "https://quote.eastmoney.com/", 2, 1, 1, 10*time.Minute),
		nasdaq:     mk("nasdaq", "www.nasdaqtrader.com", b.Nasdaq, "", 4, 2, 2, 10*time.Minute),
		smartCache: map[string]smartCacheEntry{},
		yahooCache: map[string]yahooCacheEntry{}, yahooFlights: map[string]*yahooFlight{}, yahooEvents: map[string]yahooEventsEntry{},
		checkEvery: opt.checkEvery, syncCheck: opt.syncCheck,

		// 0.2：后台队列按 summaryPace 一只一只取，令牌桶只是兜底。crumb 重取一次仍失效、403、429 立即熔断 10 分钟。
		ySum:   mk("yahoo-summary", "query2.finance.yahoo.com", b.YahooSummary, "", 8, 2, 3, 10*time.Minute),
		yFC:    mk("yahoo-cookie", "fc.yahoo.com", b.YahooFC, "", 4, 2, 3, 10*time.Minute),
		tNews:  mk("tencent-news", "proxy.finance.qq.com", b.TencentNews, "https://gu.qq.com/", 6, 3, 3, 10*time.Minute),
		emData: mk("eastmoney-f10", "datacenter.eastmoney.com", b.EMData, "https://emweb.securities.eastmoney.com/", 6, 2, 3, 10*time.Minute),
		qtAux:  mk("tencent-venue", "qt.gtimg.cn", b.TencentQt, "https://gu.qq.com/", 4, 2, 3, 5*time.Minute),
	}
	if useHostProxy {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = func(req *http.Request) (*url.URL, error) {
			switch strings.ToLower(req.URL.Hostname()) {
			case "query1.finance.yahoo.com", "query2.finance.yahoo.com", "fc.yahoo.com", "www.nasdaqtrader.com":
				s.cfgMu.Lock()
				defer s.cfgMu.Unlock()
				return s.overseasProxy, s.proxyErr
			}
			return nil, nil
		}
		opt.client.Transport = tr
	}
	s.research.init(opt, opt.client)
	s.research.news.logf, s.research.fin.logf = p.Logf, p.Logf
	if len(opt.lag) > 0 {
		s.sim = &simulator{lag: opt.lag}
	}
	return s
}

var errInvalidProxy = errors.New("海外代理地址无效，Yahoo 和 Nasdaq 暂不可用，请在主程序网络设置中修正")

func parseOverseasProxy(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") ||
		(u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return nil, errInvalidProxy
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errInvalidProxy
		}
	}
	return u, nil
}

func (s *service) register() {
	p := s.p
	p.OnInit = func(_ context.Context, in mtplugin.Init) error {
		proxy, proxyErr := parseOverseasProxy(in.Config["_http_proxy"])
		provider := strings.TrimSpace(in.Config["provider"])
		s.cfgMu.Lock()
		s.provider = provider
		s.overseasProxy, s.proxyErr = proxy, proxyErr
		s.cfgMu.Unlock()
		if provider != "" {
			p.Logf("付费源 %q 还没有接入，继续使用免费源", truncate(provider, 40))
		}
		return nil
	}
	p.Status = func(context.Context) mtplugin.StatusReport { return s.status() }
	mtplugin.Handle(p, "market.meta", func(_ context.Context, req struct {
		Market string `json:"market"`
	}) (marketMeta, error) {
		if err := checkMarket(req.Market); err != nil {
			return marketMeta{}, err
		}
		return usMeta(), nil
	})
	mtplugin.Handle(p, "market.calendar", func(_ context.Context, req calendarParams) (calendarResult, error) {
		return calendar(req)
	})
	mtplugin.Handle(p, "securities.list", budget(callBudget, s.list))
	mtplugin.Handle(p, "securities.search", budget(callBudget, s.search))
	mtplugin.Handle(p, "quotes.snapshot", budget(quoteBudget, s.quotes))
	mtplugin.Handle(p, "bars.daily", budget(callBudget, s.daily))
	mtplugin.Handle(p, "bars.intraday", budget(callBudget, s.intraday))
	mtplugin.Handle(p, "corporate.actions", budget(callBudget, s.actions))
	mtplugin.Handle(p, "fundamentals.snapshot", budget(callBudget, s.fundamentals))
	// 0.2：四个新方法一律先答缓存，单次调用不超过 3 秒，旧版主程序一次只发一个请求，慢请求不能挡报价。
	mtplugin.Handle(p, "events.upcoming", s.eventsUpcoming)
	mtplugin.Handle(p, "estimates.snapshot", s.estimatesSnapshot)
	mtplugin.Handle(p, "news.list", s.newsList)
	mtplugin.Handle(p, "financials.quarterly", s.financialsQuarterly)
}

// 宿主单次调用 60 秒超时，超时会结束插件进程。每个方法给自己留足余量：到时剩下的上游请求直接放弃，
// 报价已经拿到的部分照常返回。
const (
	quoteBudget = 40 * time.Second
	callBudget  = 50 * time.Second
)

func budget[P, R any](d time.Duration, fn func(context.Context, P) (R, error)) func(context.Context, P) (R, error) {
	return func(ctx context.Context, p P) (R, error) {
		ctx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		return fn(ctx, p)
	}
}

// status 给内置 health.check：有源被标记延迟时为 degraded，其余按上游统计推断。不在这里发外部请求。
func (s *service) status() mtplugin.StatusReport {
	var msgs []string
	st := mtplugin.StatusReport{}
	if delayed := s.mon.delayedSources(); len(delayed) > 0 {
		st.Status = mtplugin.StatusDegraded
		msgs = append(msgs, delayed...)
	}
	s.mon.mu.Lock()
	if s.mon.summary != "" {
		msgs = append(msgs, s.mon.summary)
	}
	s.mon.mu.Unlock()
	if msg := s.researchStatus(); msg != "" {
		st.Status = mtplugin.StatusDegraded
		msgs = append(msgs, msg)
	}
	s.cfgMu.Lock()
	if s.proxyErr != nil {
		st.Status = mtplugin.StatusDegraded
		msgs = append(msgs, s.proxyErr.Error())
	}
	if s.provider != "" {
		msgs = append(msgs, "填写的付费源还没有接入，正在使用免费源")
	}
	s.cfgMu.Unlock()
	msgs = append(msgs, dataLicense)
	st.Message = strings.Join(msgs, "；")
	return st
}

func checkMarket(m string) error {
	if m != "US" {
		return invalid("本插件只提供美股（US），收到 " + truncate(m, 10))
	}
	return nil
}

func invalid(msg string) error { return mtplugin.InvalidParams(msg) }

// optionsFromEnv 读取手工联调用的环境变量（宿主只传清单声明过的环境变量，这些都没有声明，正式运行时不会生效）：
//
//	US_MARKET_TEST_BLOCK=tencent,eastmoney   这些源的请求按 HTTP 403 处理（模拟被封）
//	US_MARKET_TEST_LAG=tencent:600           这个源返回 600 秒前的报价（模拟变慢）
//	US_MARKET_CHECK_SEC=60                   三方比对间隔（秒，最少 30，默认 300）
func optionsFromEnv(logf func(string, ...any)) options {
	var opt options
	if v := strings.TrimSpace(os.Getenv("US_MARKET_TEST_BLOCK")); v != "" {
		opt.blocked = map[string]bool{}
		for _, name := range strings.Split(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				opt.blocked[name] = true
			}
		}
		logf("联调模式：屏蔽 %v", v)
	}
	if v := strings.TrimSpace(os.Getenv("US_MARKET_TEST_LAG")); v != "" {
		opt.lag = map[string]time.Duration{}
		for _, item := range strings.Split(v, ",") {
			name, sec, ok := strings.Cut(strings.TrimSpace(item), ":")
			n, err := strconv.Atoi(sec)
			if ok && err == nil && n > 0 {
				opt.lag[name] = time.Duration(n) * time.Second
			}
		}
		logf("联调模式：模拟延迟 %v", v)
	}
	if n, err := strconv.Atoi(os.Getenv("US_MARKET_CHECK_SEC")); err == nil && n >= 30 {
		opt.checkEvery = time.Duration(n) * time.Second
	}
	return opt
}

func newPlugin(b bases, opt options) (*mtplugin.Plugin, *service) {
	p, _, err := mtplugin.FromManifest(manifest)
	if err != nil {
		panic(err)
	}
	s := newService(p, b, opt)
	s.register()
	return p, s
}

func main() {
	p, _, err := mtplugin.FromManifest(manifest)
	if err != nil {
		log.Fatal(err)
	}
	s := newService(p, prodBases, optionsFromEnv(p.Logf))
	s.register()
	if err := p.Serve(); err != nil {
		log.Fatal(err)
	}
}
