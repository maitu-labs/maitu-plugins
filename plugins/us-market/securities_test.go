package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mistquay/market-thermometer-plugins/sdk/schema"
)

func TestSymbolMapping(t *testing.T) {
	cases := []struct {
		sym     string
		v       venue
		yahoo   string
		tqt     string
		tkline  string
		emSecID string
	}{
		{"AAPL", venueNasdaq, "AAPL", "usAAPL", "usAAPL.OQ", "105.AAPL"},
		{"BABA", venueNYSE, "BABA", "usBABA", "usBABA.N", "106.BABA"},
		{"BRK.B", venueNYSE, "BRK-B", "usBRK.B", "usBRK.B.N", "106.BRK_B"},
		{"SPY", venueOther, "SPY", "usSPY", "usSPY.AM", "107.SPY"},
		{"SPX", venueUnknown, "^GSPC", "usINX", "", "100.SPX"},
		{"NDX", venueUnknown, "^NDX", "usNDX", "", "100.NDX100"},
		{"DJI", venueUnknown, "^DJI", "usDJI", "", "100.DJIA"},
		{"IXIC", venueUnknown, "^IXIC", "usIXIC", "", "100.NDX"},
		{"SOX", venueUnknown, "^SOX", "", "", ""},
	}
	for _, c := range cases {
		if got := yahooSymbol(c.sym); got != c.yahoo {
			t.Errorf("%s Yahoo 写法 %q，应为 %q", c.sym, got, c.yahoo)
		}
		if got := tencentQuoteCode(c.sym); got != c.tqt {
			t.Errorf("%s 腾讯报价写法 %q，应为 %q", c.sym, got, c.tqt)
		}
		if got := tencentKlineCode(c.sym, c.v); got != c.tkline {
			t.Errorf("%s 腾讯 K 线写法 %q，应为 %q", c.sym, got, c.tkline)
		}
		got := emSecIDs(c.sym, c.v)
		if c.emSecID == "" && got != nil || c.emSecID != "" && !slices.Equal(got, []string{c.emSecID}) {
			t.Errorf("%s 东财 secid %v，应为 %q", c.sym, got, c.emSecID)
		}
	}
	if got := emSecIDs("BRK.B", venueUnknown); !slices.Equal(got, []string{"105.BRK_B", "106.BRK_B", "107.BRK_B"}) {
		t.Errorf("交易所未知时三个都试：%v", got)
	}
	for in, want := range map[string]string{"aapl": "AAPL", "^GSPC": "SPX", "spx": "SPX", "^ndx": "NDX", "brk.b": "BRK.B", "^FOO": "", "a b": "", "": ""} {
		if got := normalizeSymbol(in); got != want {
			t.Errorf("normalizeSymbol(%q) = %q，应为 %q", in, got, want)
		}
	}
	for in, want := range map[string]struct {
		sym string
		v   venue
	}{
		"AAPL.OQ": {"AAPL", venueNasdaq}, "BRK.B.N": {"BRK.B", venueNYSE}, "SPY.AM": {"SPY", venueOther}, ".INX": {"SPX", venueUnknown}, "aapl.oq": {"AAPL", venueNasdaq},
	} {
		sym, v := splitTencentCode(in)
		if sym != want.sym || v != want.v {
			t.Errorf("splitTencentCode(%q) = %q %v", in, sym, v)
		}
	}
	if emSymbol(106, "BRK_B") != "BRK.B" || emSymbol(100, "NDX100") != "NDX" || emSymbol(100, "FOO") != "" {
		t.Error("东财代码还原错误")
	}
}

