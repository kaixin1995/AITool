//go:build windows && !headless_server

package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"net/url"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

//go:embed assets_icon_windows.ico
var embeddedAppIconICO []byte

const (
	wmNull            = 0x0000
	wmDestroy         = 0x0002
	wmMove            = 0x0003
	wmSize            = 0x0005
	wmActivate        = 0x0006
	wmClose           = 0x0010
	wmQueryEndSession = 0x0011
	wmQuit            = 0x0012
	wmEndSession      = 0x0016
	wmGetMinMaxInfo   = 0x0024
	wmSetIcon         = 0x0080
	wmContextMenu     = 0x007B
	wmLButtonUp       = 0x0202
	wmLButtonDblClk   = 0x0203
	wmRButtonUp       = 0x0205
	wmMoving          = 0x0216
	wmApp             = 0x8000

	sizeMinimized = 1

	wmTrayCallback       = wmApp + 100
	wmShowExistingWindow = wmApp + 101
	wmRequestQuit        = wmApp + 102

	swHide       = 0
	swShowNormal = 1
	swShow       = 5
	swRestore    = 9

	iconSmall = 0
	iconBig   = 1

	imageIcon     = 1
	lrDefaultSize = 0x00000040
	lrShared      = 0x00008000
	idiApp        = 32512

	mbOK        = 0x00000000
	mbIconError = 0x00000010

	nimAdd    = 0x00000000
	nimModify = 0x00000001
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004
	nifInfo    = 0x00000010
	niifInfo   = 0x00000001

	mfString    = 0x00000000
	mfSeparator = 0x00000800

	tpmRightButton = 0x0002
	tpmBottomAlign = 0x0020
	tpmReturnCmd   = 0x0100

	trayMenuOpenMain    = 1001
	trayMenuOpenBrowser = 1002
	trayMenuOpenDataDir = 1003
	trayMenuQuit        = 1004

	uoiName                = 2
	coinitApartmentThread  = 2
)

var (
	modUser32   = windows.NewLazySystemDLL("user32.dll")
	modShell32  = windows.NewLazySystemDLL("shell32.dll")
	modKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	modOle32    = windows.NewLazySystemDLL("ole32.dll")

	procSetProcessDpiAwarenessContext = modUser32.NewProc("SetProcessDpiAwarenessContext")
	procRegisterClassExW              = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW               = modUser32.NewProc("CreateWindowExW")
	procDestroyWindow                 = modUser32.NewProc("DestroyWindow")
	procDefWindowProcW                = modUser32.NewProc("DefWindowProcW")
	procShowWindow                    = modUser32.NewProc("ShowWindow")
	procUpdateWindow                  = modUser32.NewProc("UpdateWindow")
	procSetForegroundWindow           = modUser32.NewProc("SetForegroundWindow")
	procBringWindowToTop              = modUser32.NewProc("BringWindowToTop")
	procSetFocus                      = modUser32.NewProc("SetFocus")
	procIsIconic                      = modUser32.NewProc("IsIconic")
	procFindWindowW                   = modUser32.NewProc("FindWindowW")
	procPostMessageW                  = modUser32.NewProc("PostMessageW")
	procSendMessageW                  = modUser32.NewProc("SendMessageW")
	procPostQuitMessage               = modUser32.NewProc("PostQuitMessage")
	procGetMessageW                   = modUser32.NewProc("GetMessageW")
	procTranslateMessage              = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW              = modUser32.NewProc("DispatchMessageW")
	procGetCursorPos                  = modUser32.NewProc("GetCursorPos")
	procGetClientRect                 = modUser32.NewProc("GetClientRect")
	procGetSystemMetrics              = modUser32.NewProc("GetSystemMetrics")
	procCreatePopupMenu               = modUser32.NewProc("CreatePopupMenu")
	procAppendMenuW                   = modUser32.NewProc("AppendMenuW")
	procSetMenuDefaultItem            = modUser32.NewProc("SetMenuDefaultItem")
	procTrackPopupMenu                = modUser32.NewProc("TrackPopupMenu")
	procDestroyMenu                   = modUser32.NewProc("DestroyMenu")
	procLoadImageW                    = modUser32.NewProc("LoadImageW")
	procLoadCursorW                   = modUser32.NewProc("LoadCursorW")
	procCreateIconFromResourceEx      = modUser32.NewProc("CreateIconFromResourceEx")
	procDestroyIcon                   = modUser32.NewProc("DestroyIcon")
	procMessageBoxW                   = modUser32.NewProc("MessageBoxW")
	procRegisterWindowMessageW        = modUser32.NewProc("RegisterWindowMessageW")
	procGetThreadDesktop              = modUser32.NewProc("GetThreadDesktop")
	procGetUserObjectInformationW     = modUser32.NewProc("GetUserObjectInformationW")

	procShellNotifyIconW = modShell32.NewProc("Shell_NotifyIconW")
	procShellExecuteW    = modShell32.NewProc("ShellExecuteW")

	procGetCurrentThreadID = modKernel32.NewProc("GetCurrentThreadId")
	procCoInitializeEx     = modOle32.NewProc("CoInitializeEx")
)

