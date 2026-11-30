package decimal

// 四则运算：逐函数移植 dotnet/runtime Decimal.DecCalc.cs（release/8.0）。
// 语义要点（黄金向量 test/fixtures/dotnet-decimal.json 锁定）：
//   - 加减：结果标度 = 较大者；零结果符号沿用 .NET 的操作数交换规则；同号相加进位到第 97 位
//     时按 10 缩并半偶舍入（AlignedScale），标度已为 0 则溢出
//   - 乘：标度相加；需缩并时一次性除 10^k 并按「末位余数 + sticky」半偶舍入（ScaleResult）；
//     两操作数均 ≤ 32 位且标度 > 47 时直接得 0（标度 0，符号清零）；积为 0 同样得 0
//   - 除：自然标度下有余数则不断放大商以补位（SearchScale，至标度 28 或 96 位放不下），
//     末位半偶舍入，且**只有除不尽时**才剥尾零；除尽则保留自然标度（可为负 → 放大为整数）

import "math/big"

// Add x + y。
func Add(x, y Decimal) (Decimal, error) { return addSub(x, y, false) }

// Sub x - y。
func Sub(x, y Decimal) (Decimal, error) { return addSub(x, y, true) }

// addSub DecAddSub：sign=true 表示按「符号相异」做减法（已含 subtract 的翻转）。
func addSub(x, y Decimal, subtract bool) (Decimal, error) {
	sign := subtract
	if x.neg != y.neg {
		sign = !sign
	}
	if x.scale == y.scale {
		return alignedAdd(x, y, x.neg, sign, int(x.scale))
	}
	// 标度不同：L = 小标度（将被放大）R = 大标度；flags.sign 在不交换时取 x（即 L）的符号，
	// 交换时取 x（即 R）的符号并按 sign 翻转。
	var L, R Decimal
	var flagsSign bool
	swapped := x.scale > y.scale
	if swapped {
		L, R = y, x
		flagsSign = x.neg != sign
	} else {
		L, R = x, y
		flagsSign = x.neg
	}
	if L.IsZero() {
		// Left arg is zero, return right：符号 = flags.sign ^ sign
		//（不交换：L.neg ^ sign；交换：双重翻转回到 R 自身符号）。
		negSign := R.neg
		if !swapped {
			negSign = L.neg != sign
		}
		return Decimal{lo: R.lo, hi: R.hi, scale: R.scale, neg: negSign}, nil
	}
	scaled := new(big.Int).Mul(L.big(), pow10(int(R.scale)-int(L.scale)))
	if scaled.Cmp(max96) < 0 {
		return alignedAddBig(scaled, R.big(), flagsSign, sign, int(R.scale))
	}
	// 宽路径：放大后的 L ≥ 2^96，恒大于 R，结果符号即 flagsSign。
	mag := scaled
	if sign {
		mag.Sub(mag, R.big())
	} else {
		mag.Add(mag, R.big())
	}
	scale, err := scaleResult(mag, int(R.scale))
	if err != nil {
		return Zero, err
	}
	return make(mag, scale, flagsSign), nil
}

// alignedAdd 同标度加减（AlignedAdd）。
func alignedAdd(x, y Decimal, flagsSign, sign bool, scale int) (Decimal, error) {
	if sign {
		// 无符号 96 位相减：d1 < d2 则取反量并翻转符号（SignFlip）。
		less := x.hi < y.hi || (x.hi == y.hi && x.lo < y.lo)
		negSign := flagsSign
		var mag *big.Int
		if less {
			mag = new(big.Int).Sub(y.big(), x.big())
			negSign = !flagsSign
		} else {
			mag = new(big.Int).Sub(x.big(), y.big())
		}
		return make(mag, scale, negSign), nil
	}
	lo, carry := add64(x.lo, y.lo)
	hi, carry2 := add32(x.hi, y.hi, carry)
	if carry2 != 0 {
		// 和落在 [2^96, 2^97)：进位位 + 96 位。
		v := new(big.Int).SetUint64(uint64(carry2))
		v.Lsh(v, 32)
		v.Or(v, new(big.Int).SetUint64(uint64(hi)))
		v.Lsh(v, 64)
		v.Or(v, new(big.Int).SetUint64(lo))
		return alignedScale(v, scale, flagsSign)
	}
	return Decimal{lo: lo, hi: hi, scale: uint8(scale), neg: flagsSign}, nil
}

// alignedAddBig 同标度加减，d1 以 big.Int 给出（< 2^96）。
func alignedAddBig(d1 *big.Int, d2 *big.Int, flagsSign, sign bool, scale int) (Decimal, error) {
	if sign {
		less := d1.Cmp(d2) < 0
		negSign := flagsSign
		var mag *big.Int
		if less {
			mag = new(big.Int).Sub(d2, d1)
			negSign = !flagsSign
		} else {
			mag = new(big.Int).Sub(d1, d2)
		}
		return make(mag, scale, negSign), nil
	}
	sum := new(big.Int).Add(d1, d2)
	if sum.Cmp(max96) >= 0 {
		return alignedScale(sum, scale, flagsSign)
	}
	return make(sum, scale, flagsSign), nil
}

