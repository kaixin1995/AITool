//go:build windows && !headless_server

package main

import (
	"testing"
	"unsafe"
)

func TestWin32StructLayouts(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		if got := unsafe.Sizeof(notifyIconDataW{}); got != 976 {
			t.Fatalf("x64/arm64 下 NOTIFYICONDATAW 大小应为 976 字节，实际 %d", got)
		}
		if got := unsafe.Sizeof(wndClassExW{}); got != 80 {
			t.Fatalf("x64/arm64 下 WNDCLASSEXW 大小应为 80 字节，实际 %d", got)
		}
		if got := unsafe.Sizeof(winMsg{}); got != 48 {
			t.Fatalf("x64/arm64 下 MSG 大小应为 48 字节，实际 %d", got)
		}
	}
	if got := unsafe.Sizeof(winRect{}); got != 16 {
		t.Fatalf("RECT 大小应为 16 字节，实际 %d", got)
	}
	if got := unsafe.Sizeof(minMaxInfo{}); got != 40 {
		t.Fatalf("MINMAXINFO 大小应为 40 字节，实际 %d", got)
	}
}

func TestHRFailed32BitSignedSemantics(t *testing.T) {
	// 锁死 64 位 Windows 上 32 位负 HRESULT 零扩展为 uintptr 的判定语义（避免重蹈 go-webview2 int64(res)<0 覆辙）。
	okCodes := []uintptr{0x00000000, 0x00000001} // S_OK, S_FALSE
	for _, hr := range okCodes {
		if hrFailed(hr) {
			t.Errorf("hrFailed(0x%08x) 应为 false", hr)
		}
	}
	failCodes := []uintptr{
		0x80070578, // ERROR_INVALID_WINDOW_HANDLE
		0x80004005, // E_FAIL
		0x80004002, // E_NOINTERFACE
		0x80070005, // E_ACCESSDENIED
	}
	for _, hr := range failCodes {
		if !hrFailed(hr) {
			t.Errorf("hrFailed(0x%08x) 应为 true", hr)
		}
	}
}

func TestComputeCenteredWindowRect(t *testing.T) {
	x, y, w, h := computeCenteredWindowRect(1920, 1080, 1360, 860, 960, 640)
	if w != 1360 || h != 860 || x != 280 || y != 110 {
		t.Fatalf("1920x1080 居中计算错误: got (%d,%d,%d,%d)", x, y, w, h)
	}
	// 小屏幕（如 1280x720）不发生无符号下溢且钳制到合理可见区域
	x2, y2, w2, h2 := computeCenteredWindowRect(1280, 720, 1360, 860, 960, 640)
	if x2 < 0 || y2 < 0 || w2 > 1280 || h2 > 720 {
		t.Fatalf("1280x720 钳制居中错误: got (%d,%d,%d,%d)", x2, y2, w2, h2)
	}
}

func TestBuildLocalClientURL(t *testing.T) {
	cases := []struct {
		bind string
		port int
		want string
	}{
		{"0.0.0.0", 15029, "http://127.0.0.1:15029"},
		{"", 15029, "http://127.0.0.1:15029"},
		{"::", 15029, "http://127.0.0.1:15029"},
		{"[::]", 15029, "http://127.0.0.1:15029"},
		{"127.0.0.1", 18080, "http://127.0.0.1:18080"},
		{"192.168.1.5", 15029, "http://192.168.1.5:15029"},
		{"::1", 15029, "http://[::1]:15029"},
	}
	for _, tc := range cases {
		if got := buildLocalClientURL(tc.bind, tc.port); got != tc.want {
			t.Errorf("buildLocalClientURL(%q, %d) = %q, want %q", tc.bind, tc.port, got, tc.want)
		}
	}
}

func TestIsSafeExternalHTTPURL(t *testing.T) {
	allow := []string{
		"http://127.0.0.1:15029",
		"https://accounts.google.com/o/oauth2/v2/auth?client_id=abc",
		"HTTPS://platform.openai.com/",
	}
	for _, u := range allow {
		if !isSafeExternalHTTPURL(u) {
			t.Errorf("应当放行安全 HTTP(S) 链接: %q", u)
		}
	}

	deny := []string{
		"",
		"javascript:alert(1)",
		"file:///C:/Windows/System32/calc.exe",
		"cmd.exe",
		"http://",
		"mailto:test@example.com",
	}
	for _, u := range deny {
		if isSafeExternalHTTPURL(u) {
			t.Errorf("不应放行非安全链接: %q", u)
		}
	}
}

func TestDesktopInstanceIDNormalization(t *testing.T) {
	a := desktopInstanceID(`F:\AITool\Data\`)
	b := desktopInstanceID(`f:\aitool\data`)
	if a != b || len(a) != 12 {
		t.Fatalf("同一路径大小写/尾斜杠应生成相同 12 位实例 ID，got a=%q b=%q", a, b)
	}
}
