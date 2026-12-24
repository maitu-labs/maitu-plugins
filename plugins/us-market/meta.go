package main

import (
	"time"
)

var nyLoc = mustLoc("America/New_York")

func mustLoc(name string) *time.Location {
	loc, err := time.LoadLocation(name) // SDK 内嵌了时区库，distroless 镜像里也能加载
	if err != nil {
		panic(err)
	}
	return loc
}

type session struct {
	Name  string `json:"name"`
	Open  string `json:"open"`
	Close string `json:"close"`
}

type priceTick struct {
	Below *float64 `json:"below,omitempty"`
	Tick  float64  `json:"tick"`
}

type marketMeta struct {
	Market          string      `json:"market"`
	Timezone        string      `json:"timezone"`
	Currency        string      `json:"currency"`
	Sessions        []session   `json:"sessions"`
	LotSize         int         `json:"lotSize"`
	PriceTicks      []priceTick `json:"priceTicks"`
	LimitRule       string      `json:"limitRule"`
	SameDayExit     bool        `json:"sameDayExit"`
	ColorConvention string      `json:"colorConvention"`
	Note            string      `json:"note,omitempty"`
	DataLicense     string      `json:"dataLicense,omitempty"`
}

const dataLicense = "非交易所授权数据：来自 Yahoo、腾讯、东财的免费公开接口，可能延迟或中断"

func usMeta() marketMeta {
	one := 1.0
	return marketMeta{
		Market:   "US",
		Timezone: "America/New_York",
		Currency: "USD",
		Sessions: []session{
			{Name: "pre", Open: "04:00", Close: "09:30"},
			{Name: "regular", Open: "09:30", Close: "16:00"},
			{Name: "post", Open: "16:00", Close: "20:00"},
		},
		LotSize:         1,
		PriceTicks:      []priceTick{{Below: &one, Tick: 0.0001}, {Tick: 0.01}},
		LimitRule:       "none",
		SameDayExit:     true,
		ColorConvention: "green_up",
		Note: "没有涨跌停；个股有涨跌幅暂停机制（LULD），全市场有熔断（标普500 跌 7%、13% 暂停 15 分钟，跌 20% 当天停止交易），" +
			"这些只作提示，不是价格上下限。1 股起买，当天买入可以当天卖出（保证金账户的日内交易另有 PDT 规则）。" +
			"日线日期按美东当地日期；报价只覆盖常规时段，盘前盘后显示最近一次常规时段价格。",
		DataLicense: dataLicense,
	}
}

// 报价的时段。
const (
	sessPre     = "pre"
	sessRegular = "regular"
	sessPost    = "post"
	sessClosed  = "closed"
)

// sessionAt 返回某一时刻美股所处的时段（按 NYSE 日历，含提前收盘）。
func sessionAt(t time.Time) string {
	ny := t.In(nyLoc)
	day := nyseDay(time.Date(ny.Year(), ny.Month(), ny.Day(), 0, 0, 0, 0, time.UTC))
	if !day.Open {
		return sessClosed
	}
	mins := ny.Hour()*60 + ny.Minute()
	closeMin := 16 * 60
	if day.EarlyClose != "" {
		closeMin = 13 * 60
	}
	postEnd := closeMin + 4*60
	switch {
	case mins >= 4*60 && mins < 9*60+30:
		return sessPre
	case mins >= 9*60+30 && mins < closeMin:
		return sessRegular
	case mins >= closeMin && mins < postEnd:
		return sessPost
	}
	return sessClosed
}

// latestSessionDate 返回最近一个已经开盘的常规时段的美东日期（当天 09:30 之前算上一场）；找不到时为空。
func latestSessionDate(now time.Time) string {
	ny := now.In(nyLoc)
	d := time.Date(ny.Year(), ny.Month(), ny.Day(), 0, 0, 0, 0, time.UTC)
	if ny.Hour()*60+ny.Minute() < 9*60+30 {
		d = d.AddDate(0, 0, -1)
	}
	for range 10 {
		if nyseDay(d).Open {
			return d.Format(time.DateOnly)
		}
		d = d.AddDate(0, 0, -1)
	}
	return ""
}

// nyDate 返回某一时刻的美东当地日期。
func nyDate(t time.Time) string { return t.In(nyLoc).Format(time.DateOnly) }

// nyMidnight 返回美东某日 00:00 的时刻。
func nyMidnight(date string) (time.Time, error) {
	return time.ParseInLocation(time.DateOnly, date, nyLoc)
}
