package decimal

// 非 .NET 向量覆盖的面：文本格式化、结构体 JSON 行为、SQLite NUMERIC 亲和列往返、比较与边界。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestDecimalString(t *testing.T) {
	cases := []struct {
		d    Decimal
		want string
	}{
		{Decimal{}, "0"},
		{Decimal{scale: 1}, "0.0"},
		{Decimal{scale: 28, neg: true}, "0.0000000000000000000000000000"},
		{MustParse("7.60"), "7.60"},
		{MustParse("-0.5"), "-0.5"},
		{MustParse("0.05"), "0.05"},
		{MaxValue, "79228162514264337593543950335"},
		{MinValue, "-79228162514264337593543950335"},
		{MustParse("1E+28"), "10000000000000000000000000000"},
		{FromInt64(-123), "-123"},
		{FromUint64(^uint64(0)), "18446744073709551615"},
	}
	for _, c := range cases {
		if got := c.d.String(); got != c.want {
			t.Errorf("String(): got %q want %q", got, c.want)
		}
		// 往返：String → Parse → 同表示（零不输出负号，符号位不参与往返）。
		back, err := Parse(c.want)
		if err != nil || back.lo != c.d.lo || back.hi != c.d.hi || back.scale != c.d.scale || (back.neg != c.d.neg && !c.d.IsZero()) {
			t.Errorf("往返 %q: got %v (%v) want %v", c.want, back, err, c.d)
		}
	}
}

func TestDecimalJSONStruct(t *testing.T) {
	type payload struct {
		A Decimal     `json:"a"`
		B *Decimal    `json:"b"`
		C NullDecimal `json:"c"`
		D NullDecimal `json:"d"`
	}
	in := payload{A: MustParse("1.50"), B: func() *Decimal { d := MustParse("-2"); return &d }(),
		C: NullDecimal{Decimal: MustParse("0.0000000000000000000000000001"), Valid: true}}
	out, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"a":1.50,"b":-2,"c":0.0000000000000000000000000001,"d":null}`
	if string(out) != want {
		t.Fatalf("Marshal: got %s want %s", out, want)
	}
	var back payload
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if back.A != in.A || back.B == nil || *back.B != *in.B || !back.C.Valid || back.C.Decimal != in.C.Decimal || back.D.Valid {
		t.Fatalf("Unmarshal: %+v", back)
	}
	// null → 非可空 decimal 报错（对齐 STJ 对非可空 decimal? 之外的 decimal 抛 JsonException）；指针字段为 nil。
	for _, bad := range []string{`{"a":null}`, `{"a":"1.5"}`, `{"a":true}`, `{"a":{}}`} {
		if err := json.Unmarshal([]byte(bad), &back); err == nil {
			t.Errorf("%s 应报错", bad)
		} else if !errors.Is(err, ErrFormat) {
			t.Errorf("%s 应为格式错误，got %v", bad, err)
		}
	}
	if err := json.Unmarshal([]byte(`{"b":null,"c":null}`), &back); err != nil || back.B != nil || back.C.Valid {
		t.Fatalf("指针/可空字段接受 null: %+v %v", back, err)
	}
	// 超范围数字 → 归类为格式错误。
	if err := json.Unmarshal([]byte(`{"a":79228162514264337593543950336}`), &back); !errors.Is(err, ErrFormat) || !errors.Is(err, ErrJsonOutOfRange) {
		t.Fatalf("超范围: %v", err)
	}
}

// NUMERIC 亲和列：.NET 把 decimal 作为文本绑定，由列亲和转成 REAL/INTEGER（样例库实测
// GatewayRequestMetrics.CostUsd typeof=real）。Go 以同样的文本形态写入，读回按数值相等比较。
func TestDecimalSQLiteNumericColumn(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "dec.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t (Id INTEGER PRIMARY KEY, CostUsd decimal NOT NULL, Opt decimal NULL)`); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		d    Decimal
		kind string
		text string
	}{
		{MustParse("0.0012345678"), "real", "0.0012345678"},
		{MustParse("7.60"), "real", "7.6"},
		{MustParse("5"), "integer", "5"},
		{MustParse("18"), "integer", "18"},
		{MustParse("-2.50"), "real", "-2.5"},
		{MustParse("10000000000000000000000000000"), "real", "1.0e+28"},
	}
	for i, c := range cases {
		if _, err := db.Exec(`INSERT INTO t (Id, CostUsd, Opt) VALUES (?, ?, ?)`, i, c.d, c.d); err != nil {
			t.Fatal(err)
		}
		var kind, text string
		if err := db.QueryRow(`SELECT typeof(CostUsd), CAST(CostUsd AS TEXT) FROM t WHERE Id=?`, i).Scan(&kind, &text); err != nil {
			t.Fatal(err)
		}
		if kind != c.kind || text != c.text {
			t.Errorf("%s: 存储 typeof=%s text=%q，want %s %q", c.d, kind, text, c.kind, c.text)
		}
		var back Decimal
		var opt NullDecimal
		if err := db.QueryRow(`SELECT CostUsd, Opt FROM t WHERE Id=?`, i).Scan(&back, &opt); err != nil {
			t.Fatal(err)
		}
		if back.Cmp(c.d) != 0 || !opt.Valid || opt.Decimal.Cmp(c.d) != 0 {
			t.Errorf("读回 %v ≠ %v（opt %+v）", back, c.d, opt)
		}
	}
	// NULL → 非空 Decimal 报错；NullDecimal → Valid=false。
	if _, err := db.Exec(`INSERT INTO t (Id, CostUsd, Opt) VALUES (99, 0, NULL)`); err != nil {
		t.Fatal(err)
	}
	var d Decimal
	if err := db.QueryRow(`SELECT Opt FROM t WHERE Id=99`).Scan(&d); !errors.Is(err, errNullIntoDecimal) {
		t.Fatalf("NULL 扫入非空 Decimal 应报错: %v", err)
	}
	var nd NullDecimal
	if err := db.QueryRow(`SELECT Opt FROM t WHERE Id=99`).Scan(&nd); err != nil || nd.Valid {
		t.Fatalf("NULL 扫入 NullDecimal: %+v %v", nd, err)
	}
}

