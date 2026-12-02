package crypto

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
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

// CaptchaService 离线零依赖 SVG 图形验证码服务（单次验证即销毁 + 容量封顶防内存放大）。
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

// Generate 生成一次性 SVG 图形验证码挑战。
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
	svg := renderCaptchaSVG(code)
	dataURL := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg))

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

func renderCaptchaSVG(code string) string {
	palette := []string{"#3B5BDB", "#4C6EF5", "#0CA678", "#E8590C", "#7048E8", "#1098AD"}
	linePalette := []string{"#94A3B8", "#818CF8", "#6EE7B7", "#FDA4AF", "#FCD34D"}

	var buf bytes.Buffer
	buf.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" width="132" height="44" viewBox="0 0 132 44">`)
	buf.WriteString(`<rect width="132" height="44" rx="8" fill="#F1F5F9"/>`)

	// 干扰弧线与折线，增加脚本 OCR 难度但保持人眼高可读性
	for i := 0; i < 4; i++ {
		x1 := mustRandBetween(0, 25)
		y1 := mustRandBetween(4, 40)
		cx := mustRandBetween(35, 95)
		cy := mustRandBetween(2, 42)
		x2 := mustRandBetween(105, 132)
		y2 := mustRandBetween(4, 40)
		col := linePalette[i%len(linePalette)]
		fmt.Fprintf(&buf, `<path d="M%d %d Q%d %d %d %d" fill="none" stroke="%s" stroke-width="1.3" stroke-opacity="0.7"/>`,
			x1, y1, cx, cy, x2, y2, col)
	}

	// 干扰噪点
	for i := 0; i < 24; i++ {
		cx := mustRandBetween(4, 128)
		cy := mustRandBetween(4, 40)
		col := linePalette[i%len(linePalette)]
		fmt.Fprintf(&buf, `<circle cx="%d" cy="%d" r="1.1" fill="%s" fill-opacity="0.65"/>`, cx, cy, col)
	}

	// 字符带轻微错位与角度旋转
	for i, ch := range code {
		x := 16 + i*26 + mustRandBetween(-2, 3)
		y := 29 + mustRandBetween(-3, 4)
		rot := mustRandBetween(-18, 18)
		col := palette[mustRandBetween(0, len(palette)-1)]
		fmt.Fprintf(&buf, `<text x="%d" y="%d" font-family="ui-monospace,Consolas,monospace" font-size="22" font-weight="700" fill="%s" transform="rotate(%d %d %d)">%c</text>`,
			x, y, col, rot, x+6, y-7, ch)
	}

	buf.WriteString(`</svg>`)
	return buf.String()
}
