package main

import (
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Parquet 样本见 testdata/gen：三个文件用了不同的物理类型（DOUBLE、DECIMAL、定长字节 DECIMAL、
// TIMESTAMP 微秒），全量文件有多个行组。

func TestParquetSamples(t *testing.T) {
	full, lo, hi, err := loadDailyParquet(filepath.Join("testdata", "daily-k.parquet"))
	if err != nil {
		t.Fatal(err)
	}
	if len(full) != 3 || lo != 20261208 || hi != 20261215 {
		t.Fatalf("全量样本应有 3 只（坏行被跳过），日期 20261208–20261215：%d 只 %d–%d", len(full), lo, hi)
	}
	mt := full[600519]
	if len(mt) != 5 || mt[0].date != 20261208 || mt[0].close != 1505.5 || mt[0].volume != 1200000 || mt[0].amount != 1.8e9 || mt[4].date != 20261215 {
		t.Fatalf("600519 解析错误：%+v", mt)
	}
	pa := full[1]
	if len(pa) != 4 || !math.IsNaN(pa[1].open) || pa[1].high != 11.5 || pa[2].volume != 0 {
		t.Fatalf("000001：null 开盘价应为缺失，停牌日成交量为 0：%+v", pa)
	}
	if _, ok := full[920001]; !ok {
		t.Fatal("北交所 920001 应保留")
	}

	tenD, lo, hi, err := loadDailyParquet(filepath.Join("testdata", "daily-k-10d.parquet"))
	if err != nil {
		t.Fatal(err)
	}
	r := tenD[600519][0]
	if lo != 20261215 || hi != 20261217 || r.date != 20261215 || r.close != 1476 || r.open != 1470 || r.volume != 950000 || r.amount != 1.4e9 {
		t.Fatalf("DECIMAL / TIMESTAMP(微秒) 解析错误：%d–%d %+v", lo, hi, r)
	}

	adj, err := loadAdjustParquet(filepath.Join("testdata", "adjustment-factors.parquet"))
	if err != nil {
		t.Fatal(err)
	}
	if ev := adj[600519]; len(ev) != 2 || ev[0].date != 20150717 || ev[0].bonus != 0.1 || ev[1].date != 20261212 || ev[1].dividend != 23.957 || ev[1].allotRatio != 0 {
		t.Fatalf("复权事件应按日期升序，null 配股为 0：%+v", ev)
	}
	if ev := adj[1]; len(ev) != 1 || ev[0].bonus != 0.2 || ev[0].allotRatio != 0.1 || ev[0].allotPrc != 8 {
		t.Fatalf("配股事件：%+v", ev)
	}

	// 列不对时报错，不把认不出的东西当 0。
	if _, _, _, err := loadDailyParquet(filepath.Join("testdata", "adjustment-factors.parquet")); err == nil || !strings.Contains(err.Error(), "缺少列") {
		t.Fatalf("缺列应报错：%v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.parquet")
	_ = os.WriteFile(bad, []byte("PAR1 not really"), 0o644)
	if _, _, _, err := loadDailyParquet(bad); err == nil {
		t.Fatal("坏文件应报错")
	}
}

func TestShardRoundTrip(t *testing.T) {
	dir := t.TempDir()
	meta, err := buildShards(filepath.Join("testdata", "daily-k.parquet"), filepath.Join(dir, "daily-x"))
	if err != nil {
		t.Fatal(err)
	}
	if meta.Rows != 10 || meta.MinDate != 20261208 || meta.MaxDate != 20261215 {
		t.Fatalf("分片元数据：%+v", meta)
	}
	meta.Dir = "daily-x"
	b := &barsCache{dir: dir}
	got, err := b.readCodes(&meta, []uint32{600519, 1, 1, 999999})
	if err != nil {
		t.Fatal(err)
	}
	want, _, _, _ := loadDailyParquet(filepath.Join("testdata", "daily-k.parquet"))
	if len(got) != 2 || len(got[600519]) != 5 || len(got[1]) != 4 {
		t.Fatalf("按代码读分片：%v", got)
	}
	for code, bars := range got {
		for i, r := range bars {
			w := want[code][i]
			same := func(a, b float64) bool { return a == b || (math.IsNaN(a) && math.IsNaN(b)) }
			if r.date != w.date || !same(r.open, w.open) || r.close != w.close || r.volume != w.volume || r.amount != w.amount {
				t.Fatalf("%d 第 %d 根往返不一致：%+v vs %+v", code, i, r, w)
			}
		}
	}
}

func TestExRightsMults(t *testing.T) {
	bars := []barRec{{date: 20261211, close: 10}, {date: 20261215, close: 9.2}, {date: 20261216, close: 9.3}}
	// 12-12 每股派 0.5、10 送 3、10 配 2（配股价 5 元），计入 12-15。
	evs := []adjEvent{{date: 20201201, dividend: 1}, {date: 20261212, dividend: 0.5, bonus: 0.3, allotRatio: 0.2, allotPrc: 5}}
	m := exRightsMults(bars, evs)
	ref := (10 - 0.5 + 0.2*5) / (1 + 0.3 + 0.2)
	if m[0] != 1 || m[1] != math.Round(10/ref*1e6)/1e6 || m[2] != 1 {
		t.Fatalf("除权乘数：%v（参考价 %v）", m, ref)
	}
	if (adjEvent{dividend: 20}).mult(10) != 1 {
		t.Fatal("参考价非正时乘数应为 1")
	}
}

func TestCacheStateRules(t *testing.T) {
	full := &fullMeta{MaxDate: 20261210}
	adj := map[uint32][]adjEvent{}
	if !(cacheState{full: full, adj: adj}).ready() {
		t.Fatal("全量 + 复权就绪即可出数")
	}
	if (cacheState{full: full}).ready() {
		t.Fatal("没有复权事件时不能出数（不能用乘数 1 冒充）")
	}
	if (cacheState{full: full, adj: adj, tenD: map[uint32][]barRec{}, tenMin: 20261211}).ready() {
		t.Fatal("全量与增量之间有缺口时不能出数")
	}
	at := day("2026-12-17 17:59")
	if c := lastCutoff(at); c.Format("01-02 15:04") != "12-16 18:00" {
		t.Fatalf("18:00 之前的截止点应是前一天：%s", c)
	}
	if c := lastCutoff(day("2026-12-17 18:00")); c.Format("01-02 15:04") != "12-17 18:00" {
		t.Fatalf("18:00 之后的截止点应是当天：%s", c)
	}
}

type barsItem struct {
	Bars  []stockBar `json:"bars"`
	Ext   []stockExt `json:"ext"`
	Error string     `json:"error"`
}

func batchCall(h *harness) map[string]barsItem {
	h.t.Helper()
	r := h.call("stocks.barsBatch", map[string]any{
		"requests": []map[string]string{{"code": "600519", "from": "2026-12-01"}, {"code": "000001", "from": ""}, {"code": "999999", "from": "2026-12-01"}},
		"to":       "2026-12-31",
	})
	if r.Error != nil {
		h.t.Fatalf("barsBatch 失败：%+v", r.Error)
	}
	var res struct {
		Items map[string]barsItem `json:"items"`
	}
	if err := json.Unmarshal(r.Result, &res); err != nil {
		h.t.Fatal(err)
	}
	return res.Items
}

func TestBarsCacheEndToEnd(t *testing.T) {
	h := newHarness(t, day("2026-12-17 19:00"))
	h.initWithKey()
	s3Keys := 0
	h.up.handle("/s3/daily-k.parquet", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-api-key") != "" {
			s3Keys++
		}
		http.ServeFile(w, r, filepath.Join("testdata", "daily-k.parquet"))
	})

	// 第一次：缓存还没就绪，省略全部代码（宿主逐只走其他源），同时触发下载。
	if items := batchCall(h); len(items) != 0 {
		t.Fatalf("缓存没就绪时应省略全部代码：%v", items)
	}
	for _, p := range []string{dumpDaily, dumpDaily10d, dumpAdjust, "/s3/daily-k.parquet", "/s3/daily-k-10d.parquet", "/s3/adjustment-factors.parquet"} {
		if h.up.count(p) != 1 {
			t.Fatalf("%s 应请求 1 次，实际 %d", p, h.up.count(p))
		}
	}
	if s3Keys != 0 {
		t.Fatal("下载预签名地址时不能带 X-api-key")
	}
	entries, _ := os.ReadDir(h.svc.barsCache().dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		if strings.HasPrefix(e.Name(), ".download-") || e.Name() == fullFileName {
			t.Fatalf("全量 Parquet 转成分片后应删除，临时文件不能残留：%v", names)
		}
	}
	if len(names) != 5 { // daily-<id>/、daily.json、daily-k-10d.parquet、adjustment-factors.parquet、state.json
		t.Fatalf("缓存目录内容：%v", names)
	}

	items := batchCall(h)
	mt := items["600519"]
	dates := []string{}
	for _, b := range mt.Bars {
		dates = append(dates, b.Date)
	}
	if strings.Join(dates, ",") != "2026-12-08,2026-12-09,2026-12-10,2026-12-11,2026-12-15,2026-12-16,2026-12-17" {
		t.Fatalf("600519 应合并全量与增量：%v", dates)
	}
	d15 := mt.Bars[4]
	if d15.Close != 1476 || d15.Mult != math.Round(1490/(1490-23.957)*1e6)/1e6 || mt.Bars[3].Mult != 1 || mt.Bars[5].Mult != 1 {
		t.Fatalf("增量应覆盖全量同一天，除息计入 12-15：%+v", mt.Bars)
	}
	if len(mt.Ext) != 7 || mt.Ext[4].Open != 1470 || mt.Ext[4].Amount != 1.4e9 {
		t.Fatalf("扩展字段：%+v", mt.Ext)
	}
	pa := items["000001"]
	dates = dates[:0]
	for _, b := range pa.Bars {
		dates = append(dates, b.Date)
	}
	if strings.Join(dates, ",") != "2026-12-08,2026-12-09,2026-12-11,2026-12-17" {
		t.Fatalf("000001 应去掉停牌日：%v", dates)
	}
	if want := math.Round(11.45/((11.45+0.1*8)/1.3)*1e6) / 1e6; pa.Bars[2].Mult != want {
		t.Fatalf("送股 + 配股的乘数：%v，期望 %v", pa.Bars[2].Mult, want)
	}
	if len(pa.Ext) != 3 {
		t.Fatalf("开盘价缺失的那天不出扩展字段（不补 0）：%+v", pa.Ext)
	}
	if items["999999"].Error != errNotCovered || len(items["999999"].Bars) != 0 {
		t.Fatalf("缓存里没有的代码应回 error：%+v", items["999999"])
	}

	r := h.call("stocks.bars", map[string]any{"code": "600519", "from": "2026-12-15", "to": "2026-12-16"})
	var one barsItem
	_ = json.Unmarshal(r.Result, &one)
	if r.Error != nil || len(one.Bars) != 2 || one.Bars[0].Date != "2026-12-15" {
		t.Fatalf("stocks.bars：%s %+v", r.Result, r.Error)
	}
	if rep := h.health(); !strings.Contains(rep.Message, "日线缓存就绪（全量至 2026-12-15，增量至 2026-12-17）") {
		t.Fatalf("health 说明：%s", rep.Message)
	}

	// 已就绪且不过期：再调用不应重新下载。
	before := h.up.total()
	batchCall(h)
	if h.up.total() != before {
		t.Fatal("缓存未过期时不应重新下载")
	}
	// 第二天 18:00 之后：只拉增量，全量不动。
	h.now = day("2026-12-18 18:30")
	batchCall(h)
	if h.up.count(dumpDaily10d) != 2 || h.up.count(dumpDaily) != 1 || h.up.count(dumpAdjust) != 2 {
		t.Fatalf("第二天应只刷新增量和复权事件：%v", h.up.hits)
	}

	// 进程重启：从磁盘载入，不用重新下载。
	h2 := newHarness(t, day("2026-12-18 19:00"))
	h2.svc.opts.cacheDir = h.svc.barsCache().dir
	h2.svc.configure(map[string]string{"api_key": testKey})
	h2.initWithKey()
	if items := batchCall(h2); len(items["600519"].Bars) != 7 || h2.up.total() != 0 {
		t.Fatalf("重启后应直接用磁盘缓存：%d 根，请求 %d 次", len(items["600519"].Bars), h2.up.total())
	}
	h.assertNoSecretsInLogs()
}

