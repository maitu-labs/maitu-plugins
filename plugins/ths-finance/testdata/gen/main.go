// gen 生成契约测试用的小样本 Parquet（列名与类型按同花顺 docs/api/market-dumps.md）：
//
//	go run ./plugins/ths-finance/testdata/gen
//
// 三个文件故意用不同的物理类型，覆盖插件的类型兼容：
//   - daily-k.parquet：价格 DOUBLE、date_ms INT64 毫秒（文档原样），多个行组；
//   - daily-k-10d.parquet：价格 DECIMAL(INT64, scale 3)、成交额 DECIMAL(定长字节, scale 2)、
//     成交量 INT64、date_ms 为 TIMESTAMP(微秒)、zstd 压缩；
//   - adjustment-factors.parquet：DOUBLE，配股列可空。
//
// 数据是编的，只用于测试解析与除权乘数计算。
package main

import (
	"log"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"
)

var cst = time.FixedZone("CST", 8*3600)

func dayMs(s string) int64 {
	t, err := time.ParseInLocation(time.DateOnly, s, cst)
	if err != nil {
		panic(err)
	}
	return t.UnixMilli()
}

type dailyRow struct {
	Thscode  *string  `parquet:"thscode,optional"`
	Currency string   `parquet:"currency"`
	Interval string   `parquet:"interval"`
	Adjusted string   `parquet:"adjusted"`
	DateMs   int64    `parquet:"date_ms"`
	Open     *float64 `parquet:"open_price,optional"`
	High     *float64 `parquet:"high_price,optional"`
	Low      *float64 `parquet:"low_price,optional"`
	Close    *float64 `parquet:"close_price,optional"`
	Volume   *float64 `parquet:"volume,optional"`
	Turnover *float64 `parquet:"turnover,optional"`
}

type tenDRow struct {
	Thscode  string   `parquet:"thscode"`
	Currency string   `parquet:"currency"`
	Interval string   `parquet:"interval"`
	Adjusted string   `parquet:"adjusted"`
	DateUs   int64    `parquet:"date_ms,timestamp(microsecond)"`
	Open     int64    `parquet:"open_price,decimal(3:18)"`
	High     int64    `parquet:"high_price,decimal(3:18)"`
	Low      int64    `parquet:"low_price,decimal(3:18)"`
	Close    int64    `parquet:"close_price,decimal(3:18)"`
	Volume   int64    `parquet:"volume"`
	Turnover [16]byte `parquet:"turnover,decimal(2:38)"`
}

type adjRow struct {
	Thscode    string   `parquet:"thscode"`
	Ticker     string   `parquet:"ticker"`
	ExDateMs   int64    `parquet:"ex_date_ms"`
	Dividend   float64  `parquet:"dividend_per_share"`
	Bonus      float64  `parquet:"per_share_bonus"`
	AllotRatio *float64 `parquet:"allotment_ratio,optional"`
	AllotPrice *float64 `parquet:"allotment_price,optional"`
	Currency   string   `parquet:"currency"`
}

func f(v float64) *float64 { return &v }
func s(v string) *string   { return &v }

func bar(code, date string, o, h, l, c, v, amt float64) dailyRow {
	return dailyRow{Thscode: s(code), Currency: "CNY", Interval: "1d", Adjusted: "none", DateMs: dayMs(date),
		Open: f(o), High: f(h), Low: f(l), Close: f(c), Volume: f(v), Turnover: f(amt)}
}

func dec16(unscaled int64) [16]byte {
	var out [16]byte
	b := big.NewInt(unscaled)
	if b.Sign() < 0 {
		b.Add(b, new(big.Int).Lsh(big.NewInt(1), 128))
	}
	raw := b.Bytes()
	copy(out[16-len(raw):], raw)
	return out
}

func write[T any](path string, rows []T, opts ...parquet.WriterOption) {
	fh, err := os.Create(path)
	if err != nil {
		log.Fatal(err)
	}
	w := parquet.NewGenericWriter[T](fh, opts...)
	if _, err := w.Write(rows); err != nil {
		log.Fatal(err)
	}
	if err := w.Close(); err != nil {
		log.Fatal(err)
	}
	if err := fh.Close(); err != nil {
		log.Fatal(err)
	}
	log.Printf("写出 %s（%d 行）", path, len(rows))
}

