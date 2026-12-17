package main

import (
	"time"
)

// NYSE 交易日历：按规则生成（NYSE Rule 7.2），再叠加临时休市。
//
//   - 节假日：元旦、马丁·路德·金日（1 月第 3 个周一）、总统日（2 月第 3 个周一）、耶稣受难日、
//     阵亡将士纪念日（5 月最后一个周一）、六月节（6 月 19 日，2022 年起）、独立日、劳动节（9 月第 1 个周一）、
//     感恩节（11 月第 4 个周四）、圣诞节。
//   - 固定日期的节日落在周六时提前到周五、落在周日时顺延到周一；但元旦落在周六时不在前一年 12 月 31 日休市。
//   - 13:00 提前收盘：独立日前一天（7 月 3 日是周一到周四时）、感恩节次日、平安夜（12 月 24 日是周一到周四时）。
//   - 临时休市（国丧日、飓风等）只能事后补进 specialClosures。

const earlyCloseTime = "13:00"

// specialClosures 是 2000 年以来的临时休市（交易所当地日期）。
var specialClosures = map[string]string{
	"2001-09-11": "9·11 事件休市",
	"2001-09-12": "9·11 事件休市",
	"2001-09-13": "9·11 事件休市",
	"2001-09-14": "9·11 事件休市",
	"2004-06-11": "里根国葬日",
	"2007-01-02": "福特国葬日",
	"2012-10-29": "飓风桑迪休市",
	"2012-10-30": "飓风桑迪休市",
	"2018-12-05": "老布什国葬日",
	"2025-01-09": "卡特国葬日",
}

type calDay struct {
	Date       string `json:"date"`
	Open       bool   `json:"open"`
	EarlyClose string `json:"earlyClose,omitempty"`
	Note       string `json:"note,omitempty"`
}

// nyseHolidays 返回某年的休市节假日（日期 → 名称），已按周末规则调整。
func nyseHolidays(year int) map[string]string {
	h := map[string]string{}
	add := func(t time.Time, name string) { h[t.Format(time.DateOnly)] = name }
	date := func(m time.Month, d int) time.Time { return time.Date(year, m, d, 0, 0, 0, 0, time.UTC) }

	// 元旦：周日顺延到周一；周六不补。
	if ny := date(time.January, 1); ny.Weekday() == time.Sunday {
		add(ny.AddDate(0, 0, 1), "元旦（顺延）")
	} else if ny.Weekday() != time.Saturday {
		add(ny, "元旦")
	}
	if year >= 1998 {
		add(nthWeekday(year, time.January, time.Monday, 3), "马丁·路德·金日")
	}
	add(nthWeekday(year, time.February, time.Monday, 3), "总统日")
	add(easter(year).AddDate(0, 0, -2), "耶稣受难日")
	add(lastWeekday(year, time.May, time.Monday), "阵亡将士纪念日")
	if year >= 2022 {
		observed(h, date(time.June, 19), "六月节")
	}
	observed(h, date(time.July, 4), "独立日")
	add(nthWeekday(year, time.September, time.Monday, 1), "劳动节")
	add(nthWeekday(year, time.November, time.Thursday, 4), "感恩节")
	observed(h, date(time.December, 25), "圣诞节")
	return h
}

// observed 处理固定日期节日的周末规则：周六提前到周五，周日顺延到周一。
func observed(h map[string]string, t time.Time, name string) {
	switch t.Weekday() {
	case time.Saturday:
		h[t.AddDate(0, 0, -1).Format(time.DateOnly)] = name + "（提前）"
	case time.Sunday:
		h[t.AddDate(0, 0, 1).Format(time.DateOnly)] = name + "（顺延）"
	default:
		h[t.Format(time.DateOnly)] = name
	}
}

// nyseEarlyCloses 返回某年 13:00 提前收盘的日子（日期 → 说明）。
func nyseEarlyCloses(year int) map[string]string {
	e := map[string]string{}
	if d := time.Date(year, time.July, 3, 0, 0, 0, 0, time.UTC); d.Weekday() >= time.Monday && d.Weekday() <= time.Thursday {
		e[d.Format(time.DateOnly)] = "独立日前一天，13:00 收盘"
	}
	e[nthWeekday(year, time.November, time.Thursday, 4).AddDate(0, 0, 1).Format(time.DateOnly)] = "感恩节次日，13:00 收盘"
	if d := time.Date(year, time.December, 24, 0, 0, 0, 0, time.UTC); d.Weekday() >= time.Monday && d.Weekday() <= time.Thursday {
		e[d.Format(time.DateOnly)] = "平安夜，13:00 收盘"
	}
	return e
}

// nyseDay 返回某个交易所当地日期的开市情况。
func nyseDay(d time.Time) calDay {
	ds := d.Format(time.DateOnly)
	day := calDay{Date: ds}
	if wd := d.Weekday(); wd == time.Saturday || wd == time.Sunday {
		return day
	}
	if note, ok := specialClosures[ds]; ok {
		day.Note = note
		return day
	}
	if note, ok := nyseHolidays(d.Year())[ds]; ok {
		day.Note = note
		return day
	}
	day.Open = true
	if note, ok := nyseEarlyCloses(d.Year())[ds]; ok {
		day.EarlyClose = earlyCloseTime
		day.Note = note
	}
	return day
}

func nthWeekday(year int, m time.Month, wd time.Weekday, n int) time.Time {
	t := time.Date(year, m, 1, 0, 0, 0, 0, time.UTC)
	for t.Weekday() != wd {
		t = t.AddDate(0, 0, 1)
	}
	return t.AddDate(0, 0, 7*(n-1))
}

func lastWeekday(year int, m time.Month, wd time.Weekday) time.Time {
	t := time.Date(year, m+1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	for t.Weekday() != wd {
		t = t.AddDate(0, 0, -1)
	}
	return t
}

// easter 用匿名公历算法（Meeus/Jones/Butcher）计算复活节日期。
func easter(year int) time.Time {
	a := year % 19
	b := year / 100
	c := year % 100
	d := b / 4
	e := b % 4
	f := (b + 8) / 25
	g := (b - f + 1) / 3
	h := (19*a + b - d - g + 15) % 30
	i := c / 4
	k := c % 4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 22*l) / 451
	month := (h + l - 7*m + 114) / 31
	day := (h+l-7*m+114)%31 + 1
	return time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
}
