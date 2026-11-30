package decimal

// 黄金测试：以 .NET 导出的 System.Decimal 行为向量为裁判。
//   test/fixtures/dotnet-decimal.json             手工向量（解析/四则/舍入/double/JSON）
//   test/fixtures/dotnet-decimal-random.json.gz  随机差分向量（偏向极值与边界标度）
// 样本由 /tmp/proto-fixture 的 ExportDecimal.cs / ExportDecimalRandom.cs 生成，
// 经 go/tools/split-fixtures.mjs 拆分（int64 位模式用 context.source 无损保留——
// 经 JS number 往返会被四舍五入；大体量随机向量压缩存储）。

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// decimalFixtures 各夹具样本总数硬断言：新增向量后必须同步更新（防过滤条件写错静默少测）。
var decimalFixtures = []struct {
	path     string
	expected int
}{
	{"../../test/fixtures/dotnet-decimal.json", 667},
	{"../../test/fixtures/dotnet-decimal-random.json.gz", 10484},
}

type decimalSample struct {
	Kind   string      `json:"kind"`
	Op     string      `json:"op"`
	A      string      `json:"a"`
	B      string      `json:"b"`
	Digits *int        `json:"digits"`
	Input  string      `json:"input"`
	Result string      `json:"result"`
	Scale  int         `json:"scale"`
	Sign   int         `json:"sign"`
	Bits   json.Number `json:"bits"`   // double 位模式（int64，经 float64 会丢精度）
	Cmp    string      `json:"cmp"`    // dec_cmp：decimal.Compare 结果
	Equals *bool       `json:"equals"` // dec_cmp：decimal.Equals（表示级相等）
	JSON   string      `json:"json"`
}

func loadDecimalSamples(t *testing.T, path string, expected int) []decimalSample {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取夹具 %s: %v（路径深度写错会静默少测）", path, err)
	}
	if strings.HasSuffix(path, ".gz") {
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if raw, err = io.ReadAll(zr); err != nil {
			t.Fatal(err)
		}
	}
	var samples []decimalSample
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatal(err)
	}
	if len(samples) != expected {
		t.Fatalf("夹具 %s 样本数 %d ≠ 期望 %d", path, len(samples), expected)
	}
	return samples
}

// expectErrorKind .NET 异常类型名 ↔ 包内错误。
func expectErrorKind(t *testing.T, ctx, result string, err error) {
	t.Helper()
	if strings.HasPrefix(result, "error:") {
		name := result[len("error:"):]
		if err == nil {
			t.Fatalf("%s: 应返回 %s，实际成功", ctx, name)
		}
		var want error
		switch name {
		case "OverflowException":
			want = ErrOverflow
		case "FormatException", "JsonException":
			want = ErrFormat
		case "DivideByZeroException":
			want = ErrDivideByZero
		default:
			t.Fatalf("%s: 未知异常类型 %s", ctx, name)
		}
		if !errors.Is(err, want) {
			t.Fatalf("%s: 错误类型: got %v want %v", ctx, err, want)
		}
		return
	}
	if err != nil {
		t.Fatalf("%s: 不应出错: %v", ctx, err)
	}
}

func expectDecimal(t *testing.T, ctx, result string, scale, sign int, d Decimal) {
	t.Helper()
	// .NET ToString 对零不输出负号；随机差分向量的期望文本由保留符号位的格式化生成（"-0.0…"），
	// 文本比较时归一（符号位由 sign 字段单独断言）。
	if strings.HasPrefix(result, "-") && strings.Trim(result[1:], "0.") == "" {
		result = result[1:]
	}
	if got := d.String(); got != result {
		t.Fatalf("%s: 文本: got %q want %q", ctx, got, result)
	}
	if int(d.scale) != scale {
		t.Fatalf("%s: 标度: got %d want %d（%q）", ctx, d.scale, scale, result)
	}
	gotNeg := 0
	if d.neg {
		gotNeg = -1
	}
	if gotNeg != sign {
		t.Fatalf("%s: 符号: got %d want %d（%q）", ctx, gotNeg, sign, result)
	}
}

