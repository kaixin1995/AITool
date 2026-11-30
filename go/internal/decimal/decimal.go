// Package decimal 提供 .NET System.Decimal 语义的十进制数。
//
// .NET 的定价、成本、额度金额全程使用 decimal：96 位系数 × 10^-scale（scale 0..28），
// 序列化保留小数位标度（如 7.60m → "7.60"）。Go 若用 float64 计价会出现
// 0.30000000000000004 一类前端可见的 artifact，且 API 字节级对照永远对不齐。
// 本包按 dotnet/runtime release/8.0 的 Decimal.DecCalc.cs 逐函数移植：
// 加减（零符号规则、AlignedScale 进位舍入）、乘（ScaleResult 一次性舍入 + sticky、
// 低 64 位快速路径的 ReturnZero）、除（SearchScale、OverflowUnscale、仅除不尽时剥尾零）、
// InternalRound、double 双向转换、解析（累加到 96 位放不下为止 + 首个丢弃位舍入）。
// 行为由 test/fixtures/dotnet-decimal.json（.NET 导出）的黄金测试锁定。
//
// 零值可用：Decimal{} 即 0m。类型可比较（== 比较表示，等价 .NET decimal.Equals，
// 对标度敏感；数值相等请用 Cmp）。
package decimal

import (
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
)

// 错误分类（对齐 .NET 异常类型）。
var (
	// ErrFormat 输入文本不是合法十进制数（FormatException / JsonException）。
	ErrFormat = errors.New("decimal: 输入字符串的格式不正确")
	// ErrOverflow 结果超出 decimal 表示范围（OverflowException）。
	ErrOverflow = errors.New("decimal: 值超出了 decimal 的表示范围")
	// ErrDivideByZero 除数为零（DivideByZeroException）。
	ErrDivideByZero = errors.New("decimal: 尝试除以零")
)

const (
	// MaxScale 最大小数位数。
	MaxScale = 28
)

var (
	max96  = new(big.Int).Lsh(big.NewInt(1), 96)
	bigOne = big.NewInt(1)
)

// Decimal .NET System.Decimal 兼容十进制数：(-1)^neg × coef × 10^-scale，coef < 2^96。
type Decimal struct {
	lo    uint64 // 系数低 64 位
	hi    uint32 // 系数高 32 位
	scale uint8  // 0..28
	neg   bool
}

var (
	// Zero 0m。
	Zero = Decimal{}
	// One 1m。
	One = Decimal{lo: 1}
	// Ten 10m。
	Ten = Decimal{lo: 10}
	// MaxValue 79228162514264337593543950335m。
	MaxValue = Decimal{lo: ^uint64(0), hi: ^uint32(0)}
	// MinValue -79228162514264337593543950335m。
	MinValue = Decimal{lo: ^uint64(0), hi: ^uint32(0), neg: true}
	// MinusOne -1m。
	MinusOne = Decimal{lo: 1, neg: true}
)

// FromInt64 整数 → decimal（scale 0）。
func FromInt64(v int64) Decimal {
	neg := v < 0
	u := uint64(v)
	if neg {
		u = uint64(-v)
	}
	return Decimal{lo: u, neg: neg}
}

// FromInt 整数 → decimal（scale 0）。
func FromInt(v int) Decimal { return FromInt64(int64(v)) }

// FromUint64 无符号整数 → decimal（scale 0）。
func FromUint64(v uint64) Decimal { return Decimal{lo: v} }

// FromScaled 以 coef × 10^-scale 构造；scale 必须在 0..28，coef 必须能被 96 位表示，否则返回 ErrOverflow。
func FromScaled(coef int64, scale int) (Decimal, error) {
	if scale < 0 || scale > MaxScale {
		return Zero, ErrOverflow
	}
	d := FromInt64(coef)
	d.scale = uint8(scale)
	return d, nil
}