func add64(a, b uint64) (uint64, uint32) {
	s := a + b
	if s < a {
		return s, 1
	}
	return s, 0
}

func add32(a, b uint32, carry uint32) (uint32, uint32) {
	s := uint64(a) + uint64(b) + uint64(carry)
	return uint32(s), uint32(s >> 32)
}

// alignedScale AlignedScale：同号相加的和越过 96 位（sum ∈ [2^96, 2^97)）时按 10 缩并、
// 末位半偶舍入，标度减一；标度已为 0 则溢出。
func alignedScale(sum *big.Int, scale int, negSign bool) (Decimal, error) {
	if scale == 0 {
		return Zero, ErrOverflow
	}
	return make(div10Round(sum), scale-1, negSign), nil
}

// div10Round 正整数除 10 并半偶舍入。
func div10Round(v *big.Int) *big.Int {
	q, r := new(big.Int).QuoRem(v, big.NewInt(10), new(big.Int))
	if r.Sign() > 0 && (r.Int64() > 5 || (r.Int64() == 5 && q.Bit(0) == 1)) {
		q.Add(q, bigOne)
	}
	return q
}

// Mul x × y。
func Mul(x, y Decimal) (Decimal, error) {
	scale := int(x.scale) + int(y.scale)
	neg := x.neg != y.neg
	// 两操作数均装得下 32 位：积装得下 64 位（VarDecMul 低 64 位快速路径）。
	if x.hi == 0 && y.hi == 0 && x.lo <= 0xFFFFFFFF && y.lo <= 0xFFFFFFFF {
		low64 := x.lo * y.lo
		if scale > MaxScale {
			// 需除以 > 10^19 时结果必 < 1/2：ReturnZero（标度 0、符号清零）。
			if scale > MaxScale+19 {
				return Zero, nil
			}
			// 按 10^(scale-28) 缩并（UInt64Powers10[0] = 10）。
			power := pow10u64(scale - MaxScale)
			q := low64 / power
			r := low64 - q*power
			low64 = q
			half := power >> 1
			if r >= half && (r > half || low64&1 == 1) {
				low64++
			}
			scale = MaxScale
		}
		return Decimal{lo: low64, scale: uint8(scale), neg: neg}, nil
	}
	prod := new(big.Int).Mul(x.big(), y.big())
	if prod.Sign() == 0 {
		// ReturnZero：d1 = default。
		return Zero, nil
	}
	if hiRes := (prod.BitLen() - 1) / 32; hiRes > 2 || scale > MaxScale {
		var err error
		if scale, err = scaleResult(prod, scale); err != nil {
			return Zero, err
		}
	}
	return make(prod, scale, neg), nil
}

var pow10u64Cache = []uint64{1}

// pow10u64 10^k（k ≤ 19）。
func pow10u64(k int) uint64 {
	for len(pow10u64Cache) <= k {
		pow10u64Cache = append(pow10u64Cache, pow10u64Cache[len(pow10u64Cache)-1]*10)
	}
	return pow10u64Cache[k]
}

// scaleResult ScaleResult：把（可能超出 96 位的）非负整数缩并到 < 2^96 且标度 ≤ 28。
// 返回新标度；需丢弃整数位时返回 ErrOverflow。
func scaleResult(v *big.Int, scale int) (int, error) {
	hiRes := (v.BitLen() - 1) / 32
	newScale := 0
	if hiRes > 2 {
		// 估算使其装入 96 位所需缩并的 10 的幂：log10(2) × 256 ≈ 77。
		estimate := ((v.BitLen() - 97) * 77) >> 8
		newScale = estimate + 1
		if newScale > scale {
			return 0, ErrOverflow
		}
	}
	if newScale < scale-MaxScale {
		newScale = scale - MaxScale
	}
	if newScale == 0 {
		return scale, nil
	}
	scale -= newScale
	sticky := new(big.Int)
	remainder := new(big.Int)
	power := new(big.Int)
	for {
		sticky.Or(sticky, remainder)
		k := newScale
		if k > 9 {
			k = 9
		}
		power.Set(pow10(k))
		v.QuoRem(v, power, remainder)
		newScale -= 9
		if newScale > 0 {
			continue
		}
		// 还没装下 → 再除 10。
		if v.BitLen() > 96 {
			if scale == 0 {
				return 0, ErrOverflow
			}
			newScale = 1
			scale--
			continue
		}
		// 末位舍入：余数 > 一半进位；恰为一半时奇数或 sticky 非零才进位。
		half := new(big.Int).Rsh(power, 1)
		c := remainder.Cmp(half)
		if c > 0 || (c == 0 && (v.Bit(0) == 1 || sticky.Sign() != 0)) {
			v.Add(v, bigOne)
			if v.BitLen() > 96 {
				// 进位越过 96 位：再除 10（此时必整除）。
				if scale == 0 {
					return 0, ErrOverflow
				}
				sticky.SetUint64(0)
				remainder.SetUint64(0)
				newScale = 1
				scale--
				continue
			}
		}
		break
	}
	return scale, nil
}