func TestBarsCacheDownloadFailuresDoNotLeakURL(t *testing.T) {
	h := newHarness(t, day("2026-12-17 19:00"))
	h.initWithKey()
	// 第一次 403（预签名过期）→ 重新签名后成功。
	n := 0
	h.up.handle("/s3/adjustment-factors.parquet", func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.ServeFile(w, r, filepath.Join("testdata", "adjustment-factors.parquet"))
	})
	// 全量下载中途断开。
	h.up.handle("/s3/daily-k.parquet", func(w http.ResponseWriter, _ *http.Request) {
		// 声明 100000 字节只写 4 字节：服务端在处理函数返回后断开连接，客户端读到意外 EOF。
		w.Header().Set("Content-Length", "100000")
		_, _ = w.Write([]byte("PAR1"))
	})
	if items := batchCall(h); len(items) != 0 {
		t.Fatalf("下载失败时应省略全部代码：%v", items)
	}
	if h.up.count(dumpAdjust) != 2 {
		t.Fatalf("预签名过期应重新签名一次：%d", h.up.count(dumpAdjust))
	}
	r := h.call("stocks.bars", map[string]any{"code": "600519"})
	if r.Error == nil || r.Error.Code != -32000 {
		t.Fatalf("缓存未就绪时单标的接口回普通错误（不触发插件级冷却）：%+v", r.Error)
	}
	rep := h.health()
	if !strings.Contains(rep.Message, "上次更新失败") {
		t.Fatalf("health 应说明下载失败：%s", rep.Message)
	}
	for _, s := range []string{"SECRETSIG", "X-Amz-", "/s3/", testKey} {
		if strings.Contains(rep.Message, s) || strings.Contains(h.logs.String(), s) {
			t.Fatalf("预签名地址或 Key 泄漏到了 %q：%s / %s", s, rep.Message, h.logs.String())
		}
	}
	// 失败后 30 分钟内不重试。
	before := h.up.count(dumpDaily)
	batchCall(h)
	if h.up.count(dumpDaily) != before {
		t.Fatal("失败后应等 30 分钟再试")
	}
}

func TestBarsCacheDisabled(t *testing.T) {
	h := newHarness(t, day("2026-12-17 19:00"))
	h.init(map[string]string{"api_key": testKey, "bars_cache": "false"})
	if items := batchCall(h); len(items) != 0 || h.up.total() != 0 {
		t.Fatalf("关闭日线缓存时不下载也不出数：%v", items)
	}
	if rep := h.health(); !strings.Contains(rep.Message, "日线缓存未开启") {
		t.Fatal(rep.Message)
	}
}
