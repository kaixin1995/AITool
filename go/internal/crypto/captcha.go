package crypto

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"math"
	"math/big"
	"strings"
	"sync"
	"time"
)

const (
	captchaCharset   = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	captchaCodeLen   = 4
	captchaTTL       = 5 * time.Minute
	maxActiveCaptcha = 4096
)

// CaptchaChallenge 前端展示用一次性图形验证码。
type CaptchaChallenge struct {
	ID               string `json:"captchaId"`
	ImageDataURL     string `json:"imageDataUrl"`
	ExpiresInSeconds int    `json:"expiresInSeconds"`
}

type captchaEntry struct {
	code      string
	expiresAt time.Time
	order     uint64
}

// CaptchaService 离线零依赖 PNG 光栅图形验证码服务（单次验证即销毁 + 容量封顶防内存放大，
// 不含明文 XML/文本节点，避免脚本正则直接提取答案）。
type CaptchaService struct {
	mu    sync.Mutex
	items map[string]captchaEntry
	seq   uint64
	Now   func() time.Time
}

// NewCaptchaService 构造图形验证码服务。
func NewCaptchaService() *CaptchaService {
	return &CaptchaService{
		items: make(map[string]captchaEntry, 64),
	}
}

func (s *CaptchaService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Generate 生成一次性 PNG 光栅图形验证码挑战。
func (s *CaptchaService) Generate() (CaptchaChallenge, error) {
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return CaptchaChallenge{}, err
	}
	id := hex.EncodeToString(idBytes)

	codeBuf := make([]byte, captchaCodeLen)
	for i := range codeBuf {
		n, err := randInt(len(captchaCharset))
		if err != nil {
			return CaptchaChallenge{}, err
		}
		codeBuf[i] = captchaCharset[n]
	}
	code := string(codeBuf)
	pngBytes, err := renderCaptchaPNG(code)
	if err != nil {
		return CaptchaChallenge{}, err
	}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)

	now := s.now()
	s.mu.Lock()
	s.purgeLocked(now)
	if len(s.items) >= maxActiveCaptcha {
		s.evictOldestLocked(len(s.items) - maxActiveCaptcha + 1)
	}
	s.seq++
	s.items[id] = captchaEntry{
		code:      code,
		expiresAt: now.Add(captchaTTL),
		order:     s.seq,
	}
	s.mu.Unlock()

	return CaptchaChallenge{
		ID:               id,
		ImageDataURL:     dataURL,
		ExpiresInSeconds: int(captchaTTL.Seconds()),
	}, nil
}

// PeekCodeForTest 仅供 Go 进程内单元测试与契约测试读取答案（永不通过 HTTP 暴露）。
func (s *CaptchaService) PeekCodeForTest(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.items[strings.TrimSpace(id)].code
}

// Verify 校验并立即销毁指定验证码（无论对错均失效，防止同一验证码被重放爆破）。
func (s *CaptchaService) Verify(id, answer string) bool {
	normID := strings.TrimSpace(id)
	normAns := strings.ToUpper(strings.TrimSpace(answer))
	if normID == "" || len(normAns) != captchaCodeLen {
		return false
	}

	now := s.now()
	s.mu.Lock()
	entry, ok := s.items[normID]
	if ok {
		delete(s.items, normID)
	}
	s.purgeLocked(now)
	s.mu.Unlock()

	if !ok || now.After(entry.expiresAt) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(entry.code), []byte(normAns)) == 1
}

func (s *CaptchaService) purgeLocked(now time.Time) {
	for id, entry := range s.items {
		if !entry.expiresAt.After(now) {
			delete(s.items, id)
		}
	}
}

func (s *CaptchaService) evictOldestLocked(n int) {
	for i := 0; i < n && len(s.items) > 0; i++ {
		var oldestID string
		var oldestSeq uint64
		first := true
		for id, entry := range s.items {
			if first || entry.order < oldestSeq {
				oldestID = id
				oldestSeq = entry.order
				first = false
			}
		}
		if oldestID != "" {
			delete(s.items, oldestID)
		}
	}
}

