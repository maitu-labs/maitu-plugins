// 新插件模板。复制本目录为 plugins/<插件名>/，然后：
//  1. 改 plugin.json：name 与目录名一致；kind 选主类型；协议 v2 的类型（market_source、dataset_source）
//     要写 "protocolVersion": 2，并按需写 provides、markets、minHostVersion；
//  2. 在 newPlugin 里用 mtplugin.Handle 注册方法，参数与返回值以 sdk/schema 里的 Schema 为准；
//  3. 写 main_test.go：用 ServeIO 喂请求，并用 schema.Validate 校验回包（参考 plugins/hello）；
//  4. 对外请求一律经过 Limiter 和 Health.Transport，日志只写标准错误，不打印 Key 与签名地址；
//  5. 不得打开主程序的数据库文件，缓存只能写 data/plugin-cache/<插件ID>/。
//
// 以 "_" 开头的目录不会被 go build ./... 扫到，CI 会单独编译本模板。
package main

import (
	"context"
	_ "embed"
	"log"
	"strings"

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
)

//go:embed plugin.json
var manifest []byte

type fetchParams struct {
	Metric string `json:"metric"`
	From   string `json:"from"`
	To     string `json:"to"`
}

type point struct {
	Date  string  `json:"date"`
	Value float64 `json:"value"`
}

func newPlugin() *mtplugin.Plugin {
	p, _, err := mtplugin.FromManifest(manifest)
	if err != nil {
		panic(err)
	}
	var apiKey string
	p.OnInit = func(_ context.Context, init mtplugin.Init) error {
		apiKey = strings.TrimSpace(init.Config["api_key"])
		return nil
	}
	p.Status = func(context.Context) mtplugin.StatusReport {
		if apiKey == "" {
			return mtplugin.StatusReport{Status: mtplugin.StatusNotConfigured, Message: "填写 API Key 后启用"}
		}
		return mtplugin.StatusReport{} // 按上游统计自动判断
	}
	limiter := mtplugin.NewLimiter(6, 1) // 每分钟 6 次
	mtplugin.Handle(p, "metric.fetch", func(ctx context.Context, req fetchParams) (map[string][]point, error) {
		if apiKey == "" {
			return nil, mtplugin.NotConfigured("未填写 API Key")
		}
		if err := limiter.Wait(ctx); err != nil {
			return nil, err
		}
		// TODO：用 &http.Client{Transport: p.Health.Transport(nil)} 请求上游并转换数据。
		return map[string][]point{"points": {}}, nil
	})
	return p
}

func main() {
	if err := newPlugin().Serve(); err != nil {
		log.Fatal(err)
	}
}
