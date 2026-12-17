package main

import (
	"slices"
	"testing"
	"time"
)

// NYSE 公布的 2020–2027 年休市日与 13:00 提前收盘日（含 2025-01-09 卡特国葬日）。
var nyseClosed = map[int][]string{
	2020: {"2020-01-01", "2020-01-20", "2020-02-17", "2020-04-10", "2020-05-25", "2020-07-03", "2020-09-07", "2020-11-26", "2020-12-25"},
	2021: {"2021-01-01", "2021-01-18", "2021-02-15", "2021-04-02", "2021-05-31", "2021-07-05", "2021-09-06", "2021-11-25", "2021-12-24"},
	2022: {"2022-01-17", "2022-02-21", "2022-04-15", "2022-05-30", "2022-06-20", "2022-07-04", "2022-09-05", "2022-11-24", "2022-12-26"},
	2023: {"2023-01-02", "2023-01-16", "2023-02-20", "2023-04-07", "2023-05-29", "2023-06-19", "2023-07-04", "2023-09-04", "2023-11-23", "2023-12-25"},
	2024: {"2024-01-01", "2024-01-15", "2024-02-19", "2024-03-29", "2024-05-27", "2024-06-19", "2024-07-04", "2024-09-02", "2024-11-28", "2024-12-25"},
	2025: {"2025-01-01", "2025-01-09", "2025-01-20", "2025-02-17", "2025-04-18", "2025-05-26", "2025-06-19", "2025-07-04", "2025-09-01", "2025-11-27", "2025-12-25"},
	2026: {"2026-01-01", "2026-01-19", "2026-02-16", "2026-04-03", "2026-05-25", "2026-06-19", "2026-07-03", "2026-09-07", "2026-11-26", "2026-12-25"},
	2027: {"2027-01-01", "2027-01-18", "2027-02-15", "2027-03-26", "2027-05-31", "2027-06-18", "2027-07-05", "2027-09-06", "2027-11-25", "2027-12-24"},
}

var nyseEarly = map[int][]string{
	2020: {"2020-11-27", "2020-12-24"},
	2021: {"2021-11-26"},
	2022: {"2022-11-25"},
	2023: {"2023-07-03", "2023-11-24"},
	2024: {"2024-07-03", "2024-11-29", "2024-12-24"},
	2025: {"2025-07-03", "2025-11-28", "2025-12-24"},
	2026: {"2026-11-27", "2026-12-24"},
	2027: {"2027-11-26"},
}

func TestNYSECalendar2020To2027(t *testing.T) {
	for year := 2020; year <= 2027; year++ {
		var closed, early []string
		for d := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC); d.Year() == year; d = d.AddDate(0, 0, 1) {
			day := nyseDay(d)
			wd := d.Weekday()
			if !day.Open && wd != time.Saturday && wd != time.Sunday {
				closed = append(closed, day.Date)
				if day.Note == "" {
					t.Errorf("%s 休市但没有说明", day.Date)
				}
			}
			if day.EarlyClose != "" {
				if day.EarlyClose != "13:00" || !day.Open {
					t.Errorf("%s 提前收盘信息不对：%+v", day.Date, day)
				}
				early = append(early, day.Date)
			}
		}
		if !slices.Equal(closed, nyseClosed[year]) {
			t.Errorf("%d 年休市日\n得到 %v\n应为 %v", year, closed, nyseClosed[year])
		}
		if !slices.Equal(early, nyseEarly[year]) {
			t.Errorf("%d 年提前收盘\n得到 %v\n应为 %v", year, early, nyseEarly[year])
		}
	}
}

func TestEaster(t *testing.T) {
	for _, c := range []struct{ year, month, day int }{{2024, 3, 31}, {2025, 4, 20}, {2026, 4, 5}, {2027, 3, 28}, {2000, 4, 23}, {2038, 4, 25}} {
		got := easter(c.year)
		if got.Month() != time.Month(c.month) || got.Day() != c.day {
			t.Errorf("%d 年复活节应为 %d-%d，得到 %s", c.year, c.month, c.day, got.Format(time.DateOnly))
		}
	}
}

// 夏令时切换：2026 年 3 月 8 日（周日）开始、11 月 1 日（周日）结束。常规时段始终是美东 09:30–16:00，
// 换算到 UTC（以及北京时间）会差一个小时。
func TestSessionAcrossDST(t *testing.T) {
	cases := []struct {
		utc  string
		want string
	}{
		{"2026-03-06T14:29:00Z", sessPre},     // 冬令时周五：09:29 EST
		{"2026-03-06T14:30:00Z", sessRegular}, // 09:30 EST（北京 22:30）
		{"2026-03-06T21:00:00Z", sessPost},    // 16:00 EST
		{"2026-03-09T13:30:00Z", sessRegular}, // 夏令时周一：09:30 EDT（北京 21:30）
		{"2026-03-09T13:29:00Z", sessPre},
		{"2026-03-09T20:00:00Z", sessPost}, // 16:00 EDT
		{"2026-03-09T23:59:00Z", sessPost}, // 19:59 EDT
		{"2026-03-10T00:00:00Z", sessClosed},
		{"2026-10-30T13:30:00Z", sessRegular}, // 夏令时最后一个周五
		{"2026-11-02T13:30:00Z", sessPre},     // 冬令时周一 08:30 EST
		{"2026-11-02T14:30:00Z", sessRegular},
		{"2026-11-27T17:59:00Z", sessRegular}, // 感恩节次日 12:59 EST
		{"2026-11-27T18:00:00Z", sessPost},    // 13:00 提前收盘
		{"2026-11-27T22:00:00Z", sessClosed},  // 提前收盘日盘后到 17:00
		{"2026-11-26T15:00:00Z", sessClosed},  // 感恩节
		{"2026-12-19T15:00:00Z", sessClosed},  // 周六
	}
	for _, c := range cases {
		ts, err := time.Parse(time.RFC3339, c.utc)
		if err != nil {
			t.Fatal(err)
		}
		if got := sessionAt(ts); got != c.want {
			t.Errorf("%s 应为 %s，得到 %s", c.utc, c.want, got)
		}
	}
}

func TestCalendarParams(t *testing.T) {
	r, err := calendar(calendarParams{Market: "US", From: "2026-12-24", To: "2026-12-26"})
	if err != nil || len(r.Days) != 3 || !r.Days[0].Open || r.Days[0].EarlyClose != "13:00" || r.Days[1].Open || r.Days[2].Open {
		t.Fatalf("2026-12-24..26 不对：%+v %v", r, err)
	}
	if _, err := calendar(calendarParams{Market: "US", From: "2020-01-01", To: "2026-01-01"}); err == nil {
		t.Fatal("超过 1200 天应报错")
	}
	if _, err := calendar(calendarParams{Market: "HK", From: "2026-01-01", To: "2026-01-02"}); err == nil {
		t.Fatal("非 US 市场应报错")
	}
	if _, err := calendar(calendarParams{Market: "US", From: "2026-01-03", To: "2026-01-02"}); err == nil {
		t.Fatal("倒置区间应报错")
	}
}