// runSample 执行单条向量（kind 为 dec_*；随机差分向量 decr_* 归一后复用）。
func runSample(t *testing.T, s decimalSample) {
	t.Helper()
	// 用例描述：失败信息自带（-v 输出里子测试名与明细行不相邻，无法靠行序定位）。
	ctx := s.Kind + "(" + s.Input + "," + s.A + "," + s.B + "," + s.Op + ")"
	if s.Digits != nil {
		ctx += " d=" + strconv.Itoa(*s.Digits)
	}
	switch s.Kind {
	case "dec_parse":
		d, err := Parse(s.Input)
		expectErrorKind(t, ctx, s.Result, err)
		if err == nil {
			expectDecimal(t, ctx, s.Result, s.Scale, s.Sign, d)
		}
	case "dec_binop":
		// 操作数本身可能超出 decimal 范围（.NET 侧在 try 内解析失败，同样记为异常结果）。
		x, xerr := Parse(s.A)
		y, yerr := Parse(s.B)
		if xerr != nil || yerr != nil {
			if xerr == nil {
				xerr = yerr
			}
			expectErrorKind(t, ctx, s.Result, xerr)
			return
		}
		var d Decimal
		var err error
		switch s.Op {
		case "add":
			d, err = Add(x, y)
		case "sub":
			d, err = Sub(x, y)
		case "mul":
			d, err = Mul(x, y)
		case "div":
			d, err = Div(x, y)
		default:
			t.Fatalf("未知 op %q", s.Op)
		}
		expectErrorKind(t, ctx, s.Result, err)
		if err == nil {
			expectDecimal(t, ctx, s.Result, s.Scale, s.Sign, d)
		}
	case "dec_unop":
		x := MustParse(s.A)
		var d Decimal
		switch s.Op {
		case "neg":
			d = x.Neg()
		case "abs":
			d = x.Abs()
		case "trunc":
			d = x.Truncate()
		case "floor":
			d = x.Floor()
		case "ceil":
			d = x.Ceiling()
		case "round_even":
			d = x.Round(*s.Digits, ToEven)
		case "round_away":
			d = x.Round(*s.Digits, AwayFromZero)
		case "round_zero":
			d = x.Round(*s.Digits, ToZero)
		case "round_neginf":
			d = x.Round(*s.Digits, ToNegativeInfinity)
		case "round_posinf":
			d = x.Round(*s.Digits, ToPositiveInfinity)
		default:
			t.Fatalf("未知 op %q", s.Op)
		}
		expectDecimal(t, ctx, s.Result, s.Scale, s.Sign, d)
	case "dec_from_double":
		v, err := s.Bits.Int64()
		if err != nil {
			t.Fatal(err)
		}
		d, err := FromFloat64(math.Float64frombits(uint64(v)))
		expectErrorKind(t, ctx, s.Result, err)
		if err == nil {
			expectDecimal(t, ctx, s.Result, s.Scale, s.Sign, d)
		}
	case "dec_to_double":
		got := MustParse(s.Input).Float64()
		want, err := s.Bits.Int64()
		if err != nil {
			t.Fatal(err)
		}
		if int64(math.Float64bits(got)) != want {
			t.Fatalf("double 位模式: got %d want %d", int64(math.Float64bits(got)), want)
		}
	case "dec_cmp":
		x, y := MustParse(s.A), MustParse(s.B)
		if got := x.Cmp(y); strconv.Itoa(got) != s.Cmp {
			t.Fatalf("%s: Cmp: got %d want %s", ctx, got, s.Cmp)
		}
		// decimal.Equals：同表示或数值相等（.NET 的 == 运算符即 Equals）。
		wantEq := *s.Equals
		if got := x == y || x.Cmp(y) == 0; got != wantEq {
			t.Fatalf("%s: Equals: got %v want %v", ctx, got, wantEq)
		}
	case "dec_json_write":
		type payload struct {
			A Decimal     `json:"a"`
			B Decimal     `json:"b"`
			C Decimal     `json:"c"`
			D NullDecimal `json:"d"`
			E Decimal     `json:"e"`
			F []Decimal   `json:"f"`
		}
		out, err := json.Marshal(payload{
			A: MustParse("7.60"), B: MustParse("0.0000000000000000000000000001"), C: MustParse("-0.0"),
			E: MustParse("1E+28"), F: []Decimal{MustParse("1.0"), MustParse("100"), MustParse("-2.50")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != s.JSON {
			t.Fatalf("JSON:\n got %s\nwant %s", out, s.JSON)
		}
	case "dec_json_read":
		var d Decimal
		err := json.Unmarshal([]byte(s.Input), &d)
		// 非法 JSON 记号（引号、逗号、前导零…）由 encoding/json 自身的语法校验拒绝，
		// 等价于 .NET 读取器的 JsonException。
		var syntaxErr *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		if err != nil && (errors.As(err, &syntaxErr) || errors.As(err, &typeErr)) {
			err = ErrFormat
		}
		expectErrorKind(t, ctx, s.Result, err)
		if err == nil {
			expectDecimal(t, ctx, s.Result, s.Scale, s.Sign, d)
		}
	default:
		t.Fatalf("未知 kind %q", s.Kind)
	}
}

func TestDecimalGolden(t *testing.T) {
	for _, fx := range decimalFixtures {
		fx := fx
		t.Run(filepath.Base(fx.path), func(t *testing.T) {
			samples := loadDecimalSamples(t, fx.path, fx.expected)
			ran := map[string]int{}
			for _, s := range samples {
				// 随机差分向量（decr_*）与手工向量共用同一套处理。
				s.Kind = strings.Replace(s.Kind, "decr_", "dec_", 1)
				t.Run(s.Kind+"/"+s.Op+"/"+s.Input+"/"+s.A+"/"+s.B, func(t *testing.T) {
					ran[s.Kind]++
					runSample(t, s)
				})
			}
			total := 0
			for _, n := range ran {
				total += n
			}
			if total != fx.expected {
				t.Fatalf("实跑 %d ≠ 样本 %d（%v）", total, fx.expected, ran)
			}
			t.Logf("实跑分布: %v", ran)
		})
	}
}