// Div x / y。
func Div(x, y Decimal) (Decimal, error) {
	if y.IsZero() {
		return Zero, ErrDivideByZero
	}
	neg := x.neg != y.neg
	if x.IsZero() {
		// 商为 0：自然标度保留（为负则放大到 0）。
		scale := int(x.scale) - int(y.scale)
		if scale < 0 {
			scale = 0
		}
		return Decimal{scale: uint8(scale), neg: neg}, nil
	}
	den := y.big()
	q, r := new(big.Int).QuoRem(x.big(), den, new(big.Int))
	scale := int(x.scale) - int(y.scale)
	unscale := false
	for {
		if r.Sign() == 0 {
			if scale < 0 {
				// 除尽但标度为负：商放大 10^-scale（可能溢出）。
				q.Mul(q, pow10(-scale))
				if q.Cmp(max96) >= 0 {
					return Zero, ErrOverflow
				}
				scale = 0
			}
			break
		}
		unscale = true
		k := 0
		if scale < MaxScale {
			var ok bool
			if k, ok = searchScale(q, scale); !ok {
				return Zero, ErrOverflow
			}
		}
		if k == 0 {
			// 无法再补位：末位半偶舍入。
			twice := new(big.Int).Lsh(r, 1)
			c := twice.Cmp(den)
			if c > 0 || (c == 0 && q.Bit(0) == 1) {
				q.Add(q, bigOne)
				if q.Cmp(max96) >= 0 {
					q2, s2, err := overflowUnscale(q, scale, true)
					if err != nil {
						return Zero, err
					}
					q, scale = q2, s2
				}
			}
			break
		}
		power := pow10(k)
		scale += k
		q.Mul(q, power)
		if q.Cmp(max96) >= 0 {
			return Zero, ErrOverflow
		}
		t := new(big.Int).Mul(r, power)
		d := new(big.Int).Quo(t, den)
		r = new(big.Int).Sub(t, new(big.Int).Mul(d, den))
		q.Add(q, d)
		if q.Cmp(max96) >= 0 {
			q2, s2, err := overflowUnscale(q, scale, r.Sign() != 0)
			if err != nil {
				return Zero, err
			}
			q, scale = q2, s2
			break
		}
	}
	if unscale {
		// 仅除不尽时剥尾零。
		for scale > 0 && q.Bit(0) == 0 {
			qt := new(big.Int).Quo(q, big.NewInt(10))
			if new(big.Int).Mul(qt, big.NewInt(10)).Cmp(q) != 0 {
				break
			}
			q = qt
			scale--
		}
	}
	return make(q, scale, neg), nil
}

// searchScale SearchScale：商 q 再放大 10^k（放大后标度 ≤ 28）仍装入 96 位的最大 k；放不下返回 0。
// ok=false 表示溢出：.NET 仅当商已无法放大 10^9（maxK9 < 9）且即便按最大可放大功率标度仍为负时抛出
// （商足够小时直接返回 9，不做该检查，后续循环继续补位）。
func searchScale(q *big.Int, scale int) (k int, ok bool) {
	maxK9 := 0
	for k := 9; k >= 1; k-- {
		if new(big.Int).Mul(q, pow10(k)).Cmp(max96) < 0 {
			maxK9 = k
			break
		}
	}
	if maxK9 < 9 && maxK9+scale < 0 {
		return 0, false
	}
	k = maxK9
	if scale > MaxScale-9 && MaxScale-scale < k {
		k = MaxScale - scale
	}
	return k, true
}

// overflowUnscale OverflowUnscale：商溢出 1 位（值在 [2^96, 2^97)），除 10 并把第 96 位喂回，
// 按末位半偶舍入（sticky 表示余数部分非零）。返回缩并后的商与新标度（标度 - 1，为负则溢出）。
func overflowUnscale(q *big.Int, scale int, sticky bool) (*big.Int, int, error) {
	if scale-1 < 0 {
		return nil, 0, ErrOverflow
	}
	qq, r := new(big.Int).QuoRem(q, big.NewInt(10), new(big.Int))
	rd := r.Int64()
	if rd > 5 || (rd == 5 && (sticky || qq.Bit(0) == 1)) {
		qq.Add(qq, bigOne)
	}
	return qq, scale - 1, nil
}
