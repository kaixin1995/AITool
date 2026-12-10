// gen-desktop-icon 生成 AI-Tool 品牌桌面图标（256x256 PNG 及多尺寸 ICO）。
// 仅依赖 Go 标准库，4x4 超采样抗锯齿绘制，视觉对齐 frontend/index.html 品牌图标。
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
)

func main() {
	pngOut := flag.String("png", "cmd/aitool-server/winres/icon.png", "输出 256x256 PNG 路径")
	icoOut := flag.String("ico", "cmd/aitool-server/assets_icon_windows.ico", "输出多尺寸 ICO 路径")
	flag.Parse()

	img256 := renderIcon(256)
	png256, err := encodePNG(img256)
	if err != nil {
		fmt.Fprintf(os.Stderr, "编码 256 PNG 失败: %v\n", err)
		os.Exit(1)
	}
	if err := writeFileWithDir(*pngOut, png256); err != nil {
		fmt.Fprintf(os.Stderr, "写入 PNG 失败: %v\n", err)
		os.Exit(1)
	}

	if *icoOut != "" {
		sizes := []int{16, 32, 48, 256}
		pngs := make([][]byte, 0, len(sizes))
		for _, sz := range sizes {
			var buf []byte
			if sz == 256 {
				buf = png256
			} else {
				buf, err = encodePNG(renderIcon(sz))
				if err != nil {
					fmt.Fprintf(os.Stderr, "编码 %d PNG 失败: %v\n", sz, err)
					os.Exit(1)
				}
			}
			pngs = append(pngs, buf)
		}
		icoBytes := packPNGICO(sizes, pngs)
		if err := writeFileWithDir(*icoOut, icoBytes); err != nil {
			fmt.Fprintf(os.Stderr, "写入 ICO 失败: %v\n", err)
			os.Exit(1)
		}
	}
	fmt.Printf("图标生成完成: png=%s ico=%s\n", *pngOut, *icoOut)
}

func writeFileWithDir(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}

func encodePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// packPNGICO 打包 Vista+ 标准 PNG-in-ICO 多尺寸图标文件。
func packPNGICO(sizes []int, pngs [][]byte) []byte {
	count := len(sizes)
	headerSize := 6 + 16*count
	total := headerSize
	for _, p := range pngs {
		total += len(p)
	}
	out := make([]byte, 0, total)
	buf := bytes.NewBuffer(out)

	// ICONDIR
	_ = binary.Write(buf, binary.LittleEndian, uint16(0))     // reserved
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))     // type = icon
	_ = binary.Write(buf, binary.LittleEndian, uint16(count)) // image count

	offset := uint32(headerSize)
	for i, sz := range sizes {
		w := byte(sz)
		h := byte(sz)
		if sz >= 256 {
			w = 0
			h = 0
		}
		buf.WriteByte(w)                                               // width
		buf.WriteByte(h)                                               // height
		buf.WriteByte(0)                                               // color count
		buf.WriteByte(0)                                               // reserved
		_ = binary.Write(buf, binary.LittleEndian, uint16(1))          // color planes
		_ = binary.Write(buf, binary.LittleEndian, uint16(32))         // bits per pixel
		_ = binary.Write(buf, binary.LittleEndian, uint32(len(pngs[i])))
		_ = binary.Write(buf, binary.LittleEndian, offset)
		offset += uint32(len(pngs[i]))
	}
	for _, p := range pngs {
		buf.Write(p)
	}
	return buf.Bytes()
}

// renderIcon 用 4x4 超采样在 [0,1]x[0,1] 归一化画布上渲染蓝紫圆角 "AI" 图标。
func renderIcon(size int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	const ss = 4
	inv := 1.0 / float64(size*ss)
	weight := 1.0 / float64(ss*ss)

	for py := 0; py < size; py++ {
		for px := 0; px < size; px++ {
			var rSum, gSum, bSum, aSum float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					u := (float64(px*ss+sx) + 0.5) * inv
					v := (float64(py*ss+sy) + 0.5) * inv
					r, g, b, a := sampleIcon(u, v)
					rSum += r * a * weight
					gSum += g * a * weight
					bSum += b * a * weight
					aSum += a * weight
				}
			}
			var rOut, gOut, bOut uint8
			if aSum > 1e-6 {
				rOut = clampU8(rSum / aSum * 255.0)
				gOut = clampU8(gSum / aSum * 255.0)
				bOut = clampU8(bSum / aSum * 255.0)
			}
			img.SetRGBA(px, py, color.RGBA{
				R: rOut,
				G: gOut,
				B: bOut,
				A: clampU8(aSum * 255.0),
			})
		}
	}
	return img
}