func randInt(max int) (int, error) {
	if max <= 0 {
		return 0, nil
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(max)))
	if err != nil {
		return 0, err
	}
	return int(n.Int64()), nil
}

func mustRandBetween(min, max int) int {
	if max <= min {
		return min
	}
	n, err := randInt(max - min + 1)
	if err != nil {
		return min
	}
	return min + n
}

// 5x7 像素位图字库（仅含 captchaCharset 中的高辨识度字符）。
var captchaGlyph5x7 = map[byte][7]uint8{
	'2': {0b01110, 0b10001, 0b00001, 0b00110, 0b01000, 0b10000, 0b11111},
	'3': {0b11110, 0b00001, 0b00001, 0b01110, 0b00001, 0b00001, 0b11110},
	'4': {0b00010, 0b00110, 0b01010, 0b10010, 0b11111, 0b00010, 0b00010},
	'5': {0b11111, 0b10000, 0b11110, 0b00001, 0b00001, 0b10001, 0b01110},
	'6': {0b01110, 0b10000, 0b11110, 0b10001, 0b10001, 0b10001, 0b01110},
	'7': {0b11111, 0b00001, 0b00010, 0b00100, 0b01000, 0b01000, 0b01000},
	'8': {0b01110, 0b10001, 0b10001, 0b01110, 0b10001, 0b10001, 0b01110},
	'9': {0b01110, 0b10001, 0b10001, 0b01111, 0b00001, 0b00001, 0b01110},
	'A': {0b01110, 0b10001, 0b10001, 0b11111, 0b10001, 0b10001, 0b10001},
	'B': {0b11110, 0b10001, 0b10001, 0b11110, 0b10001, 0b10001, 0b11110},
	'C': {0b01110, 0b10001, 0b10000, 0b10000, 0b10000, 0b10001, 0b01110},
	'D': {0b11110, 0b10001, 0b10001, 0b10001, 0b10001, 0b10001, 0b11110},
	'E': {0b11111, 0b10000, 0b10000, 0b11110, 0b10000, 0b10000, 0b11111},
	'F': {0b11111, 0b10000, 0b10000, 0b11110, 0b10000, 0b10000, 0b10000},
	'G': {0b01110, 0b10001, 0b10000, 0b10111, 0b10001, 0b10001, 0b01110},
	'H': {0b10001, 0b10001, 0b10001, 0b11111, 0b10001, 0b10001, 0b10001},
	'J': {0b00111, 0b00010, 0b00010, 0b00010, 0b10010, 0b10010, 0b01100},
	'K': {0b10001, 0b10010, 0b10100, 0b11000, 0b10100, 0b10010, 0b10001},
	'L': {0b10000, 0b10000, 0b10000, 0b10000, 0b10000, 0b10000, 0b11111},
	'M': {0b10001, 0b11011, 0b10101, 0b10101, 0b10001, 0b10001, 0b10001},
	'N': {0b10001, 0b11001, 0b10101, 0b10011, 0b10001, 0b10001, 0b10001},
	'P': {0b11110, 0b10001, 0b10001, 0b11110, 0b10000, 0b10000, 0b10000},
	'Q': {0b01110, 0b10001, 0b10001, 0b10001, 0b10101, 0b10010, 0b01101},
	'R': {0b11110, 0b10001, 0b10001, 0b11110, 0b10100, 0b10010, 0b10001},
	'S': {0b01111, 0b10000, 0b10000, 0b01110, 0b00001, 0b00001, 0b11110},
	'T': {0b11111, 0b00100, 0b00100, 0b00100, 0b00100, 0b00100, 0b00100},
	'U': {0b10001, 0b10001, 0b10001, 0b10001, 0b10001, 0b10001, 0b01110},
	'V': {0b10001, 0b10001, 0b10001, 0b10001, 0b10001, 0b01010, 0b00100},
	'W': {0b10001, 0b10001, 0b10001, 0b10101, 0b10101, 0b11011, 0b10001},
	'X': {0b10001, 0b10001, 0b01010, 0b00100, 0b01010, 0b10001, 0b10001},
	'Y': {0b10001, 0b10001, 0b01010, 0b00100, 0b00100, 0b00100, 0b00100},
	'Z': {0b11111, 0b00001, 0b00010, 0b00100, 0b01000, 0b10000, 0b11111},
}

