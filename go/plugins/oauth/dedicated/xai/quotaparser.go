// Package xai xAI / Grok OAuth 专用栈（G6.5）：gRPC-web 账单配额解析（通用 protobuf 扫描启发式）、
// 设备码 OAuth、模型清单与账号供给。1:1 对照 .NET AITool.Infrastructure/Xai + AITool.Application/Xai。
package xai

// Grok 账单 gRPC-web 响应解析器（移植自 cc-switch subscription_grok.rs，后者移植自 CodexBar）。
// 端点 https://grok.com/grok_api_v2.GrokBuildBilling/GetGrokCreditsConfig 无公开 .proto，
// 用通用 protobuf 扫描按字段路径启发式提取已用百分比与重置时间：
//   - 百分比：wire-type 5 (fixed32/float) 中路径末段为 1、值域 [0,100] 的字段，取路径最浅、出现最早；
//   - 重置时间：varint 中值落在合理 Unix 秒区间 [1.7e9, 2.1e9] 且晚于当前时刻，优先精确路径 [1,5,1]；
//   - 零用量特判：proto3 省略值为 0 的 percent 字段，此时若存在重置时间和用量周期标记
//     （路径 [1,6,*] 或 [1,8,1]=1/2），按 0% 处理。

import (
	"encoding/binary"
	"errors"
	"math"
	"sort"
	"strings"
	"unicode/utf8"
)

// BillingSnapshot 账单快照：已用百分比（0-100）与重置时间（Unix 秒，可能为 nil）。
type BillingSnapshot struct {
	UsedPercent     float64
	ResetsAtSeconds *int64
}

// ErrNoPercent 无法定位用量百分比。
var ErrNoPercent = errors.New("Could not locate usage percent in Grok billing response")

// ErrNoPayload 响应中没有任何 protobuf 载荷。
var ErrNoPayload = errors.New("Grok billing response contained no protobuf payload")

// Parse 解析 gRPC-web 响应字节；nowSeconds 为基准 Unix 秒（测试注入固定时钟）。
func Parse(data []byte, nowSeconds int64) (BillingSnapshot, error) {
	payloads := grpcWebDataFrames(data)
	if len(payloads) == 0 && looksLikeProtobufPayload(data) {
		payloads = [][]byte{data}
	}
	if len(payloads) == 0 {
		return BillingSnapshot{}, ErrNoPayload
	}
	scan := &protobufScan{}
	order := 0
	for _, payload := range payloads {
		// 与 CodexBar 一致：fixed32 序号在每个顶层 data 帧内独立从 0 计数。
		order = scanProtobuf(payload, 0, nil, order, scan)
	}
	var parsedPercent *float64
	candidates := make([]fixed32Field, 0, len(scan.fixed32))
	for _, f := range scan.fixed32 {
		if len(f.path) > 0 && f.path[len(f.path)-1] == 1 && !math.IsInf(float64(f.value), 0) && !math.IsNaN(float64(f.value)) &&
			f.value >= 0 && f.value <= 100 {
			candidates = append(candidates, f)
		}
	}
	if len(candidates) > 0 {
		sort.SliceStable(candidates, func(i, j int) bool {
			if len(candidates[i].path) != len(candidates[j].path) {
				return len(candidates[i].path) < len(candidates[j].path)
			}
			return candidates[i].order < candidates[j].order
		})
		v := float64(candidates[0].value)
		parsedPercent = &v
	}
	type resetCandidate struct {
		path []uint64
		ts   int64
	}
	var resetCandidates []resetCandidate
	for _, v := range scan.varint {
		if v.value >= 1_700_000_000 && v.value <= 2_100_000_000 {
			ts := int64(v.value)
			if ts > nowSeconds {
				resetCandidates = append(resetCandidates, resetCandidate{path: v.path, ts: ts})
			}
		}
	}
	// 优先精确路径 [1,5,1]（嵌套消息 1 → 5 → 1），否则取最近的未来时间。
	var reset *int64
	var pathReset int64
	for _, c := range resetCandidates {
		if len(c.path) == 3 && c.path[0] == 1 && c.path[1] == 5 && c.path[2] == 1 {
			if pathReset == 0 || c.ts < pathReset {
				pathReset = c.ts
			}
		}
	}
	switch {
	case pathReset > 0:
		reset = &pathReset
	case len(resetCandidates) > 0:
		best := resetCandidates[0].ts
		for _, c := range resetCandidates[1:] {
			if c.ts < best {
				best = c.ts
			}
		}
		reset = &best
	}
	hasUsagePeriod := false
	for _, v := range scan.varint {
		if len(v.path) >= 2 && v.path[0] == 1 && v.path[1] == 6 {
			hasUsagePeriod = true
			break
		}
		if len(v.path) == 3 && v.path[0] == 1 && v.path[1] == 8 && v.path[2] == 1 && (v.value == 1 || v.value == 2) {
			hasUsagePeriod = true
			break
		}
	}
	noUsageYet := parsedPercent == nil && len(scan.fixed32) == 0 && reset != nil && hasUsagePeriod
	var usedPercent float64
	switch {
	case parsedPercent != nil:
		usedPercent = *parsedPercent
	case noUsageYet:
		usedPercent = 0
	default:
		return BillingSnapshot{}, ErrNoPercent
	}
	return BillingSnapshot{UsedPercent: math.Max(0, math.Min(100, usedPercent)), ResetsAtSeconds: reset}, nil
}

// DescribeWindow 按重置距离命名窗口（cc-switch tier_name_for_reset 的中文口径）。
func DescribeWindow(resetsAtSeconds *int64, nowSeconds int64) string {
	if resetsAtSeconds != nil {
		days := int(math.Round(float64(*resetsAtSeconds-nowSeconds) / 86400.0))
		if days >= 4 && days <= 12 {
			return "每周额度"
		}
		if days >= 20 && days <= 45 {
			return "月度额度"
		}
	}
	return "Credits 额度"
}