func main() {
	dir := filepath.Join("plugins", "ths-finance", "testdata")
	if len(os.Args) > 1 {
		dir = os.Args[1]
	}
	full := []dailyRow{
		// 600519：12-12 除息（每股派 23.957），12-15 的乘数 = 前收 ÷ (前收 − 23.957)。
		bar("600519.SH", "2026-12-08", 1500, 1510, 1490, 1505.5, 1200000, 1.8e9),
		bar("600519.SH", "2026-12-09", 1505, 1520, 1500, 1510.25, 1100000, 1.7e9),
		bar("600519.SH", "2026-12-10", 1510, 1515, 1495, 1500, 1000000, 1.5e9),
		bar("600519.SH", "2026-12-11", 1500, 1503, 1480, 1490, 900000, 1.3e9),
		bar("600519.SH", "2026-12-15", 1470, 1480, 1460, 1475, 950000, 1.4e9),
		// 000001：12-09 开盘价缺失（null），12-10 停牌（成交量 0）。
		bar("000001.SZ", "2026-12-08", 11.2, 11.4, 11.1, 11.3, 5e7, 5.6e8),
		{Thscode: s("000001.SZ"), Currency: "CNY", Interval: "1d", Adjusted: "none", DateMs: dayMs("2026-12-09"),
			High: f(11.5), Low: f(11.2), Close: f(11.45), Volume: f(4.8e7), Turnover: f(5.5e8)},
		bar("000001.SZ", "2026-12-10", 11.45, 11.45, 11.45, 11.45, 0, 0),
		bar("000001.SZ", "2026-12-11", 11.5, 11.6, 11.4, 11.55, 4e7, 4.6e8),
		// 920001：北交所新代码段。
		bar("920001.BJ", "2026-12-11", 20, 21, 19.5, 20.8, 3e6, 6.2e7),
		// 坏行：代码不是 6 位、代码为 null、收盘价为 null，都要被跳过。
		bar("T00018.SH", "2026-12-11", 1, 1, 1, 1, 1, 1),
		{Currency: "CNY", Interval: "1d", Adjusted: "none", DateMs: dayMs("2026-12-11"), Close: f(9)},
		{Thscode: s("600000.SH"), Currency: "CNY", Interval: "1d", Adjusted: "none", DateMs: dayMs("2026-12-11"), Open: f(9)},
	}
	write(filepath.Join(dir, "daily-k.parquet"), full, parquet.MaxRowsPerRowGroup(4))

	tenD := []tenDRow{
		// 覆盖全量的 12-15（收盘价更正为 1476.000），新增 12-16、12-17。
		{"600519.SH", "CNY", "1d", "none", dayMs("2026-12-15") * 1000, 1470000, 1480000, 1460000, 1476000, 950000, dec16(140000000000)},
		{"600519.SH", "CNY", "1d", "none", dayMs("2026-12-16") * 1000, 1476000, 1490000, 1470000, 1488500, 800000, dec16(119000000000)},
		{"600519.SH", "CNY", "1d", "none", dayMs("2026-12-17") * 1000, 1488000, 1495000, 1480000, 1492000, 700000, dec16(104400000000)},
		{"000001.SZ", "CNY", "1d", "none", dayMs("2026-12-17") * 1000, 11550, 11700, 11500, 11650, 42000000, dec16(48900000000)},
	}
	write(filepath.Join(dir, "daily-k-10d.parquet"), tenD, parquet.Compression(&zstd.Codec{}))

	adj := []adjRow{
		{Thscode: "600519.SH", Ticker: "600519", ExDateMs: dayMs("2026-12-12"), Dividend: 23.957, Currency: "CNY"},
		{Thscode: "600519.SH", Ticker: "600519", ExDateMs: dayMs("2015-07-17"), Dividend: 4.374, Bonus: 0.1, Currency: "CNY"},
		// 000001：12-11 10 送 2 并按 10 配 1（配股价 8 元）。
		{Thscode: "000001.SZ", Ticker: "000001", ExDateMs: dayMs("2026-12-11"), Bonus: 0.2, AllotRatio: f(0.1), AllotPrice: f(8), Currency: "CNY"},
	}
	write(filepath.Join(dir, "adjustment-factors.parquet"), adj)
}