type winPoint struct {
	X int32
	Y int32
}

type winRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type minMaxInfo struct {
	PtReserved     winPoint
	PtMaxSize      winPoint
	PtMaxPosition  winPoint
	PtMinTrackSize winPoint
	PtMaxTrackSize winPoint
}

type winMsg struct {
	HWnd    windows.Handle
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      winPoint
}

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     windows.Handle
	HIcon         windows.Handle
	HCursor       windows.Handle
	HbrBackground windows.Handle
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       windows.Handle
}

// notifyIconDataW 对齐 Windows SDK shellapi.h NOTIFYICONDATAW（Vista+，x64 下严格 976 字节）。
type notifyIconDataW struct {
	CbSize            uint32
	HWnd              uintptr
	UID               uint32
	UFlags            uint32
	UCallbackMessage  uint32
	HIcon             uintptr
	SzTip             [128]uint16
	DwState           uint32
	DwStateMask       uint32
	SzInfo            [256]uint16
	UVersionOrTimeout uint32
	SzInfoTitle       [64]uint16
	DwInfoFlags       uint32
	GuidItem          windows.GUID
	HBalloonIcon      uintptr
}

func initCOMApartment() {
	_, _, _ = procCoInitializeEx.Call(0, coinitApartmentThread)
}

func enablePerMonitorDPIV2() {
	if err := procSetProcessDpiAwarenessContext.Find(); err == nil {
		// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = (DPI_AWARENESS_CONTEXT)-4
		_, _, _ = procSetProcessDpiAwarenessContext.Call(^uintptr(3))
	}
}

// isInteractiveDefaultDesktop 判断当前线程是否运行在用户可见的 Default 交互桌面（而非隔离沙箱/服务桌面）。
func isInteractiveDefaultDesktop() bool {
	tid, _, _ := procGetCurrentThreadID.Call()
	if tid == 0 {
		return true
	}
	hDesk, _, _ := procGetThreadDesktop.Call(tid)
	if hDesk == 0 {
		return true
	}
	var buf [128]uint16
	var needed uint32
	ok, _, _ := procGetUserObjectInformationW.Call(
		hDesk,
		uoiName,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)*2),
		uintptr(unsafe.Pointer(&needed)),
	)
	if ok == 0 {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(windows.UTF16ToString(buf[:])), "Default")
}

func copyUTF16Fixed(dst []uint16, s string) {
	if len(dst) == 0 {
		return
	}
	u16, err := windows.UTF16FromString(s)
	if err != nil {
		dst[0] = 0
		return
	}
	if len(u16) > len(dst) {
		copy(dst[:len(dst)-1], u16[:len(dst)-1])
		dst[len(dst)-1] = 0
		return
	}
	copy(dst, u16)
}