// MustParse 解析十进制文本，失败 panic（用于包内常量与测试）。
func MustParse(s string) Decimal {
	d, err := Parse(s)
	if err != nil {
		panic("decimal: MustParse(" + strconv.Quote(s) + "): " + err.Error())
	}
	return d
}

// IsZero 系数是否为零。
func (d Decimal) IsZero() bool { return d.lo == 0 && d.hi == 0 }

// Scale 小数位数（0..28）。
func (d Decimal) Scale() int { return int(d.scale) }

// IsNegative 符号位是否为负（含负零）。
func (d Decimal) IsNegative() bool { return d.neg }

// Sign 数值符号：负 -1、零 0、正 1。
func (d Decimal) Sign() int {
	if d.IsZero() {
		return 0
	}
	if d.neg {
		return -1
	}
	return 1
}

// big 系数的 big.Int 形式（非负）。
func (d Decimal) big() *big.Int {
	c := new(big.Int).SetUint64(uint64(d.hi))
	c.Lsh(c, 64)
	return c.Or(c, new(big.Int).SetUint64(d.lo))
}

// make 由 < 2^96 的非负系数构造。
func make(c *big.Int, scale int, neg bool) Decimal {
	if scale < 0 || scale > MaxScale {
		panic("decimal: 非法标度 " + strconv.Itoa(scale))
	}
	if c.BitLen() > 96 {
		panic("decimal: 系数超出 96 位")
	}
	return Decimal{lo: c.Uint64(), hi: uint32(c.Rsh(c, 64).Uint64()), scale: uint8(scale), neg: neg}
}

var pow10Cache = []*big.Int{big.NewInt(1)}

// pow10 10^n（n ≥ 0）。
func pow10(n int) *big.Int {
	for len(pow10Cache) <= n {
		last := pow10Cache[len(pow10Cache)-1]
		pow10Cache = append(pow10Cache, new(big.Int).Mul(last, big.NewInt(10)))
	}
	return pow10Cache[n]
}

// ---- 文本 ----

// String 不变文化的十进制文本（对齐 decimal.ToString(CultureInfo.InvariantCulture)）：
// 无指数、无千分位、保留全部小数位；零不输出负号。
func (d Decimal) String() string {
	s := int(d.scale)
	if d.IsZero() {
		if s == 0 {
			return "0"
		}
		return "0." + strings.Repeat("0", s)
	}
	digits := strconv.FormatUint(d.lo, 10)
	if d.hi != 0 {
		digits = d.big().String()
	}
	var b strings.Builder
	b.Grow(len(digits) + s + 2)
	if d.neg {
		b.WriteByte('-')
	}
	if n := len(digits); n > s {
		b.WriteString(digits[:n-s])
		if s > 0 {
			b.WriteByte('.')
			b.WriteString(digits[n-s:])
		}
	} else {
		b.WriteString("0.")
		b.WriteString(strings.Repeat("0", s-n))
		b.WriteString(digits)
	}
	return b.String()
}

