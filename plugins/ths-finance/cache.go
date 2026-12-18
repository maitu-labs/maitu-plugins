package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mistquay/market-thermometer-plugins/sdk/go/mtplugin"
)

// 日线 Parquet 缓存（只用于交叉核对和补缺，不当主源）。
//
//   - 全量 daily-k（约 945 万行）下载后流式转成 64 个按代码分片的定长记录文件，内存占用与总行数无关；
//     原始 Parquet 转完即删。
//   - 增量 daily-k-10d（约 25 万行）和复权事件 adjustment-factors（约 5 万行）整份读进内存。
//   - 全量的最后一天早于增量的第一天（中间有缺口）时重新下载全量。
//   - 下载都在后台 goroutine 里做（宿主单次调用 60 秒超时）；缓存没就绪时 barsBatch 省略这些代码，
//     不回插件级错误，免得宿主把整个插件冷却。
//   - 预签名下载地址只在内存里用：不写日志、不进错误信息、不落盘。

const (
	dumpDaily    = "/api/dump/market-dumps/daily-k/download-url"
	dumpDaily10d = "/api/dump/market-dumps/daily-k-10d/download-url"
	dumpAdjust   = "/api/dump/market-dumps/adjustment-factors/download-url"

	capDailyBars = "stocks.barsBatch" // 日线 dump 未授权时报给宿主的能力名

	shardCount    = 64
	recordSize    = 40
	missingMilli  = math.MinInt32
	maxDumpBytes  = 8 << 30
	retryAfterErr = 30 * time.Minute // 刷新失败后多久再试
	adjustMaxAge  = 20 * time.Hour
	refreshHour   = 18 // 每天 18:00（上海）之后认为当天的增量已经发布（T3 实测 2026-12-18：15:02 只到前一天，18:32 已含当天）
	fullFileName  = "daily-k.parquet"
	tenDFileName  = "daily-k-10d.parquet"
	adjFileName   = "adjustment-factors.parquet"
	fullMetaName  = "daily.json"
	stateName     = "state.json"
	refreshBudget = 2 * time.Hour
)

type barRec struct {
	date                   int32
	open, high, low, close float64 // open/high/low 缺失为 NaN
	volume, amount         float64 // 缺失为 NaN
}

type adjEvent struct {
	date                                  int32
	dividend, bonus, allotRatio, allotPrc float64
}

// fullMeta 描述当前的全量分片目录。
type fullMeta struct {
	Dir     string `json:"dir"`
	MinDate int32  `json:"minDate"`
	MaxDate int32  `json:"maxDate"`
	Rows    int64  `json:"rows"`
	BuiltAt string `json:"builtAt"`
}

// fetchTimes 记录增量和复权事件的下载时间（按插件时钟，不用文件修改时间）。
type fetchTimes struct {
	TenDAt time.Time `json:"tenDAt"`
	AdjAt  time.Time `json:"adjAt"`
}

type cacheState struct {
	full   *fullMeta
	tenD   map[uint32][]barRec
	tenMin int32
	tenMax int32
	tenAt  time.Time
	adj    map[uint32][]adjEvent
	adjAt  time.Time
}

type barsCache struct {
	dir       string
	enabled   bool
	client    func() *client
	download  *http.Client
	health    *mtplugin.Health
	now       func() time.Time
	runAsync  func(func()) // 测试里同步执行
	presignRe int          // 预签名地址过期（HTTP 403）时重新签名的次数

	mu          sync.Mutex
	loaded      bool
	state       cacheState
	refreshing  bool
	lastAttempt time.Time
	lastErr     string
}

func newBarsCache(dir string, enabled bool, getClient func() *client, transport http.RoundTripper, health *mtplugin.Health) *barsCache {
	return &barsCache{
		dir:       dir,
		enabled:   enabled,
		client:    getClient,
		download:  &http.Client{Transport: health.Transport(transport)},
		health:    health,
		now:       time.Now,
		runAsync:  func(f func()) { go f() },
		presignRe: 1,
	}
}