func TestDecimalCmpAndConvenience(t *testing.T) {
	a, b := MustParse("1.50"), MustParse("1.5")
	if a.Cmp(b) != 0 || a == b {
		t.Fatal("数值相等但表示不等")
	}
	if !a.EqualTo(b) || a.LessThan(b) || a.GreaterThan(b) {
		t.Fatal("EqualTo/LessThan/GreaterThan")
	}
	if !MustParse("-0.0").EqualTo(Zero) || MustParse("-1").GreaterThan(Zero) || !Zero.LessThan(One) {
		t.Fatal("零与符号比较")
	}
	if MustParse("1E+28").Scale() != 0 || MustParse("0.050").Scale() != 3 || MustParse("-0.0").IsNegative() != true || MustParse("-0.0").Sign() != 0 {
		t.Fatal("Scale/IsNegative/Sign")
	}
	if _, err := FromScaled(1, 29); !errors.Is(err, ErrOverflow) {
		t.Fatal("FromScaled 标度越界应报错")
	}
	if got, _ := FromScaled(-1500, 2); got.String() != "-15.00" {
		t.Fatalf("FromScaled: %v", got)
	}
	if Ten.String() != "10" || MinusOne.String() != "-1" {
		t.Fatal("常量")
	}
	// Format：%v/%s 输出 String()。
	if s := strings.TrimSpace(sprintf(MustParse("1.50"))); s != "1.50" {
		t.Fatalf("%%v: %q", s)
	}
}

