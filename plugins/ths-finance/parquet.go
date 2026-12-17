package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/format"
)

// 读取同花顺 Market Dumps 的 Parquet 文件（纯 Go，CGO_ENABLED=0 可编译）。
//
// 文档只给了列名和“number / long / string”这样的类型，没给物理类型和行序，所以按列名读、按物理类型兼容：
// 数值列接受 DOUBLE / FLOAT / INT32 / INT64 和 DECIMAL（INT32、INT64、定长或变长字节）；
// 日期列接受毫秒时间戳（含 TIMESTAMP 逻辑类型的各种精度）、DATE、yyyymmdd 整数和日期字符串。
// 遇到认不出的类型直接报错，不把认不出的值当成 0。

type colKind int

const (
	colNum colKind = iota
	colStr
	colDate // 结果为 yyyymmdd 整数（上海日期）
)

type colSpec struct {
	name     string
	kind     colKind
	required bool
}

// pqVal 是一个单元格：ok 为 false 表示 null 或缺列。
type pqVal struct {
	num float64
	str string
	day int32
	ok  bool
}

type pqConv func(v parquet.Value) (pqVal, error)

// scanParquet 逐行读取指定列，fn 收到的切片与 specs 一一对应（每次回调复用同一切片）。
func scanParquet(path string, specs []colSpec, fn func(vals []pqVal) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	pf, err := parquet.OpenFile(f, st.Size())
	if err != nil {
		return fmt.Errorf("不是有效的 Parquet 文件：%w", err)
	}
	return scanFile(pf, specs, fn)
}

func scanFile(pf *parquet.File, specs []colSpec, fn func(vals []pqVal) error) error {
	schema := pf.Schema()
	idx := make([]int, len(specs))
	convs := make([]pqConv, len(specs))
	for i, s := range specs {
		leaf, ok := schema.Lookup(s.name)
		if !ok || leaf.Node == nil {
			if s.required {
				return fmt.Errorf("Parquet 缺少列 %s", s.name)
			}
			idx[i] = -1
			continue
		}
		if leaf.MaxRepetitionLevel > 0 {
			return fmt.Errorf("Parquet 列 %s 是重复列，不支持", s.name)
		}
		conv, err := converter(s, leaf.Node.Type())
		if err != nil {
			return err
		}
		idx[i], convs[i] = leaf.ColumnIndex, conv
	}
	buf := make([]parquet.Row, 512)
	out := make([]pqVal, len(specs))
	for _, rg := range pf.RowGroups() {
		if err := scanRowGroup(rg, buf, idx, convs, out, fn); err != nil {
			return err
		}
	}
	return nil
}

func scanRowGroup(rg parquet.RowGroup, buf []parquet.Row, idx []int, convs []pqConv, out []pqVal, fn func([]pqVal) error) error {
	rows := rg.Rows()
	defer rows.Close()
	for {
		n, err := rows.ReadRows(buf)
		for _, r := range buf[:n] {
			for i, col := range idx {
				out[i] = pqVal{}
				if col < 0 {
					continue
				}
				v, found := valueAt(r, col)
				if !found || v.IsNull() {
					continue
				}
				val, cerr := convs[i](v)
				if cerr != nil {
					return cerr
				}
				out[i] = val
			}
			if ferr := fn(out); ferr != nil {
				return ferr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("读取 Parquet 失败：%w", err)
		}
		if n == 0 {
			return nil
		}
	}
}

// valueAt 取一行里某列的值。平铺的 schema 每列恰好一个值，按列号排列；不一致时退回逐个查找。
func valueAt(r parquet.Row, col int) (parquet.Value, bool) {
	if col < len(r) && r[col].Column() == col {
		return r[col], true
	}
	for _, v := range r {
		if v.Column() == col {
			return v, true
		}
	}
	return parquet.Value{}, false
}

func converter(s colSpec, t parquet.Type) (pqConv, error) {
	var lt *format.LogicalType
	if t != nil {
		lt = t.LogicalType()
	}
	var dec *format.DecimalType
	var ts *format.TimestampType
	isDate := false
	if lt != nil {
		switch v := lt.Value.(type) {
		case *format.DecimalType:
			dec = v
		case *format.TimestampType:
			ts = v
		case *format.DateType:
			isDate = true
		}
	}
	switch s.kind {
	case colStr:
		return func(v parquet.Value) (pqVal, error) {
			switch v.Kind() {
			case parquet.ByteArray, parquet.FixedLenByteArray:
				return pqVal{str: string(v.ByteArray()), ok: true}, nil
			case parquet.Int32:
				return pqVal{str: strconv.FormatInt(int64(v.Int32()), 10), ok: true}, nil
			case parquet.Int64:
				return pqVal{str: strconv.FormatInt(v.Int64(), 10), ok: true}, nil
			}
			return pqVal{}, fmt.Errorf("Parquet 列 %s 的类型 %s 不是字符串", s.name, v.Kind())
		}, nil
	case colNum:
		return func(v parquet.Value) (pqVal, error) {
			f, err := numValue(v, dec)
			if err != nil {
				return pqVal{}, fmt.Errorf("Parquet 列 %s：%w", s.name, err)
			}
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return pqVal{}, nil
			}
			return pqVal{num: f, ok: true}, nil
		}, nil
	case colDate:
		return func(v parquet.Value) (pqVal, error) {
			d, err := dateValue(v, ts, isDate)
			if err != nil {
				return pqVal{}, fmt.Errorf("Parquet 列 %s：%w", s.name, err)
			}
			return pqVal{day: d, ok: true}, nil
		}, nil
	}
	return nil, fmt.Errorf("未知列类型")
}

