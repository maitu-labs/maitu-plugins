// hello 是最小的示例插件：返回固定的假指标数据，用于全链路联调（不访问网络）。
package main

import (
	"context"
	_ "embed"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
)

//go:embed plugin.json
var manifest []byte

// maxDays 限制单次请求的跨度，避免宿主传入异常区间时生成过多数据。
const maxDays = 3700

type fetchParams struct {
	Metric string `json:"metric"`
	From   string `json:"from"`
	To     string `json:"to"`
}

type point struct {
	Date  string  `json:"date"`
	Value float64 `json:"value"`
}

type fetchResult struct {
	Points []point `json:"points"`
}

func newPlugin() *mtplugin.Plugin {
	p, _, err := mtplugin.FromManifest(manifest)
	if err != nil {
		panic(err)
	}
	offset := 0.0
	p.OnInit = func(_ context.Context, init mtplugin.Init) error {
		offset = 0
		if s := strings.TrimSpace(init.Config["offset"]); s != "" {
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return mtplugin.InvalidParams("offset 必须是数字")
			}
			offset = v
		}
		return nil
	}
	p.Status = func(context.Context) mtplugin.StatusReport {
		return mtplugin.StatusReport{Status: mtplugin.StatusOK, Message: "示例插件，返回固定假数据"}
	}
	mtplugin.Handle(p, "metric.fetch", func(_ context.Context, req fetchParams) (fetchResult, error) {
		if req.Metric != "hello.demo" {
			return fetchResult{}, mtplugin.InvalidParams(fmt.Sprintf("未知指标 %q", req.Metric))
		}
		return demoPoints(req.From, req.To, offset)
	})
	return p
}

func demoPoints(from, to string, offset float64) (fetchResult, error) {
	start, err := time.Parse(time.DateOnly, from)
	if err != nil {
		return fetchResult{}, mtplugin.InvalidParams("from 必须是 YYYY-MM-DD")
	}
	end, err := time.Parse(time.DateOnly, to)
	if err != nil {
		return fetchResult{}, mtplugin.InvalidParams("to 必须是 YYYY-MM-DD")
	}
	if end.Before(start) {
		return fetchResult{Points: []point{}}, nil
	}
	if end.Sub(start) > maxDays*24*time.Hour {
		return fetchResult{}, mtplugin.InvalidParams(fmt.Sprintf("区间不能超过 %d 天", maxDays))
	}
	pts := []point{}
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		if wd := d.Weekday(); wd == time.Saturday || wd == time.Sunday {
			continue
		}
		pts = append(pts, point{Date: d.Format(time.DateOnly), Value: 100 + float64(d.Day()) + offset})
	}
	return fetchResult{Points: pts}, nil
}

func main() {
	if err := newPlugin().Serve(); err != nil {
		log.Fatal(err)
	}
}