func TestParseRejectsMalformed(t *testing.T) {
	for _, bad := range []string{"", "  ", "abc", "1,5", "1_000", "--1", "1.5.5", "1e", "e5", "1e5.5", "+", "-", ".", "1\x001", "0x10", "(1)"} {
		if _, err := Parse(bad); !errors.Is(err, ErrFormat) {
			t.Errorf("Parse(%q) 应为格式错误，got %v", bad, err)
		}
	}
	// 错误可按 .NET 异常类别判别。
	if _, err := Parse("1E+29"); !errors.Is(err, ErrOverflow) {
		t.Errorf("溢出类别: %v", err)
	}
	if _, err := Div(One, Zero); !errors.Is(err, ErrDivideByZero) {
		t.Errorf("除零类别: %v", err)
	}
	if _, err := Add(MaxValue, One); !errors.Is(err, ErrOverflow) {
		t.Errorf("加法溢出: %v", err)
	}
	if _, err := Mul(MaxValue, Ten); !errors.Is(err, ErrOverflow) {
		t.Errorf("乘法溢出: %v", err)
	}
	// Mul/Div/Add/Sub 失败时返回零值。
	if d, _ := Div(One, Zero); d != Zero {
		t.Fatal("失败应返回零值")
	}
}

func sprintf(d Decimal) string { return fmt.Sprintf("%v", d) }

func TestDecimalTextAndMisc(t *testing.T) {
	d := MustParse("1.50")
	b, err := d.MarshalText()
	if err != nil || string(b) != "1.50" {
		t.Fatalf("MarshalText: %q %v", b, err)
	}
	var e Decimal
	if err := e.UnmarshalText([]byte(" -2.5 ")); err != nil || e != MustParse("-2.5") {
		t.Fatalf("UnmarshalText: %v %v", e, err)
	}
	if err := e.UnmarshalText([]byte("x")); !errors.Is(err, ErrFormat) {
		t.Fatalf("UnmarshalText 非法: %v", err)
	}
	if v, err := (Decimal{}).Value(); err != nil || v != "0" {
		t.Fatalf("Value: %v %v", v, err)
	}
	var n NullDecimal
	if v, err := n.Value(); err != nil || v != nil {
		t.Fatalf("NullDecimal.Value 未设值: %v %v", v, err)
	}
	n.Decimal, n.Valid = d, true
	if v, _ := n.Value(); v != "1.50" {
		t.Fatalf("NullDecimal.Value: %v", v)
	}
	if *d.Ptr() != d || FromInt(-3) != FromInt64(-3) {
		t.Fatal("Ptr/FromInt")
	}
	if s := fmt.Sprintf("%d", d); !strings.Contains(s, "%!d(decimal.Decimal=1.50)") {
		t.Fatalf("不支持的动词: %q", s)
	}
	// map 键走 MarshalText。
	out, err := json.Marshal(map[Decimal]string{d: "x"})
	if err != nil || string(out) != `{"1.50":"x"}` {
		t.Fatalf("map 键: %s %v", out, err)
	}
	// scanDecimal 的其它源类型。
	var s2 Decimal
	if err := s2.Scan(int64(-7)); err != nil || s2.String() != "-7" {
		t.Fatalf("Scan int64: %v %v", s2, err)
	}
	if err := s2.Scan([]byte("2.50")); err != nil || s2.String() != "2.50" {
		t.Fatalf("Scan []byte: %v %v", s2, err)
	}
	if err := s2.Scan(3.5); err != nil || s2.String() != "3.5" {
		t.Fatalf("Scan float64: %v %v", s2, err)
	}
	if err := s2.Scan(true); !errors.Is(err, errUnsupportedScan) {
		t.Fatalf("Scan 不支持类型: %v", err)
	}
	// FromFloat64 边界。
	if v, err := FromFloat64(math.Inf(1)); !errors.Is(err, ErrOverflow) {
		t.Fatalf("Inf: %v %v", v, err)
	}
	if v, err := FromFloat64(math.NaN()); !errors.Is(err, ErrOverflow) {
		t.Fatalf("NaN: %v %v", v, err)
	}
	if v, _ := FromFloat64(1e-30); !v.IsZero() || v.Scale() != 0 { // .NET：exp < -94 直接返回 default(decimal)
		t.Fatalf("1e-30: %v", v)
	}
}
