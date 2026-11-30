package decimal

// double 双向转换、JSON 与 SQL 适配。

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
)

// doublePow10 10^k 的 double 近似（与 .NET DoublePowers10 逐位一致：字面量取最近 double）。
var doublePow10 = [...]float64{
	1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9,
	1e10, 1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18, 1e19,
	1e20, 1e21, 1e22, 1e23, 1e24, 1e25, 1e26, 1e27, 1e28,
}

// ds2to64 2^64 的最近 double（VarR8FromDec 常量）。
const ds2to64 = 1.8446744073709552e19

// Float64 (double)d（逐算子移植 VarR8FromDec，保证与 .NET 逐位一致）。
func (d Decimal) Float64() float64 {
	v := (float64(d.lo) + float64(d.hi)*ds2to64) / doublePow10[d.scale]
	if d.neg {
		v = -v
	}
	return v
}

// FromFloat64 (decimal)f（逐算子移植 VarDecFromR8：取 15 位有效数字、半偶舍入到整数尾数、
// 再尽量提取 10 的因子作为标度）。NaN/Infinity 与超范围值返回 ErrOverflow。
func FromFloat64(input float64) (Decimal, error) {
	// 指数小于 -94 的值恒小于 0.5×10^-28，结果为零。
	exp := int((math.Float64bits(input)>>52)&0x7FF) - 1022
	if exp < -94 {
		return Zero, nil
	}
	if exp > 96 {
		return Zero, ErrOverflow
	}
	neg := false
	dbl := input
	if input < 0 {
		dbl = -dbl
		neg = true
	}
	// 四舍五入到 15 位整数：log10(2) × 2^16 ≈ 19728。
	power := 14 - ((exp * 19728) >> 16)
	if power >= 0 {
		if power > MaxScale {
			power = MaxScale
		}
		dbl *= doublePow10[power]
	} else {
		if power != -1 || dbl >= 1e15 {
			dbl /= doublePow10[-power]
		} else {
			power = 0 // 没有缩放
		}
	}
	if dbl < 1e14 && power < MaxScale {
		dbl *= 10
		power++
	}
	mant := uint64(math.RoundToEven(dbl))
	if mant == 0 {
		return Zero, nil
	}
	if power < 0 {
		// 补上 -power 个 10 的因子（-power ≤ 14）。
		c := new(big.Int).SetUint64(mant)
		c.Mul(c, pow10(-power))
		if c.Cmp(max96) >= 0 {
			return Zero, ErrOverflow
		}
		return make(c, 0, neg), nil
	}
	// 尽量提取 10 的因子以缩小标度（最多 14 位）。
	lmax := power
	if lmax > 14 {
		lmax = 14
	}
	type step struct {
		den  uint64
		need int
	}
	for _, s := range []step{{1e8, 8}, {1e4, 4}, {100, 2}, {10, 1}} {
		if lmax < s.need {
			continue
		}
		div := mant / s.den
		if mant == div*s.den {
			mant = div
			power -= s.need
			lmax -= s.need
		}
	}
	return Decimal{lo: mant, scale: uint8(power), neg: neg}, nil
}

// ---- JSON（对齐 System.Text.Json：数字字面量保留标度；只接受数字标记） ----

// MarshalJSON 输出 JSON 数字字面量（7.60m → 7.60；负零 → 0.0）。
func (d Decimal) MarshalJSON() ([]byte, error) { return []byte(d.String()), nil }

// UnmarshalJSON 从 JSON 数字字面量解析；字符串、null 等 → ErrFormat（对齐 JsonException）。
func (d *Decimal) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), " ")
	if s == "" || s[0] == '"' || !(isDigit(s[0]) || s[0] == '-') {
		return ErrFormat
	}
	v, err := Parse(s)
	if errors.Is(err, ErrOverflow) {
		// System.Text.Json 对超范围的 decimal 同样报 JsonException。
		return ErrJsonOutOfRange
	}
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// MarshalText / UnmarshalText 供 map 键、日志等文本编解码使用。
func (d Decimal) MarshalText() ([]byte, error) { return []byte(d.String()), nil }
func (d *Decimal) UnmarshalText(b []byte) error {
	v, err := Parse(string(b))
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// NullDecimal 可空 decimal 列（NULL → Valid=false；JSON 为 null）。等价 .NET decimal?。
type NullDecimal struct {
	Decimal Decimal
	Valid   bool
}

// MarshalJSON null 或数字字面量。
func (n NullDecimal) MarshalJSON() ([]byte, error) {
	if !n.Valid {
		return []byte("null"), nil
	}
	return n.Decimal.MarshalJSON()
}

// UnmarshalJSON null → Valid=false。
func (n *NullDecimal) UnmarshalJSON(b []byte) error {
	if strings.TrimSpace(string(b)) == "null" {
		n.Valid = false
		n.Decimal = Zero
		return nil
	}
	if err := n.Decimal.UnmarshalJSON(b); err != nil {
		return err
	}
	n.Valid = true
	return nil
}

// ---- SQL（NUMERIC 亲和列：.NET 把 decimal 作为文本绑定，由列亲和转 REAL/INTEGER） ----

// Value 以不变文化文本绑定（与 Microsoft.Data.Sqlite 的 decimal 绑定一致）。
func (d Decimal) Value() (driver.Value, error) { return d.String(), nil }

// Scan 支持 INTEGER / REAL / TEXT；NULL → 错误（对齐 .NET 非空 decimal 列语义，可空列请用 NullDecimal）。
func (d *Decimal) Scan(src any) error {
	v, err := scanDecimal(src)
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// Value 以不变文化文本绑定；NULL（Valid=false）→ nil。
func (n NullDecimal) Value() (driver.Value, error) {
	if !n.Valid {
		return nil, nil
	}
	return n.Decimal.String(), nil
}

// Scan NULL → Valid=false。
func (n *NullDecimal) Scan(src any) error {
	if src == nil {
		n.Valid, n.Decimal = false, Zero
		return nil
	}
	v, err := scanDecimal(src)
	if err != nil {
		return err
	}
	n.Decimal, n.Valid = v, true
	return nil
}

func scanDecimal(src any) (Decimal, error) {
	switch v := src.(type) {
	case nil:
		return Zero, errNullIntoDecimal
	case int64:
		return FromInt64(v), nil
	case float64:
		return FromFloat64(v)
	case string:
		return Parse(v)
	case []byte:
		return Parse(string(v))
	default:
		return Zero, errUnsupportedScan
	}
}

// Ptr 返回副本的指针（便于构造 decimal? 形参）。
func (d Decimal) Ptr() *Decimal { return &d }

type sqlScanner = sql.Scanner

// ErrJsonOutOfRange JSON 数字超出 decimal 范围（归类为格式错误，对齐 JsonException）。
var ErrJsonOutOfRange = fmt.Errorf("%w：值超出 decimal 范围", ErrFormat)

var (
	errNullIntoDecimal = errors.New("decimal: 非空 decimal 列读到 NULL")
	errUnsupportedScan = errors.New("decimal: 不支持的源类型")
)

var _ json.Marshaler = Decimal{}
var _ json.Unmarshaler = (*Decimal)(nil)
var _ json.Marshaler = NullDecimal{}
var _ json.Unmarshaler = (*NullDecimal)(nil)
var _ driver.Valuer = Decimal{}
var _ sqlScanner = (*Decimal)(nil)
var _ driver.Valuer = NullDecimal{}
var _ sqlScanner = (*NullDecimal)(nil)