// resolveCacheDir 推出 data/plugin-cache/ths-finance/。宿主没有把缓存目录传给插件，只能从工作目录推：
// 插件的工作目录是 data/plugins/<插件ID>/<版本>/（老版本是 data/plugins/<插件ID>/）。
// 推不出来时退回工作目录下的 plugin-cache/（升级、回滚会删掉，只是兜底）。
func resolveCacheDir(override string) string {
	if s := strings.TrimSpace(override); s != "" {
		return s
	}
	wd, err := os.Getwd()
	if err != nil {
		return filepath.Join(os.TempDir(), "ths-finance-cache")
	}
	idDir := filepath.Dir(wd)
	if filepath.Base(filepath.Dir(idDir)) == "plugins" {
		return filepath.Join(filepath.Dir(filepath.Dir(idDir)), "plugin-cache", "ths-finance")
	}
	if filepath.Base(idDir) == "plugins" {
		return filepath.Join(filepath.Dir(idDir), "plugin-cache", "ths-finance")
	}
	return filepath.Join(wd, "plugin-cache")
}

// ---- 状态与触发 ----

func (b *barsCache) setEnabled(on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.enabled = on
}

func (b *barsCache) isEnabled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.enabled
}

// ensure 在日线请求时调用：第一次先从磁盘载入已有缓存，再按需在后台刷新。返回当前快照。
func (b *barsCache) ensure() cacheState {
	b.mu.Lock()
	if !b.loaded {
		b.loaded = true
		b.mu.Unlock()
		st := b.loadFromDisk()
		b.mu.Lock()
		b.state = st
	}
	st := b.state
	start := b.enabled && !b.refreshing && b.needsRefresh(st) &&
		(b.lastErr == "" || b.now().Sub(b.lastAttempt) >= retryAfterErr)
	if start {
		b.refreshing = true
		b.lastAttempt = b.now()
	}
	b.mu.Unlock()
	if start {
		b.runAsync(func() {
			ctx, cancel := context.WithTimeout(context.Background(), refreshBudget)
			defer cancel()
			err := b.refresh(ctx)
			b.mu.Lock()
			b.refreshing = false
			if err != nil {
				b.lastErr = err.Error()
				logf("日线缓存刷新失败：%s", b.lastErr)
			} else {
				b.lastErr = ""
			}
			b.mu.Unlock()
		})
	}
	return st
}

func (b *barsCache) needsRefresh(st cacheState) bool {
	now := b.now()
	return st.adj == nil || now.Sub(st.adjAt) > adjustMaxAge ||
		st.tenD == nil || st.tenAt.Before(lastCutoff(now)) ||
		st.full == nil || (st.tenD != nil && st.full.MaxDate < st.tenMin)
}

// lastCutoff 是最近一次“当天增量应已发布”的时刻（每天 18:00 上海时间）。
func lastCutoff(now time.Time) time.Time {
	n := now.In(shanghai)
	c := time.Date(n.Year(), n.Month(), n.Day(), refreshHour, 0, 0, 0, shanghai)
	if n.Before(c) {
		c = c.AddDate(0, 0, -1)
	}
	return c
}

// ready 表示可以出数：全量分片和复权事件都在，且全量和增量之间没有缺口。
func (st cacheState) ready() bool {
	return st.full != nil && st.adj != nil && (st.tenD == nil || st.full.MaxDate >= st.tenMin)
}

// statusText 给 health.check 的说明。
func (b *barsCache) statusText() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.enabled {
		return "日线缓存未开启"
	}
	st := b.state
	var parts []string
	switch {
	case st.ready():
		s := "日线缓存就绪（全量至 " + dayString(st.full.MaxDate)
		if st.tenD != nil {
			s += "，增量至 " + dayString(st.tenMax)
		}
		parts = append(parts, s+"）")
	case b.refreshing:
		parts = append(parts, "日线缓存下载中")
	case !b.loaded:
		parts = append(parts, "日线缓存在主程序第一次请求日线时开始下载")
	default:
		parts = append(parts, "日线缓存未就绪")
	}
	if b.refreshing && st.ready() {
		parts = append(parts, "正在更新")
	}
	if b.lastErr != "" {
		parts = append(parts, "上次更新失败："+clip(b.lastErr, 120))
	}
	return strings.Join(parts, "；")
}