// ---- 扫描 ----

type fixed32Field struct {
	path  []uint64
	value float32
	order int
}

type varintField struct {
	path  []uint64
	value uint64
}

type protobufScan struct {
	fixed32 []fixed32Field
	varint  []varintField
}

// readVarint 读取 varint（LEB128）；越界或截断返回 false。
func readVarint(b []byte, index *int) (uint64, bool) {
	var value uint64
	shift := uint(0)
	for *index < len(b) && shift < 64 {
		byteValue := b[*index]
		*index++
		value |= uint64(byteValue&0x7F) << shift
		if byteValue&0x80 == 0 {
			return value, true
		}
		shift += 7
	}
	return 0, false
}

// scanProtobuf 递归扫描 protobuf 消息，收集 varint 与 fixed32 字段。
// 无 .proto 定义，length-delimited 字段一律当嵌套消息试扫（深度 ≤4）；
// 无法解析的字节从字段起点 +1 重新同步。返回下一个 fixed32 序号。
func scanProtobuf(b []byte, depth int, path []uint64, order int, scan *protobufScan) int {
	index := 0
	nextOrder := order
	for index < len(b) {
		fieldStart := index
		key, ok := readVarint(b, &index)
		if !ok || key == 0 {
			index = fieldStart + 1
			continue
		}
		fieldNumber := key >> 3
		wireType := key & 0x07
		fieldPath := make([]uint64, len(path)+1)
		copy(fieldPath, path)
		fieldPath[len(path)] = fieldNumber
		switch wireType {
		case 0:
			if value, ok := readVarint(b, &index); ok {
				scan.varint = append(scan.varint, varintField{path: fieldPath, value: value})
			} else {
				index = fieldStart + 1
			}
		case 1:
			if index+8 > len(b) {
				return nextOrder
			}
			index += 8
		case 2:
			length, ok := readVarint(b, &index)
			if !ok || length > uint64(len(b)-index) {
				index = fieldStart + 1
				continue
			}
			end := index + int(length)
			if depth < 4 {
				nextOrder = scanProtobuf(b[index:end:end], depth+1, fieldPath, nextOrder, scan)
			}
			index = end
		case 5:
			if index+4 > len(b) {
				return nextOrder
			}
			bits := binary.LittleEndian.Uint32(b[index : index+4])
			scan.fixed32 = append(scan.fixed32, fixed32Field{path: fieldPath, value: math.Float32frombits(bits), order: nextOrder})
			nextOrder++
			index += 4
		default:
			index = fieldStart + 1
		}
	}
	return nextOrder
}

// grpcWebDataFrames 拆出 gRPC-web data 帧（flags 高位 0x80 的 trailer 帧跳过）；任一帧非法返回空。
func grpcWebDataFrames(data []byte) [][]byte {
	var frames [][]byte
	index := 0
	for index < len(data) {
		if index+5 > len(data) {
			return nil
		}
		flags := data[index]
		length := int(data[index+1])<<24 | int(data[index+2])<<16 | int(data[index+3])<<8 | int(data[index+4])
		start := index + 5
		end := start + length
		if end > len(data) {
			return nil
		}
		if flags&0x80 == 0 {
			frame := make([]byte, length)
			copy(frame, data[start:end])
			frames = append(frames, frame)
		}
		index = end
	}
	return frames
}

// looksLikeProtobufPayload 响应体没有帧头时，看首字节是否像合法 protobuf tag（部分成功请求直接返回裸 protobuf）。
func looksLikeProtobufPayload(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	first := data[0]
	fieldNumber := first >> 3
	wireType := first & 0x07
	return fieldNumber > 0 && (wireType == 0 || wireType == 1 || wireType == 2 || wireType == 5)
}

// ParseGrpcWebTrailers 从 trailer 帧（flags & 0x80）解析 grpc-status / grpc-message 字段。
func ParseGrpcWebTrailers(data []byte) map[string]string {
	fields := map[string]string{}
	index := 0
	for index+5 <= len(data) {
		flags := data[index]
		length := int(data[index+1])<<24 | int(data[index+2])<<16 | int(data[index+3])<<8 | int(data[index+4])
		start := index + 5
		end := start + length
		if end > len(data) {
			break
		}
		if flags&0x80 != 0 {
			text := string(data[start:end])
			if !utf8.Valid(data[start:end]) {
				text = strings.ToValidUTF8(text, string(rune(0xFFFD)))
			}
			for _, line := range strings.Split(text, "\n") {
				line = strings.TrimSuffix(line, "\r")
				if len(line) == 0 {
					continue
				}
				separator := strings.IndexByte(line, ':')
				if separator > 0 {
					fields[strings.TrimSpace(line[:separator])] = PercentDecode(strings.TrimSpace(line[separator+1:]))
				}
			}
		}
		index = end
	}
	return fields
}

// PercentDecode gRPC message 使用 percent-encoding；解码失败的原样保留。
func PercentDecode(input string) string {
	output := make([]byte, 0, len(input))
	for i := 0; i < len(input); i++ {
		if input[i] == 0x25 && i+2 < len(input) {
			hex := input[i+1 : i+3]
			if decoded, ok := parseHexByte(hex); ok {
				output = append(output, decoded)
				i += 2
				continue
			}
		}
		output = append(output, input[i])
	}
	return string(output)
}

func parseHexByte(hex string) (byte, bool) {
	hi, lo := hexDigit(hex[0]), hexDigit(hex[1])
	if hi < 0 || lo < 0 {
		return 0, false
	}
	return byte(hi<<4 | lo), true
}

func hexDigit(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}
