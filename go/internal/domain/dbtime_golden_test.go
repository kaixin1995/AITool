package domain

// DateTimeOffset 文本形态黄金测试：以 .NET 导出的向量为裁判（test/fixtures/dotnet-dbtime.json）。
//   dbtime_format：System.Text.Json 序列化 + "o" 往返格式
//   dbtime_object：可空 DateTimeOffset 在对象里的显式 null

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

const dbtimeFixture = "../../test/fixtures/dotnet-dbtime.json"

// dbtimeFixtureExpected 样本总数硬断言：新增向量后必须同步更新。
const dbtimeFixtureExpected = 24

func TestDbTimeGoldenJSON(t *testing.T) {
	raw, err := os.ReadFile(dbtimeFixture)
	if err != nil {
		t.Fatalf("读取夹具 %s: %v（路径深度写错会静默少测）", dbtimeFixture, err)
	}
	var samples []struct {
		Kind  string  `json:"kind"`
		Input string  `json:"input"`
		JSON  *string `json:"json"`
		O     *string `json:"o"`
	}
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatal(err)
	}
	if len(samples) != dbtimeFixtureExpected {
		t.Fatalf("夹具样本数 %d ≠ 期望 %d", len(samples), dbtimeFixtureExpected)
	}
	ran := map[string]int{}
	for _, s := range samples {
		ran[s.Kind]++
		switch s.Kind {
		case "dbtime_format":
			v, err := time.Parse(time.RFC3339Nano, s.Input)
			if err != nil {
				t.Fatalf("解析 %q: %v", s.Input, err)
			}
			// 夹具里的 json 是 JsonSerializer.Serialize(DateTimeOffset) 的结果——带引号的 JSON 字符串字面量。
			want := strings.Trim(*s.JSON, "\"")
			if got := FormatDbTimeJSON(v); got != want {
				t.Errorf("FormatDbTimeJSON(%q): got %q want %q", s.Input, got, want)
			}
			if got := FormatDbTimeO(v); got != *s.O {
				t.Errorf("FormatDbTimeO(%q): got %q want %q", s.Input, got, *s.O)
			}
			// 保留原偏移/时刻的 DbTime 与直接按时刻格式化等价。
			// Go 约定：零值时刻（0001-01-01T00:00:00Z）= 未设置 → null（.NET 的 default(DateTimeOffset) 会输出字面量；
			// 这是既有的显式 null 契约，在此锁定该唯一差异）。
			wantJSON := *s.JSON
			if v.IsZero() {
				wantJSON = "null"
			}
			if b, err := (DbTime{v}).MarshalJSON(); err != nil || string(b) != wantJSON {
				t.Errorf("MarshalJSON(%q): got %s want %s (%v)", s.Input, b, wantJSON, err)
			}
			// 本地壁钟语义（Scan 读回形态）：壁钟分量 + 本地偏移。
			local := v.In(time.Local)
			wantLocal := local.Format("2006-01-02T15:04:05")
			if frac := ticksFraction(local.Nanosecond()); frac != "" {
				wantLocal += "." + frac
			}
			wantLocal += local.Format("-07:00")
			if got := FormatDbTimeJSON(local); got != wantLocal {
				t.Errorf("本地形态(%q): got %q want %q", s.Input, got, wantLocal)
			}
		case "dbtime_object":
			a := DbTime{time.Date(2026, 12, 1, 17, 0, 0, 500000000, time.FixedZone("+08", 8*3600))}
			out, err := json.Marshal(struct {
				A *DbTime `json:"a"`
				B *DbTime `json:"b"`
			}{A: &a})
			if err != nil || string(out) != *s.JSON {
				t.Errorf("对象序列化: got %s want %s (%v)", out, *s.JSON, err)
			}
		default:
			t.Fatalf("未知 kind %q", s.Kind)
		}
	}
	if ran["dbtime_format"] != dbtimeFixtureExpected-1 || ran["dbtime_object"] != 1 {
		t.Fatalf("实跑分布 %v", ran)
	}
}

func TestDbTimeJSONEdge(t *testing.T) {
	// 零值 → null（.NET default(DateTimeOffset) 序列化为 "0001-01-01T00:00:00+00:00"；Go 约定零值=未设置 → null，
	// 与既有契约一致，这里锁定不漂移）。
	if b, _ := (DbTime{}).MarshalJSON(); string(b) != "null" {
		t.Fatalf("零值: %s", b)
	}
	// 纳秒向 100ns 刻度截断（不四舍五入）。
	v := time.Date(2026, 12, 1, 17, 0, 0, 123456789, time.UTC)
	if got := FormatDbTimeJSON(v); got != "2026-12-01T17:00:00.1234567+00:00" {
		t.Fatalf("截断: %q", got)
	}
	if got := FormatDbTimeO(v); got != "2026-12-01T17:00:00.1234567+00:00" {
		t.Fatalf("o 格式: %q", got)
	}
}