func sampleIcon(u, v float64) (r, g, b, a float64) {
	// 留极窄外边距，避免系统缩放裁切圆角边缘。
	const margin = 0.03
	const radius = 0.21
	sdBox := sdRoundedBox(u-0.5, v-0.5, 0.5-margin, 0.5-margin, radius)
	if sdBox > 0 {
		return 0, 0, 0, 0
	}

	// 柔和斜向蓝紫渐变（起点对齐 #6C9EFF，终点加深至 #3B62DB，更具立体质感）
	t := clamp01(0.45*u + 0.65*v)
	r = lerp(0x6C/255.0, 0x3B/255.0, t)
	g = lerp(0x9E/255.0, 0x62/255.0, t)
	b = lerp(0xFF/255.0, 0xDB/255.0, t)

	// 左上微弱径向高光，让图标在深/浅任务栏都通透醒目
	dx, dy := u-0.25, v-0.18
	glow := math.Exp(-(dx*dx+dy*dy)*4.5) * 0.14
	r = clamp01(r + glow)
	g = clamp01(g + glow)
	b = clamp01(b + glow*0.8)

	// 细腻内描边高光
	if sdBox > -0.022 {
		edgeMix := (sdBox + 0.022) / 0.022
		r = lerp(r, 1.0, edgeMix*0.20)
		g = lerp(g, 1.0, edgeMix*0.20)
		b = lerp(b, 1.0, edgeMix*0.22)
	}

	// 字母 "AI" 白色矢量符号（高对比度，16x16 小托盘尺寸同样清晰可辨）
	sdText := sdGlyphAI(u, v)
	if sdText <= 0 {
		return 1.0, 1.0, 1.0, 1.0
	}
	// 极淡文字投影增加立体感
	sdShadow := sdGlyphAI(u, v-0.018)
	if sdShadow <= 0.015 {
		sh := (1.0 - clamp01(sdShadow/0.015)) * 0.18
		r *= 1.0 - sh
		g *= 1.0 - sh
		b *= 1.0 - sh
	}

	return r, g, b, 1.0
}

// sdGlyphAI 计算点 (u,v) 到居中粗体无衬线 "AI" 字形的有向距离（<=0 表示在字形内部）。
func sdGlyphAI(u, v float64) float64 {
	const stroke = 0.044 // 半宽（总笔画粗度约 0.088）

	// 字母 "A"：位于左侧 x ∈ [0.18, 0.56], y ∈ [0.27, 0.74]
	dLeftLeg := sdSegment(u, v, 0.21, 0.72, 0.37, 0.29) - stroke
	dRightLeg := sdSegment(u, v, 0.53, 0.72, 0.37, 0.29) - stroke
	dCrossBar := sdSegment(u, v, 0.275, 0.575, 0.465, 0.575) - (stroke * 0.84)
	dA := math.Min(math.Min(dLeftLeg, dRightLeg), dCrossBar)

	// 字母 "I"：位于右侧 x = 0.73, y ∈ [0.29, 0.72]，带极克制短横衬线增强小尺寸辨识度
	dStem := sdSegment(u, v, 0.735, 0.295, 0.735, 0.715) - stroke
	dTopCap := sdSegment(u, v, 0.665, 0.295, 0.805, 0.295) - (stroke * 0.80)
	dBotCap := sdSegment(u, v, 0.665, 0.715, 0.805, 0.715) - (stroke * 0.80)
	dI := math.Min(dStem, math.Min(dTopCap, dBotCap))

	return math.Min(dA, dI)
}

func sdRoundedBox(px, py, bx, by, r float64) float64 {
	qx := math.Abs(px) - bx + r
	qy := math.Abs(py) - by + r
	mx := math.Max(qx, 0)
	my := math.Max(qy, 0)
	return math.Min(math.Max(qx, qy), 0) + math.Hypot(mx, my) - r
}

func sdSegment(px, py, ax, ay, bx, by float64) float64 {
	pax, pay := px-ax, py-ay
	bax, bay := bx-ax, by-ay
	h := clamp01((pax*bax + pay*bay) / (bax*bax + bay*bay))
	return math.Hypot(pax-bax*h, pay-bay*h)
}

func lerp(a, b, t float64) float64 { return a + (b-a)*t }
func clamp01(x float64) float64 {
	if x < 0 {
		return 0
	}
	if x > 1 {
		return 1
	}
	return x
}
func clampU8(x float64) uint8 {
	if x <= 0 {
		return 0
	}
	if x >= 255 {
		return 255
	}
	return uint8(math.Round(x))
}