func numValue(v parquet.Value, dec *format.DecimalType) (float64, error) {
	scale := 0.0
	if dec != nil {
		scale = math.Pow10(int(dec.Scale))
	}
	div := func(x float64) float64 {
		if scale != 0 {
			return x / scale
		}
		return x
	}
	switch v.Kind() {
	case parquet.Double:
		return v.Double(), nil
	case parquet.Float:
		return float64(v.Float()), nil
	case parquet.Int32:
		return div(float64(v.Int32())), nil
	case parquet.Int64:
		return div(float64(v.Int64())), nil
	case parquet.ByteArray, parquet.FixedLenByteArray:
		b := v.ByteArray()
		if dec != nil {
			// DECIMAL 的字节形式：大端二进制补码。
			n := new(big.Int).SetBytes(b)
			if len(b) > 0 && b[0]&0x80 != 0 {
				n.Sub(n, new(big.Int).Lsh(big.NewInt(1), uint(len(b)*8)))
			}
			f, _ := new(big.Float).SetInt(n).Float64()
			return div(f), nil
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
		if err != nil {
			return 0, fmt.Errorf("值 %q 不是数字", clip(string(b), 20))
		}
		return f, nil
	}
	return 0, fmt.Errorf("类型 %s 不是数值", v.Kind())
}

func dateValue(v parquet.Value, ts *format.TimestampType, isDate bool) (int32, error) {
	var t time.Time
	switch v.Kind() {
	case parquet.Int64:
		n := v.Int64()
		unit := time.Millisecond
		if ts != nil && ts.Unit.Value != nil {
			unit = ts.Unit.Value.Duration()
		}
		t = time.Unix(0, 0).Add(time.Duration(n) * unit)
		if unit == time.Millisecond {
			t = time.UnixMilli(n)
		}
	case parquet.Int32:
		n := v.Int32()
		switch {
		case isDate:
			t = time.Unix(int64(n)*86400, 0).UTC()
			return yyyymmdd(t.Year(), int(t.Month()), t.Day()), nil
		case n >= 19000101 && n <= 29991231:
			return n, nil
		default:
			return 0, fmt.Errorf("整数日期 %d 认不出", n)
		}
	case parquet.ByteArray, parquet.FixedLenByteArray:
		s := strings.TrimSpace(string(v.ByteArray()))
		for _, layout := range []string{time.DateOnly, "20060102"} {
			if p, err := time.Parse(layout, s); err == nil {
				return yyyymmdd(p.Year(), int(p.Month()), p.Day()), nil
			}
		}
		return 0, fmt.Errorf("日期 %q 认不出", clip(s, 20))
	default:
		return 0, fmt.Errorf("类型 %s 不是日期", v.Kind())
	}
	t = t.In(shanghai)
	if t.Year() < 1990 || t.Year() > 2100 {
		return 0, fmt.Errorf("日期超出范围：%s", t.Format(time.DateOnly))
	}
	return yyyymmdd(t.Year(), int(t.Month()), t.Day()), nil
}

func yyyymmdd(y, m, d int) int32 { return int32(y*10000 + m*100 + d) }

func dayString(d int32) string {
	return fmt.Sprintf("%04d-%02d-%02d", d/10000, d/100%100, d%100)
}

func dayFromString(s string) (int32, bool) {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return 0, false
	}
	return yyyymmdd(t.Year(), int(t.Month()), t.Day()), true
}