func (b *barsCache) loadFromDisk() cacheState {
	var st cacheState
	if raw, err := os.ReadFile(filepath.Join(b.dir, fullMetaName)); err == nil {
		var m fullMeta
		if json.Unmarshal(raw, &m) == nil && m.Dir != "" && !strings.ContainsAny(m.Dir, `/\`) {
			if _, err := os.Stat(filepath.Join(b.dir, m.Dir, shardName(0))); err == nil {
				st.full = &m
			}
		}
	}
	b.cleanStaleShards(st.full)
	var times fetchTimes
	if raw, err := os.ReadFile(filepath.Join(b.dir, stateName)); err == nil {
		_ = json.Unmarshal(raw, &times)
	}
	if _, err := os.Stat(filepath.Join(b.dir, tenDFileName)); err == nil && !times.TenDAt.IsZero() {
		if m, lo, hi, err := loadDailyParquet(filepath.Join(b.dir, tenDFileName)); err == nil {
			st.tenD, st.tenMin, st.tenMax, st.tenAt = m, lo, hi, times.TenDAt
		} else {
			logf("读取增量日线缓存失败，将重新下载：%v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(b.dir, adjFileName)); err == nil && !times.AdjAt.IsZero() {
		if m, err := loadAdjustParquet(filepath.Join(b.dir, adjFileName)); err == nil {
			st.adj, st.adjAt = m, times.AdjAt
		} else {
			logf("读取复权事件缓存失败，将重新下载：%v", err)
		}
	}
	return st
}

func (b *barsCache) saveTimes() error {
	b.mu.Lock()
	t := fetchTimes{TenDAt: b.state.tenAt, AdjAt: b.state.adjAt}
	b.mu.Unlock()
	raw, _ := json.Marshal(t)
	return writeFileAtomic(filepath.Join(b.dir, stateName), raw)
}

// cleanStaleShards 删掉没被引用的旧分片目录和残留的临时文件（Windows 下正在读的文件删不掉，下次再删）。
func (b *barsCache) cleanStaleShards(cur *fullMeta) {
	entries, err := os.ReadDir(b.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		stale := strings.HasPrefix(name, ".download-") ||
			(strings.HasPrefix(name, "daily-") && e.IsDir() && (cur == nil || name != cur.Dir))
		if stale {
			_ = os.RemoveAll(filepath.Join(b.dir, name))
		}
	}
}

// ---- 刷新 ----

func (b *barsCache) refresh(ctx context.Context) error {
	if err := os.MkdirAll(b.dir, 0o755); err != nil {
		return fmt.Errorf("建缓存目录失败：%w", err)
	}
	b.mu.Lock()
	st := b.state
	b.mu.Unlock()
	now := b.now()
	if st.adj == nil || now.Sub(st.adjAt) > adjustMaxAge {
		path := filepath.Join(b.dir, adjFileName)
		if err := b.fetchDump(ctx, dumpAdjust, path); err != nil {
			return fmt.Errorf("复权事件：%w", err)
		}
		m, err := loadAdjustParquet(path)
		if err != nil {
			return fmt.Errorf("复权事件：%w", err)
		}
		b.update(func(s *cacheState) { s.adj, s.adjAt = m, b.now() })
		if err := b.saveTimes(); err != nil {
			return fmt.Errorf("记录下载时间失败：%w", err)
		}
	}
	if st.tenD == nil || st.tenAt.Before(lastCutoff(now)) {
		path := filepath.Join(b.dir, tenDFileName)
		if err := b.fetchDump(ctx, dumpDaily10d, path); err != nil {
			return fmt.Errorf("最近 10 日日线：%w", err)
		}
		m, lo, hi, err := loadDailyParquet(path)
		if err != nil {
			return fmt.Errorf("最近 10 日日线：%w", err)
		}
		b.update(func(s *cacheState) { s.tenD, s.tenMin, s.tenMax, s.tenAt = m, lo, hi, b.now() })
		if err := b.saveTimes(); err != nil {
			return fmt.Errorf("记录下载时间失败：%w", err)
		}
	}
	b.mu.Lock()
	st = b.state
	b.mu.Unlock()
	if st.full == nil || (st.tenD != nil && st.full.MaxDate < st.tenMin) {
		tmp := filepath.Join(b.dir, ".download-"+fullFileName)
		defer os.Remove(tmp)
		if err := b.fetchDump(ctx, dumpDaily, tmp); err != nil {
			return fmt.Errorf("全量日线：%w", err)
		}
		dirName := "daily-" + strconv.FormatInt(b.now().UnixNano(), 36)
		meta, err := buildShards(tmp, filepath.Join(b.dir, dirName))
		if err != nil {
			_ = os.RemoveAll(filepath.Join(b.dir, dirName))
			return fmt.Errorf("全量日线：%w", err)
		}
		meta.Dir, meta.BuiltAt = dirName, b.now().UTC().Format(time.RFC3339)
		raw, _ := json.Marshal(meta)
		if err := writeFileAtomic(filepath.Join(b.dir, fullMetaName), raw); err != nil {
			return fmt.Errorf("全量日线：%w", err)
		}
		_ = os.Remove(tmp)
		b.update(func(s *cacheState) { s.full = &meta })
		b.cleanStaleShards(&meta)
	}
	return nil
}

func (b *barsCache) update(f func(*cacheState)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f(&b.state)
}

type presigned struct {
	URL string `json:"presigned_url"`
}

// fetchDump 先换预签名地址，再下载到 dest（先写临时文件再改名）。预签名地址过期（HTTP 403）时重新签一次。
func (b *barsCache) fetchDump(ctx context.Context, endpoint, dest string) error {
	c := b.client()
	if c == nil {
		return mtplugin.NotConfigured("未配置")
	}
	for attempt := 0; ; attempt++ {
		var p presigned
		if err := c.get(ctx, endpoint, nil, capDailyBars, &p); err != nil {
			return err
		}
		u, err := url.Parse(strings.TrimSpace(p.URL))
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return errors.New("同花顺返回的下载地址不合法")
		}
		status, err := b.downloadTo(ctx, u.String(), dest)
		if status == http.StatusForbidden && attempt < b.presignRe {
			continue
		}
		return err
	}
}

func (b *barsCache) downloadTo(ctx context.Context, rawURL, dest string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, errors.New("构造下载请求失败")
	}
	req.Header.Set("User-Agent", userAgent) // 不带 X-api-key：预签名地址自带授权
	resp, err := b.download.Do(req)
	if err != nil {
		return 0, errors.New("下载失败：" + netReason(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return resp.StatusCode, fmt.Errorf("下载失败：HTTP %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".download-*.tmp")
	if err != nil {
		return resp.StatusCode, fmt.Errorf("建临时文件失败：%w", err)
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, maxDumpBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return resp.StatusCode, errors.New("下载中断：" + netReason(err))
	case n > maxDumpBytes:
		return resp.StatusCode, errors.New("下载文件超过 8GB，已放弃")
	case resp.ContentLength > 0 && n != resp.ContentLength:
		return resp.StatusCode, fmt.Errorf("下载不完整（%d/%d 字节）", n, resp.ContentLength)
	}
	if err := replaceFile(tmp.Name(), dest); err != nil {
		return resp.StatusCode, fmt.Errorf("保存下载文件失败：%w", err)
	}
	return resp.StatusCode, nil
}

func replaceFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	_ = os.Remove(dst) // Windows 下 Rename 不能覆盖已存在的文件
	return os.Rename(src, dst)
}

func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".download-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return replaceFile(tmp.Name(), path)
}

// ---- Parquet → 内存 / 分片 ----

var dailySpecs = []colSpec{
	{"thscode", colStr, true}, {"date_ms", colDate, true}, {"close_price", colNum, true},
	{"open_price", colNum, false}, {"high_price", colNum, false}, {"low_price", colNum, false},
	{"volume", colNum, false}, {"turnover", colNum, false},
}

// dailyRow 把一行日 K 解析成 (代码, 记录)；代码不是 6 位或收盘价缺失/非正的行丢掉。
func dailyRow(v []pqVal) (uint32, barRec, bool) {
	c, _, _ := strings.Cut(strings.TrimSpace(v[0].str), ".")
	if !v[0].ok || !code6RE.MatchString(c) || !v[1].ok || !v[2].ok || v[2].num <= 0 {
		return 0, barRec{}, false
	}
	n, _ := strconv.ParseUint(c, 10, 32)
	num := func(p pqVal) float64 {
		if !p.ok {
			return math.NaN()
		}
		return p.num
	}
	return uint32(n), barRec{date: v[1].day, close: v[2].num, open: num(v[3]), high: num(v[4]), low: num(v[5]), volume: num(v[6]), amount: num(v[7])}, true
}

func loadDailyParquet(path string) (map[uint32][]barRec, int32, int32, error) {
	out := map[uint32][]barRec{}
	var lo, hi int32
	err := scanParquet(path, dailySpecs, func(v []pqVal) error {
		code, rec, ok := dailyRow(v)
		if !ok {
			return nil
		}
		out[code] = append(out[code], rec)
		if lo == 0 || rec.date < lo {
			lo = rec.date
		}
		if rec.date > hi {
			hi = rec.date
		}
		return nil
	})
	if err != nil {
		return nil, 0, 0, err
	}
	if len(out) == 0 {
		return nil, 0, 0, errors.New("文件里没有可用的日线")
	}
	for k := range out {
		out[k] = sortBars(out[k])
	}
	return out, lo, hi, nil
}

var adjustSpecs = []colSpec{
	{"thscode", colStr, false}, {"ticker", colStr, false}, {"ex_date_ms", colDate, true},
	{"dividend_per_share", colNum, false}, {"per_share_bonus", colNum, false},
	{"allotment_ratio", colNum, false}, {"allotment_price", colNum, false},
}

func loadAdjustParquet(path string) (map[uint32][]adjEvent, error) {
	out := map[uint32][]adjEvent{}
	err := scanParquet(path, adjustSpecs, func(v []pqVal) error {
		var tk, th *string
		if v[1].ok {
			tk = &v[1].str
		}
		if v[0].ok {
			th = &v[0].str
		}
		c, ok := code6(tk, th)
		if !ok || !v[2].ok {
			return nil
		}
		n, _ := strconv.ParseUint(c, 10, 32)
		zero := func(p pqVal) float64 {
			if !p.ok {
				return 0
			}
			return p.num
		}
		out[uint32(n)] = append(out[uint32(n)], adjEvent{date: v[2].day, dividend: zero(v[3]), bonus: zero(v[4]), allotRatio: zero(v[5]), allotPrc: zero(v[6])})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("文件里没有可用的复权事件")
	}
	for k := range out {
		evs := out[k]
		sort.SliceStable(evs, func(i, j int) bool { return evs[i].date < evs[j].date })
	}
	return out, nil
}

func shardName(i int) string { return fmt.Sprintf("shard-%02d.bin", i) }

// buildShards 流式读取全量 Parquet，按 代码 % 64 追加到分片文件。每条记录 40 字节：
// 代码 uint32、日期 int32（yyyymmdd）、开高低收 int32（厘，缺失为 MinInt32）、成交量、成交额 float64（缺失为 NaN）。
func buildShards(src, dir string) (fullMeta, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fullMeta{}, err
	}
	files := make([]*os.File, shardCount)
	writers := make([]*bufio.Writer, shardCount)
	closeAll := func() {
		for _, f := range files {
			if f != nil {
				f.Close()
			}
		}
	}
	for i := range files {
		f, err := os.Create(filepath.Join(dir, shardName(i)))
		if err != nil {
			closeAll()
			return fullMeta{}, err
		}
		files[i], writers[i] = f, bufio.NewWriterSize(f, 128<<10)
	}
	var meta fullMeta
	var buf [recordSize]byte
	err := scanParquet(src, dailySpecs, func(v []pqVal) error {
		code, rec, ok := dailyRow(v)
		if !ok {
			return nil
		}
		encodeRecord(buf[:], code, rec)
		if _, err := writers[code%shardCount].Write(buf[:]); err != nil {
			return err
		}
		meta.Rows++
		if meta.MinDate == 0 || rec.date < meta.MinDate {
			meta.MinDate = rec.date
		}
		if rec.date > meta.MaxDate {
			meta.MaxDate = rec.date
		}
		return nil
	})
	for i, w := range writers {
		if ferr := w.Flush(); err == nil {
			err = ferr
		}
		if cerr := files[i].Close(); err == nil {
			err = cerr
		}
		files[i] = nil
	}
	if err != nil {
		return fullMeta{}, err
	}
	if meta.Rows == 0 {
		return fullMeta{}, errors.New("全量文件里没有可用的日线")
	}
	return meta, nil
}

func toMilli(p float64) int32 {
	if math.IsNaN(p) {
		return missingMilli
	}
	m := math.Round(p * 1000)
	if m <= missingMilli || m > math.MaxInt32 {
		return missingMilli
	}
	return int32(m)
}

func fromMilli(m int32) float64 {
	if m == missingMilli {
		return math.NaN()
	}
	return float64(m) / 1000
}

func encodeRecord(b []byte, code uint32, r barRec) {
	le := binary.LittleEndian
	le.PutUint32(b[0:], code)
	le.PutUint32(b[4:], uint32(r.date))
	le.PutUint32(b[8:], uint32(toMilli(r.open)))
	le.PutUint32(b[12:], uint32(toMilli(r.high)))
	le.PutUint32(b[16:], uint32(toMilli(r.low)))
	le.PutUint32(b[20:], uint32(toMilli(r.close)))
	le.PutUint64(b[24:], math.Float64bits(r.volume))
	le.PutUint64(b[32:], math.Float64bits(r.amount))
}

func decodeRecord(b []byte) (uint32, barRec) {
	le := binary.LittleEndian
	return le.Uint32(b[0:]), barRec{
		date:   int32(le.Uint32(b[4:])),
		open:   fromMilli(int32(le.Uint32(b[8:]))),
		high:   fromMilli(int32(le.Uint32(b[12:]))),
		low:    fromMilli(int32(le.Uint32(b[16:]))),
		close:  fromMilli(int32(le.Uint32(b[20:]))),
		volume: math.Float64frombits(le.Uint64(b[24:])),
		amount: math.Float64frombits(le.Uint64(b[32:])),
	}
}

// readCodes 从全量分片读出这些代码的全部日线（按日期升序）。
func (b *barsCache) readCodes(meta *fullMeta, codes []uint32) (map[uint32][]barRec, error) {
	want := map[uint32]bool{}
	byShard := map[uint32][]uint32{}
	for _, c := range codes {
		if !want[c] {
			want[c] = true
			byShard[c%shardCount] = append(byShard[c%shardCount], c)
		}
	}
	out := map[uint32][]barRec{}
	for shard := range byShard {
		raw, err := os.ReadFile(filepath.Join(b.dir, meta.Dir, shardName(int(shard))))
		if err != nil {
			return nil, fmt.Errorf("读取日线分片失败：%w", err)
		}
		for off := 0; off+recordSize <= len(raw); off += recordSize {
			code := binary.LittleEndian.Uint32(raw[off:])
			if want[code] {
				_, rec := decodeRecord(raw[off : off+recordSize])
				out[code] = append(out[code], rec)
			}
		}
	}
	for k := range out {
		out[k] = sortBars(out[k])
	}
	return out, nil
}

// sortBars 按日期升序排序并去重（同一天保留后出现的一条）。
func sortBars(bars []barRec) []barRec {
	sort.SliceStable(bars, func(i, j int) bool { return bars[i].date < bars[j].date })
	out := bars[:0]
	for _, r := range bars {
		if len(out) > 0 && out[len(out)-1].date == r.date {
			out[len(out)-1] = r
			continue
		}
		out = append(out, r)
	}
	return out
}

// mergeBars 用增量覆盖全量里同一天的记录。
func mergeBars(full, tenD []barRec) []barRec {
	if len(tenD) == 0 {
		return full
	}
	over := map[int32]bool{}
	for _, r := range tenD {
		over[r.date] = true
	}
	out := make([]barRec, 0, len(full)+len(tenD))
	for _, r := range full {
		if !over[r.date] {
			out = append(out, r)
		}
	}
	out = append(out, tenD...)
	return sortBars(out)
}