func renderCaptchaPNG(code string) ([]byte, error) {
	const w, h = 132, 44
	img := image.NewRGBA(image.Rect(0, 0, w, h))

	// 柔和浅灰背景带轻微随机色差
	bg := color.RGBA{
		R: uint8(mustRandBetween(238, 245)),
		G: uint8(mustRandBetween(242, 248)),
		B: uint8(mustRandBetween(247, 252)),
		A: 255,
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, bg)
		}
	}

	fgPalette := []color.RGBA{
		{59, 91, 219, 255},
		{76, 110, 245, 255},
		{12, 166, 120, 255},
		{232, 89, 12, 255},
		{112, 72, 232, 255},
		{16, 152, 173, 255},
	}
	noisePalette := []color.RGBA{
		{148, 163, 184, 255},
		{129, 140, 248, 255},
		{110, 231, 183, 255},
		{253, 164, 175, 255},
		{252, 211, 77, 255},
	}

	// 背景噪点
	for i := 0; i < 90; i++ {
		nx := mustRandBetween(2, w-3)
		ny := mustRandBetween(2, h-3)
		col := noisePalette[i%len(noisePalette)]
		img.SetRGBA(nx, ny, col)
		if i%3 == 0 {
			img.SetRGBA(nx+1, ny, col)
		}
	}

	// 绘制 4 个旋转 + 波浪扰动字符（纯像素光栅化，无明文文本节点）
	wavePhase := float64(mustRandBetween(0, 628)) / 100.0
	waveAmp := 1.4
	for idx := 0; idx < len(code); idx++ {
		glyph, ok := captchaGlyph5x7[code[idx]]
		if !ok {
			continue
		}
		col := fgPalette[mustRandBetween(0, len(fgPalette)-1)]
		angle := float64(mustRandBetween(-18, 18)) * math.Pi / 180.0
		cosA, sinA := math.Cos(angle), math.Sin(angle)
		cx := float64(18 + idx*30 + mustRandBetween(-2, 2))
		cy := float64(22 + mustRandBetween(-3, 3))
		const scale = 3.2

		for gy := 0; gy < 7; gy++ {
			for gx := 0; gx < 5; gx++ {
				if (glyph[gy] & (1 << (4 - gx))) == 0 {
					continue
				}
				// 填充每个字模像素的 3x3 块并施加旋转与正弦扰动
				for sy := 0; sy < 3; sy++ {
					for sx := 0; sx < 3; sx++ {
						lx := (float64(gx)-2.0)*scale + float64(sx) - 1.0
						ly := (float64(gy)-3.0)*scale + float64(sy) - 1.0
						rx := lx*cosA - ly*sinA
						ry := lx*sinA + ly*cosA
						px := int(math.Round(cx + rx))
						py := int(math.Round(cy + ry + math.Sin(float64(px)/14.0+wavePhase)*waveAmp))
						if px >= 1 && px < w-1 && py >= 1 && py < h-1 {
							img.SetRGBA(px, py, col)
						}
					}
				}
			}
		}
	}

	// 前景干扰曲线（防简单连通域切分）
	for i := 0; i < 4; i++ {
		col := noisePalette[mustRandBetween(0, len(noisePalette)-1)]
		y0 := float64(mustRandBetween(6, h-7))
		y1 := float64(mustRandBetween(6, h-7))
		amp := float64(mustRandBetween(2, 6))
		phase := float64(mustRandBetween(0, 628)) / 100.0
		for x := 4; x < w-4; x++ {
			t := float64(x-4) / float64(w-8)
			y := int(math.Round(y0*(1-t) + y1*t + math.Sin(t*math.Pi*2+phase)*amp))
			if y >= 1 && y < h-1 {
				img.SetRGBA(x, y, col)
			}
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
