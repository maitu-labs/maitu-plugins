package main

import (
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// shanghai 是同花顺接口的时区（中国不实行夏令时，用固定时区即可，不依赖时区库）。
var shanghai = time.FixedZone("CST", 8*3600)

var (
	code6RE   = regexp.MustCompile(`^[0-9]{6}$`)
	hhmmRE    = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9](:[0-5][0-9])?$`)
	boardIDRE = regexp.MustCompile(`^[0-9A-Za-z]{1,12}\.[A-Za-z]{2}$`)
	reportRE  = regexp.MustCompile(`^(\d{4})-([1-4])$`)
)

// thsCode 把 6 位 A 股代码补上交易所后缀：92xxxx、4xxxxx、8xxxxx 为北交所，6/5/9 开头为上交所，0/1/2/3 开头为深交所。
func thsCode(code string) (string, bool) {
	if !code6RE.MatchString(code) {
		return "", false
	}
	switch {
	case strings.HasPrefix(code, "92"), code[0] == '4', code[0] == '8':
		return code + ".BJ", true
	case code[0] == '6', code[0] == '5', code[0] == '9':
		return code + ".SH", true
	default:
		return code + ".SZ", true
	}
}

// code6 从 ticker 或 thscode 里取 6 位代码，都取不到时返回 false（这一行要丢掉，宿主的 code 是必填）。
func code6(ticker, thscode *string) (string, bool) {
	if ticker != nil && code6RE.MatchString(strings.TrimSpace(*ticker)) {
		return strings.TrimSpace(*ticker), true
	}
	if thscode != nil {
		c, _, _ := strings.Cut(strings.TrimSpace(*thscode), ".")
		if code6RE.MatchString(c) {
			return c, true
		}
	}
	return "", false
}

// parseCodes 解析逗号分隔的 6 位代码，去重并保持顺序。
func parseCodes(s string) ([]string, bool) {
	var out []string
	for _, part := range strings.Split(s, ",") {
		c := strings.TrimSpace(part)
		if c == "" {
			continue
		}
		if !code6RE.MatchString(c) {
			return nil, false
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out, len(out) > 0
}

func parseDate(s string) (time.Time, bool) {
	t, err := time.ParseInLocation(time.DateOnly, s, shanghai)
	return t, err == nil
}

// dayMs 返回上海时区某日零点的毫秒时间戳（同花顺的 date_ms 口径）。
func dayMs(t time.Time) int64 {
	y, m, d := t.In(shanghai).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, shanghai).UnixMilli()
}

func msDate(ms int64) string { return time.UnixMilli(ms).In(shanghai).Format(time.DateOnly) }
func msTime(ms int64) string { return time.UnixMilli(ms).In(shanghai).Format(time.TimeOnly) }

// compactDate 把 20250620 或 2025-06-20 统一成 2025-06-20。文档示例是前一种，
// 真 Key 实测（2026-12-18，连板天梯 item[].date）上游实际给的是后一种，两种都认。
func compactDate(s string) (string, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{"20060102", time.DateOnly} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format(time.DateOnly), true
		}
	}
	return "", false
}

// hhmm 校验 HH:MM / HH:MM:SS；格式不对时丢掉这个字段（宿主遇到坏时间会整页拒绝）。
func hhmm(s *string) (string, bool) {
	if s == nil {
		return "", false
	}
	v := strings.TrimSpace(*s)
	return v, hhmmRE.MatchString(v)
}

// reportPeriodEnd 把 2025-1 这样的报告期转成报告期末日期。
func reportPeriodEnd(report string) (string, bool) {
	m := reportRE.FindStringSubmatch(report)
	if m == nil {
		return "", false
	}
	return m[1] + map[string]string{"1": "-03-31", "2": "-06-30", "3": "-09-30", "4": "-12-31"}[m[2]], true
}

// periodEndReport 是 reportPeriodEnd 的反向：只接受季末日期。
func periodEndReport(date string) (string, bool) {
	if len(date) != 10 {
		return "", false
	}
	q, ok := map[string]string{"03-31": "1", "06-30": "2", "09-30": "3", "12-31": "4"}[date[5:]]
	if !ok {
		return "", false
	}
	return date[:4] + "-" + q, true
}

// authTracker 记下当前 Key 未获授权的能力，health.check 里列给宿主；同一能力再次调用成功后移除。
type authTracker struct {
	mu     sync.Mutex
	denies map[string]bool
}

func (a *authTracker) denied(capability string) {
	if a == nil || capability == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.denies == nil {
		a.denies = map[string]bool{}
	}
	a.denies[capability] = true
}

func (a *authTracker) ok(capability string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.denies, capability)
}

func (a *authTracker) list() []string {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.denies))
	for c := range a.denies {
		out = append(out, c)
	}
	slices.Sort(out)
	return out
}
