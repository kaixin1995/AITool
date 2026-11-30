package decimal

// 舍入与比较（移植 InternalRound / Math.Round / Truncate / Floor / Ceiling / VarDecCmp）。

import "math/big"

// RoundingMode 舍入模式（对齐 System.MidpointRounding）。
type RoundingMode int

const (
	// ToEven 半偶（银行家舍入），.NET Math.Round 默认。
	ToEven RoundingMode = iota
	// AwayFromZero 四舍五入（中点远离零）。
	AwayFromZero
	// ToZero 截断。
	ToZero
	// ToNegativeInfinity 向负无穷。
	ToNegativeInfinity
	// ToPositiveInfinity 向正无穷。
	ToPositiveInfinity
)

// Neg -d：翻转符号位（含零）。
func (d Decimal) Neg() Decimal {
	d.neg = !d.neg
	return d
}

// Abs |d|。
func (d Decimal) Abs() Decimal {
	d.neg = false
	return d
}

// Round 四舍五入到 decimals 位小数（结果标度 = decimals，不剥尾零；decimals ≥ 当前标度时原样返回）。
// 零结果的符号位保留。decimals < 0 按 0 处理。
func (d Decimal) Round(decimals int, mode RoundingMode) Decimal {
	if decimals < 0 {
		decimals = 0
	}
	if decimals >= int(d.scale) {
		return d
	}
	q, r := new(big.Int).QuoRem(d.big(), pow10(int(d.scale)-decimals), new(big.Int))
	up := false
	switch mode {
	case ToZero:
	case ToEven:
		twice := new(big.Int).Lsh(r, 1)
		c := twice.Cmp(pow10(int(d.scale) - decimals))
		up = c > 0 || (c == 0 && q.Bit(0) == 1)
	case AwayFromZero:
		up = new(big.Int).Lsh(r, 1).Cmp(pow10(int(d.scale)-decimals)) >= 0
	case ToNegativeInfinity:
		up = r.Sign() != 0 && d.neg
	case ToPositiveInfinity:
		up = r.Sign() != 0 && !d.neg
	}
	if up {
		q.Add(q, bigOne)
	}
	return make(q, decimals, d.neg)
}

// Truncate 向零截断为整数（标度 0，符号位保留）。
func (d Decimal) Truncate() Decimal { return d.Round(0, ToZero) }

// Floor 向负无穷取整（负数且有小数部分时 = 截断值 - 1）。
func (d Decimal) Floor() Decimal {
	t := d.Truncate()
	if d.neg && t.Cmp(d) != 0 {
		r, _ := Sub(t, One)
		return r
	}
	return t
}

// Ceiling 向正无穷取整（正数且有小数部分时 = 截断值 + 1）。
func (d Decimal) Ceiling() Decimal {
	t := d.Truncate()
	if !d.neg && t.Cmp(d) != 0 {
		r, _ := Add(t, One)
		return r
	}
	return t
}

// Cmp 数值比较：-1 / 0 / 1（对齐 .NET < / == 运算符，对标度与零符号不敏感）。
func (d Decimal) Cmp(o Decimal) int {
	ds, os := d.Sign(), o.Sign()
	if ds != os {
		if ds < os {
			return -1
		}
		return 1
	}
	if ds == 0 {
		return 0
	}
	c := cmpAbs(d, o)
	if ds < 0 {
		return -c
	}
	return c
}

// EqualTo 数值相等。
func (d Decimal) EqualTo(o Decimal) bool { return d.Cmp(o) == 0 }

func cmpAbs(a, b Decimal) int {
	if a.scale == b.scale {
		switch {
		case a.hi != b.hi:
			if a.hi < b.hi {
				return -1
			}
			return 1
		case a.lo != b.lo:
			if a.lo < b.lo {
				return -1
			}
			return 1
		default:
			return 0
		}
	}
	x, y := a.big(), b.big()
	if a.scale < b.scale {
		x.Mul(x, pow10(int(b.scale)-int(a.scale)))
	} else {
		y.Mul(y, pow10(int(a.scale)-int(b.scale)))
	}
	return x.Cmp(y)
}

// LessThan d < o。
func (d Decimal) LessThan(o Decimal) bool { return d.Cmp(o) < 0 }

// GreaterThan d > o。
func (d Decimal) GreaterThan(o Decimal) bool { return d.Cmp(o) > 0 }