func showErrorMessageBox(title, message string) {
	tPtr, _ := windows.UTF16PtrFromString(title)
	mPtr, _ := windows.UTF16PtrFromString(message)
	_, _, _ = procMessageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(mPtr)),
		uintptr(unsafe.Pointer(tPtr)),
		mbOK|mbIconError,
	)
}

// isSafeExternalHTTPURL 仅放行标准 http/https URL，防止任意协议/命令注入。
func isSafeExternalHTTPURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "http" || scheme == "https") && strings.TrimSpace(u.Host) != ""
}

func openSystemBrowser(rawURL string) bool {
	if !isSafeExternalHTTPURL(rawURL) {
		return false
	}
	verb, _ := windows.UTF16PtrFromString("open")
	target, _ := windows.UTF16PtrFromString(rawURL)
	r, _, _ := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(target)),
		0,
		0,
		swShowNormal,
	)
	return r > 32
}

func openExplorerDir(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false
	}
	verb, _ := windows.UTF16PtrFromString("open")
	target, _ := windows.UTF16PtrFromString(filepath.Clean(dir))
	r, _, _ := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(target)),
		0,
		0,
		swShowNormal,
	)
	return r > 32
}

// loadAppIcon 优先从 PE 资源 ID #1 加载图标；若缺失（如 go run），则从内嵌 .ico 字节创建；最后回退系统图标。
func loadAppIcon(hinstance windows.Handle) (icon uintptr, owned bool) {
	if hinstance != 0 {
		h, _, _ := procLoadImageW.Call(
			uintptr(hinstance),
			1, // RT_GROUP_ICON #1
			imageIcon,
			0,
			0,
			lrDefaultSize|lrShared,
		)
		if h != 0 {
			return h, false
		}
	}
	if h := createIconFromICOBytes(embeddedAppIconICO, 32); h != 0 {
		return h, true
	}
	h, _, _ := procLoadImageW.Call(0, idiApp, imageIcon, 0, 0, lrDefaultSize|lrShared)
	return h, false
}

// createIconFromICOBytes 从多尺寸 PNG-in-ICO 字节中选取最接近 targetSize 的条目创建 HICON。
func createIconFromICOBytes(ico []byte, targetSize int) uintptr {
	if len(ico) < 6 {
		return 0
	}
	count := int(binary.LittleEndian.Uint16(ico[4:6]))
	if count <= 0 || len(ico) < 6+count*16 {
		return 0
	}
	bestIdx := -1
	bestDiff := 1 << 30
	for i := 0; i < count; i++ {
		off := 6 + i*16
		w := int(ico[off])
		if w == 0 {
			w = 256
		}
		diff := w - targetSize
		if diff < 0 {
			diff = -diff
		}
		if diff < bestDiff {
			bestDiff = diff
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return 0
	}
	entryOff := 6 + bestIdx*16
	imgSize := binary.LittleEndian.Uint32(ico[entryOff+8 : entryOff+12])
	imgOffset := binary.LittleEndian.Uint32(ico[entryOff+12 : entryOff+16])
	if imgSize == 0 || int64(imgOffset)+int64(imgSize) > int64(len(ico)) {
		return 0
	}
	payload := ico[imgOffset : imgOffset+imgSize]
	h, _, _ := procCreateIconFromResourceEx.Call(
		uintptr(unsafe.Pointer(&payload[0])),
		uintptr(len(payload)),
		1, // fIcon = TRUE
		0x00030000,
		0,
		0,
		lrDefaultSize,
	)
	return h
}

// desktopInstanceID 将数据目录归一化后生成稳定短哈希，用于单实例互斥与窗口定位。
func desktopInstanceID(dataDir string) string {
	norm := strings.ToLower(filepath.Clean(strings.TrimSpace(dataDir)))
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:6])
}