// Format fmt.Formatter：输出 String()（忽略宽度和精度）。
func (d Decimal) Format(f fmt.State, verb rune) {
	switch verb {
	case 'v', 's', 'f', 'g':
		_, _ = io.WriteString(f, d.String())
	default:
		_, _ = io.WriteString(f, "%!"+string(verb)+"(decimal.Decimal="+d.String()+")")
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// trimASCIISpace 仅去除 .NET NumberStyles 允许的首尾 ASCII 空白（空格 \t \n \v \f \r）。
func trimASCIISpace(s string) string {
	isWS := func(c byte) bool { return c == ' ' || (c >= '\t' && c <= '\r') }
	start, end := 0, len(s)
	for start < end && isWS(s[start]) {
		start++
	}
	for end > start && isWS(s[end-1]) {
		end--
	}
	return s[start:end]
}

// Parse 解析不变文化的十进制文本（对齐 decimal.Parse(s, NumberStyles.Float, InvariantCulture)）：
// 允许首尾 ASCII 空白、正负号、小数点、十进制指数；不允许千分位、下划线、十六进制、NaN。
// 超过 28 位小数或 96 位系数时按 .NET 规则一次舍入（半偶）；整数部分放不下则 ErrOverflow。
func Parse(s string) (Decimal, error) {
	s = trimASCIISpace(s)
	i := 0
	neg := false
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = s[i] == '-'
		i++
	}
	intStart := i
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	intDigits := s[intStart:i]
	fracDigits := ""
	if i < len(s) && s[i] == '.' {
		i++
		fracStart := i
		for i < len(s) && isDigit(s[i]) {
			i++
		}
		fracDigits = s[fracStart:i]
	}
	if len(intDigits)+len(fracDigits) == 0 {
		return Zero, ErrFormat
	}
	exp := 0
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		expSign := 1
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			if s[i] == '-' {
				expSign = -1
			}
			i++
		}
		expStart := i
		for i < len(s) && isDigit(s[i]) {
			i++
		}
		if expStart == i {
			return Zero, ErrFormat
		}
		// 超长指数按符号钳到 ±10^9（结果只能是零或溢出）。
		if i-expStart > 9 {
			exp = 1_000_000_000
		} else {
			for _, c := range s[expStart:i] {
				exp = exp*10 + int(c-'0')
			}
		}
		exp *= expSign
	}
	if i != len(s) {
		return Zero, ErrFormat
	}
	return fromDigits(strings.TrimLeft(intDigits+fracDigits, "0"), len(fracDigits)-exp, neg)
}

// fromDigits 由「无前导零的有效数字串」与初始标度构造（对齐 .NET NumberToDecimal）。
//
// 从左到右累加数字，直到再添一位就超出 96 位、或结果标度会超过 28 为止；
// 按首个丢弃位一次舍入（大于 5 进位；恰为 5 时 sticky 非零或系数为奇数才进位）。
// 累加后仍有整数位被丢弃（标度为负）→ 溢出。
func fromDigits(digits string, scale0 int, neg bool) (Decimal, error) {
	if digits == "" {
		s := scale0
		if s < 0 {
			s = 0
		}
		if s > MaxScale {
			s = MaxScale
		}
		return Decimal{scale: uint8(s), neg: neg}, nil
	}
	n := len(digits)
	// 结果标度 = scale0 - (n - k) ≤ 28 → k ≤ n - (scale0 - 28)。
	kMax := n
	if scale0 > MaxScale {
		if kMax = n - (scale0 - MaxScale); kMax < 0 {
			kMax = 0
		}
	}
	D, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return Zero, ErrFormat
	}
	// 累加到 96 位放得下为止。
	k := kMax
	var kept *big.Int
	for {
		if k == n {
			kept = D
		} else {
			kept = new(big.Int).Quo(D, pow10(n-k))
		}
		if kept.Cmp(max96) < 0 || k == 0 {
			break
		}
		k--
	}
	scale := scale0 - (n - k)
	if scale > MaxScale {
		// 全部有效数字都落在 10^-28 之后（舍入位为隐含的 0）：结果为零、标度 28。
		return Decimal{scale: MaxScale, neg: neg}, nil
	}
	if scale < 0 {
		// 整数放大：k == n 时 kept × 10^-scale；累加中途放弃过整数位则必然溢出。
		if k < n {
			return Zero, ErrOverflow
		}
		kept.Mul(kept, pow10(-scale))
		if kept.Cmp(max96) >= 0 {
			return Zero, ErrOverflow
		}
		return make(kept, 0, neg), nil
	}
	if k < n {
		p := pow10(n - k)
		r := new(big.Int).Mod(D, p)
		c := r.Cmp(new(big.Int).Rsh(p, 1))
		if c > 0 || (c == 0 && kept.Bit(0) == 1) {
			kept.Add(kept, bigOne)
		}
	}
	if kept.Cmp(max96) >= 0 {
		return Zero, ErrOverflow
	}
	return make(kept, scale, neg), nil
}
