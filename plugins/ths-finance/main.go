// ths-finance 是同花顺金融数据插件（协议 v2）：
//   - dataset_source：涨停池、跌停池、炸板池、连板天梯、涨停统计、异动原因、同花顺板块与成分、财报、财务指标；
//   - stock_source：全市场日线 Parquet 缓存，只给宿主做交叉核对和补缺。
//
// API Key 由主人在主程序的插件设置里填写；没填时插件不发任何请求，health.check 报 not_configured，
// 数据方法回 -32001，宿主整块隐藏同花顺模块。数据由同花顺金融数据 API 提供。
package main

import (
	"context"
	_ "embed"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
)

//go:embed plugin.json
var manifest []byte

// logf 写标准错误（宿主插件页可见最近 50 行）。不要打印 Key 和预签名地址。
var logf = log.Printf

// options 只在测试里改：上游基址、传输层、时钟、缓存目录。
type options struct {
	baseURL   string
	transport http.RoundTripper
	now       func() time.Time
	cacheDir  string
	sync      bool // 日线缓存刷新同步执行
	sleep     func(ctx context.Context, d time.Duration) error
}

type service struct {
	opts   options
	plugin *mtplugin.Plugin
	auth   *authTracker
	pause  *pauseGate

	mu     sync.Mutex
	client *client
	cache  *barsCache
}

func newPlugin() *mtplugin.Plugin { return newService(options{}).plugin }

func newService(opts options) *service {
	p, _, err := mtplugin.FromManifest(manifest)
	if err != nil {
		panic(err)
	}
	if opts.baseURL == "" {
		opts.baseURL = defaultBaseURL
	}
	if opts.now == nil {
		opts.now = time.Now
	}
	logf = p.Logf
	s := &service{opts: opts, plugin: p, auth: &authTracker{}, pause: &pauseGate{}}
	s.configure(map[string]string{})
	p.OnInit = func(_ context.Context, in mtplugin.Init) error {
		s.configure(in.Config)
		return nil // 没填 Key 也要初始化成功：health.check 才能报 not_configured
	}
	p.Status = s.status
	mtplugin.Handle(p, "dataset.list", func(context.Context, struct{}) (datasetListResult, error) {
		if err := s.requireKey(); err != nil {
			return datasetListResult{}, err
		}
		return datasetList(), nil
	})
	mtplugin.Handle(p, "dataset.fetch", func(ctx context.Context, req fetchReq) (fetchResult, error) {
		def, ok := datasetDefs()[req.Dataset]
		if !ok {
			return fetchResult{}, mtplugin.NewError(mtplugin.CodeUnsupported, "不支持的数据集："+clip(req.Dataset, 60), nil)
		}
		c := s.current()
		if c.key == "" {
			return fetchResult{}, s.requireKey()
		}
		res, err := def.fetch(ctx, c, req)
		if err != nil {
			return fetchResult{}, err
		}
		if res.Rows == nil {
			res.Rows = []row{}
		}
		return res, nil
	})
	mtplugin.Handle(p, "stocks.list", func(context.Context, struct{}) (any, error) {
		return nil, mtplugin.NewError(mtplugin.CodeUnsupported, "同花顺插件不提供证券清单（只做日线交叉核对和补缺）", nil)
	})
	mtplugin.Handle(p, "stocks.bars", func(_ context.Context, req barsReq) (barsResult, error) { return s.stocksBars(req) })
	mtplugin.Handle(p, "stocks.barsBatch", func(_ context.Context, req batchReq) (batchResult, error) { return s.stocksBarsBatch(req) })
	return s
}

// configure 按 initialize 下发的配置重建客户端（宿主改配置后会重启进程并重新 initialize）。
func (s *service) configure(cfg map[string]string) {
	key := strings.TrimSpace(cfg["api_key"])
	rate := defaultPerSecond
	if v := strings.TrimSpace(cfg["rate_per_sec"]); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			rate = min(max(f, 0.2), 10)
		} else {
			logf("rate_per_sec %q 不是正数，按 2 次/秒", clip(v, 20))
		}
	}
	enabled := true
	if v := strings.TrimSpace(cfg["bars_cache"]); v != "" {
		enabled, _ = strconv.ParseBool(v)
	}
	transport := s.opts.transport
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ResponseHeaderTimeout = 60 * time.Second
		if p := strings.TrimSpace(cfg["_http_proxy"]); p != "" {
			if u, err := url.Parse(p); err == nil && u.Host != "" {
				t.Proxy = http.ProxyURL(u)
			}
		}
		transport = t
	}
	c := newClient(s.opts.baseURL, key, rate, transport, s.plugin.Health, s.auth, s.pause)
	c.now = s.opts.now
	if s.opts.sleep != nil {
		c.sleep = s.opts.sleep
	}
	dir := s.opts.cacheDir
	if dir == "" {
		dir = resolveCacheDir(cfg["cache_dir"])
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.client = c
	if s.cache != nil && s.cache.dir == dir {
		// 同一进程里再次 initialize：沿用已载入的缓存和正在进行的下载，免得两个下载同时写同一批文件。
		s.cache.setEnabled(enabled)
		return
	}
	cache := newBarsCache(dir, enabled, s.current, transport, s.plugin.Health)
	cache.now = s.opts.now
	if s.opts.sync {
		cache.runAsync = func(f func()) { f() }
	}
	s.cache = cache
}

func (s *service) current() *client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

func (s *service) barsCache() *barsCache {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cache
}

func (s *service) requireKey() error {
	if s.current().key == "" {
		return mtplugin.NotConfigured("填写同花顺 API Key 后启用（申请地址 " + keyHelpURL + "）")
	}
	return nil
}

// status 给内置 health.check：没填 Key 报 not_configured；否则按上游统计推断，
// 但只因 403（某项能力未授权）不算 down——未授权的能力单独列在 unauthorized 里。
func (s *service) status(context.Context) mtplugin.StatusReport {
	if s.current().key == "" {
		return mtplugin.StatusReport{Status: mtplugin.StatusNotConfigured, Message: "填写同花顺 API Key 后启用（申请地址 " + keyHelpURL + "）"}
	}
	cache := s.barsCache()
	ups := s.plugin.Health.Snapshot()
	derived := mtplugin.BuildHealthReport(mtplugin.StatusReport{}, ups).Status
	if derived == mtplugin.StatusDown {
		allForbidden := len(ups) > 0
		for _, u := range ups {
			if u.LastStatus != http.StatusForbidden || u.CooldownUntil != nil {
				allForbidden = false
			}
		}
		if allForbidden {
			derived = mtplugin.StatusDegraded
		}
	}
	msg := "数据由同花顺金融数据 API 提供；" + cache.statusText()
	return mtplugin.StatusReport{Status: derived, Message: msg, Unauthorized: s.auth.list()}
}

func main() {
	if err := newPlugin().Serve(); err != nil {
		log.Fatal(err)
	}
}