func TestParseEMListDash(t *testing.T) {
	body := `{"rc":0,"data":{"diff":[{"f2":24247.44,"f5":3511964416,"f6":"-","f12":"NDX","f13":100,"f14":"纳斯达克","f15":"-","f16":23860.51,"f17":23881.12,"f18":23448.5,"f124":1797524829},{"f2":"-","f12":"XYZ","f13":105,"f124":1797524829}]}}`
	got, err := parseEMList([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	q, ok := got["IXIC"]
	if len(got) != 1 || !ok || q.Amount != 0 || q.High != 0 || q.Price != 24247.44 || q.TS != 1797524829000 {
		t.Fatalf("东财用 - 表示缺失，没有价格的要去掉：%+v", got)
	}
}

func TestParseSmartbox(t *testing.T) {
	body := `v_hint="us~aapl.oq~苹果~pg~GP^us~brk.b.n~伯克希尔b~bkxeb~GP^us~brkcd.ps~arizona standard copper inc~*~GP^us~aapy.am~苹果期权收益etfkurv~pgqqsyetfkurv~GP^hk~00700~腾讯~tx~GP"`
	hits := parseSmartbox([]byte(body))
	if len(hits) != 3 {
		t.Fatalf("场外 .ps 与非美股要去掉：%+v", hits)
	}
	if hits[0] != (smartHit{Symbol: "AAPL", NameCn: "苹果", Venue: venueNasdaq}) || hits[1].Symbol != "BRK.B" || hits[1].Venue != venueNYSE || !hits[2].ETF {
		t.Fatalf("解析不对：%+v", hits)
	}
	if parseSmartbox([]byte(`v_hint="N"`)) != nil {
		t.Fatal("没有结果时应为空")
	}
}

func TestParseDirectory(t *testing.T) {
	nl := "Symbol|Security Name|Market Category|Test Issue|Financial Status|Round Lot Size|ETF|NextShares\n" +
		"AAPL|Apple Inc. - Common Stock|Q|N|N|100|N|N\n" +
		"QQQ|Invesco QQQ Trust, Series 1|G|N|N|100|Y|N\n" +
		"ABCDW|ABCD Corp - Warrant|S|N|N|100|N|N\n" +
		"ZXZZT|NASDAQ TEST STOCK|G|Y|N|100|N|N\n" +
		"PDD|PDD Holdings Inc. - American Depositary Shares, each representing four Class A Ordinary Shares|Q|N|N|100|N|N\n" +
		"File Creation Time: 1217202611:01|||||||\n"
	ol := "ACT Symbol|Security Name|Exchange|CQS Symbol|ETF|Round Lot Size|Test Issue|NASDAQ Symbol\n" +
		"BRK.B|Berkshire Hathaway Inc. New Common Stock|N|BRK.B|N|40|N|BRK.B\n" +
		"ABR$D|Arbor Realty Trust 6.375% Series D Preferred|N|ABRpD|N|100|N|ABR-D\n" +
		"AAC.U|Ares Acquisition Corporation III Units, each consisting of one share|N|AAC.U|N|100|N|AAC=\n" +
		"SPY|State Street SPDR S&P 500 ETF Trust|P|SPY|Y|40|N|SPY\n" +
		"ACU|Acme United Corporation. Common Stock|A|ACU|N|100|N|ACU\n" +
		"BABA|Alibaba Group Holding Limited American Depositary Shares each representing eight Ordinary share|N|BABA|N|100|N|BABA\n" +
		"ZEXIT|IEX Test Company|V|ZEXIT|N|100|Y|ZEXIT\n" +
		"File Creation Time: 1217202611:01||||||\n"
	got := map[string]dirEntry{}
	for _, e := range append(parseNasdaqListed(nl), parseOtherListed(ol)...) {
		got[e.Symbol] = e
	}
	want := map[string]struct {
		typ, exch, name string
		v               venue
	}{
		"AAPL":  {"stock", "NASDAQ", "Apple Inc.", venueNasdaq},
		"QQQ":   {"etf", "NASDAQ", "Invesco QQQ Trust, Series 1", venueNasdaq},
		"PDD":   {"adr", "NASDAQ", "PDD Holdings Inc.", venueNasdaq},
		"BRK.B": {"stock", "NYSE", "Berkshire Hathaway Inc. New", venueNYSE},
		"SPY":   {"etf", "NYSE Arca", "State Street SPDR S&P 500 ETF Trust", venueOther},
		"ACU":   {"stock", "NYSE American", "Acme United Corporation.", venueOther},
		"BABA":  {"adr", "NYSE", "Alibaba Group Holding Limited", venueNYSE},
	}
	if len(got) != len(want) {
		t.Fatalf("权证、单位、优先股、测试证券要去掉：%v", got)
	}
	for sym, w := range want {
		e := got[sym]
		if e.Type != w.typ || e.Exchange != w.exch || e.NameEn != w.name || e.venue != w.v || e.Lot != 1 || e.Currency != "USD" {
			t.Errorf("%s 解析不对：%+v", sym, e)
		}
	}
}

// fakeDirectory 生成足够大的目录（少于 1000 条会被当作格式异常），用来测分页。
func fakeDirectory(n int) (string, string) {
	var nl, ol strings.Builder
	nl.WriteString("Symbol|Security Name|Market Category|Test Issue|Financial Status|Round Lot Size|ETF|NextShares\n")
	nl.WriteString("AAPL|Apple Inc. - Common Stock|Q|N|N|100|N|N\nNVDA|NVIDIA Corporation - Common Stock|Q|N|N|100|N|N\nQQQ|Invesco QQQ Trust, Series 1|G|N|N|100|Y|N\n")
	for i := range n {
		fmt.Fprintf(&nl, "Z%04d|Filler Company %d - Common Stock|S|N|N|100|N|N\n", i, i)
	}
	nl.WriteString("File Creation Time: 1217202611:01|||||||\n")
	ol.WriteString("ACT Symbol|Security Name|Exchange|CQS Symbol|ETF|Round Lot Size|Test Issue|NASDAQ Symbol\n")
	ol.WriteString("BABA|Alibaba Group Holding Limited American Depositary Shares|N|BABA|N|100|N|BABA\nBRK.B|Berkshire Hathaway Inc. New Common Stock|N|BRK.B|N|40|N|BRK.B\nBRK.A|Berkshire Hathaway Inc. Common Stock|N|BRK.A|N|1|N|BRK.A\nSPY|SPDR S&P 500 ETF Trust|P|SPY|Y|40|N|SPY\n")
	ol.WriteString("File Creation Time: 1217202611:01||||||\n")
	return nl.String(), ol.String()
}

func TestListPagingAndNames(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	nl, ol := fakeDirectory(6000)
	f.nasdaq = map[string]string{"nasdaqlisted.txt": nl, "otherlisted.txt": ol}
	var all []security
	cursor, pages := "", 0
	for {
		r, err := s.list(context.Background(), listParams{Market: "US", Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(schema.MarketSource, "securities.list.result", r); err != nil {
			t.Fatal(err)
		}
		all = append(all, r.Items...)
		pages++
		if r.NextCursor == "" {
			break
		}
		cursor = r.NextCursor
	}
	if pages != 2 || len(all) != 6000+7+len(usIndices) {
		t.Fatalf("分页不对：%d 页 %d 条", pages, len(all))
	}
	by := map[string]security{}
	for _, sec := range all {
		by[sec.Symbol] = sec
	}
	if by["BABA"].NameCn != "阿里巴巴" || by["AAPL"].NameCn != "苹果" || by["SPX"].Type != "index" || by["SPX"].NameCn != "标普500" {
		t.Fatalf("常用标的应补上中文名，指数应在清单里：%+v %+v %+v", by["BABA"], by["AAPL"], by["SPX"])
	}
	// 第二次取清单不再拉目录（12 小时内有效）。
	hits := f.hitsOf("nasdaq")
	if _, err := s.list(context.Background(), listParams{Market: "US"}); err != nil {
		t.Fatal(err)
	}
	if f.hitsOf("nasdaq") != hits {
		t.Fatal("目录应缓存")
	}
	if _, err := s.list(context.Background(), listParams{Market: "US", Cursor: "abc"}); err == nil {
		t.Fatal("非法游标应报错")
	}
}

func TestSearch(t *testing.T) {
	f, s, _ := testService(t, regularNow, nil)
	nl, ol := fakeDirectory(1200)
	f.nasdaq = map[string]string{"nasdaqlisted.txt": nl, "otherlisted.txt": ol}
	f.smart = `v_hint="us~aapl.oq~苹果~pg~GP^us~aapy.am~苹果期权收益etf~pgqqsyetf~GP"`
	check := func(q string, want ...string) searchResult {
		t.Helper()
		r, err := s.search(context.Background(), searchParams{Market: "US", Q: q, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(schema.MarketSource, "securities.search.result", r); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, it := range r.Items {
			got = append(got, it.Symbol)
		}
		if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
			t.Fatalf("搜 %q 得到 %v，开头应为 %v", q, got, want)
		}
		return r
	}
	r := check("苹果", "AAPL", "AAPY")
	if r.Items[0].NameCn != "苹果" || r.Items[0].Exchange != "NASDAQ" || r.Items[1].Type != "etf" {
		t.Fatalf("中文搜索应合并目录信息：%+v", r.Items)
	}
	check("brk", "BRK.A", "BRK.B")
	check("BRK.B", "BRK.B")
	check("^GSPC", "SPX")
	check("nvidia", "NVDA")
	hits := f.hitsOf("smart")
	check("苹果", "AAPL")
	if f.hitsOf("smart") != hits {
		t.Fatal("smartbox 结果应缓存 10 分钟")
	}
	if _, err := s.search(context.Background(), searchParams{Market: "US", Q: " "}); err == nil {
		t.Fatal("空搜索词应报错")
	}
}
