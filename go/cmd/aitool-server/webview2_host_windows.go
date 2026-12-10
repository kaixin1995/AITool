//go:build windows && !headless_server

package main

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/jchv/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
)

const (
	eNoInterface = uintptr(0x80004002)

	wsOverlappedWindow = 0x00CF0000
	colorWindowPlusOne = 6 // COLOR_WINDOW + 1（浅色背景画刷，避免首帧黑屏闪烁）
	smCxScreen         = 0
	smCyScreen         = 1
	idcArrow           = 32512

	wvMoveFocusProgrammatic = 0
	wvPermClipboardRead     = 6
	wvPermStateAllow        = 1
)

// externalLinkPostMessageJS 将非同源的 window.open 与 target="_blank" 外链发给宿主用系统默认浏览器打开。
const externalLinkPostMessageJS = `(function(){
  if (window.__aitoolDesktopLinkPatched) return;
  window.__aitoolDesktopLinkPatched = true;
  function isExternalHttp(raw) {
    try {
      var u = new URL(raw, window.location.href);
      if (u.protocol !== 'http:' && u.protocol !== 'https:') return false;
      return u.host !== window.location.host;
    } catch (e) {
      return false;
    }
  }
  function notifyHost(url) {
    if (window.chrome && window.chrome.webview && typeof window.chrome.webview.postMessage === 'function') {
      window.chrome.webview.postMessage('open_external:' + url);
      return true;
    }
    return false;
  }
  var origOpen = window.open;
  window.open = function(url, target, features) {
    if (typeof url === 'string' && isExternalHttp(url) && notifyHost(url)) {
      return null;
    }
    return origOpen ? origOpen.apply(window, arguments) : null;
  };
  document.addEventListener('click', function(ev) {
    var el = ev.target;
    while (el && el.tagName !== 'A') el = el.parentElement;
    if (!el || !el.href) return;
    if (el.target === '_blank' && isExternalHttp(el.href) && notifyHost(el.href)) {
      ev.preventDefault();
    }
  }, true);
})();`

// hrFailed 按 Windows COM 32 位有符号 HRESULT 规范严格判负，彻底规避 64 位 uintptr 零扩展误判。
func hrFailed(hr uintptr) bool {
	return int32(uint32(hr)) < 0
}

// ---- WebView2 COM VTable 定义（严格对齐微软官方 WebView2 IDL 偏移顺序） ----

type wvUnknownVtbl struct {
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
}

type wvEnvironmentVtbl struct {
	wvUnknownVtbl
	CreateCoreWebView2Controller     uintptr
	CreateWebResourceResponse        uintptr
	GetBrowserVersionString          uintptr
	AddNewBrowserVersionAvailable    uintptr
	RemoveNewBrowserVersionAvailable uintptr
}

type wvEnvironment struct {
	vtbl *wvEnvironmentVtbl
}

type wvControllerVtbl struct {
	wvUnknownVtbl
	GetIsVisible                      uintptr
	PutIsVisible                      uintptr
	GetBounds                         uintptr
	PutBounds                         uintptr
	GetZoomFactor                     uintptr
	PutZoomFactor                     uintptr
	AddZoomFactorChanged              uintptr
	RemoveZoomFactorChanged           uintptr
	SetBoundsAndZoomFactor            uintptr
	MoveFocus                         uintptr
	AddMoveFocusRequested             uintptr
	RemoveMoveFocusRequested          uintptr
	AddGotFocus                       uintptr
	RemoveGotFocus                    uintptr
	AddLostFocus                      uintptr
	RemoveLostFocus                   uintptr
	AddAcceleratorKeyPressed          uintptr
	RemoveAcceleratorKeyPressed       uintptr
	GetParentWindow                   uintptr
	PutParentWindow                   uintptr
	NotifyParentWindowPositionChanged uintptr
	Close                             uintptr
	GetCoreWebView2                   uintptr
}

type wvController struct {
	vtbl *wvControllerVtbl
}

type wvCoreVtbl struct {
	wvUnknownVtbl
	GetSettings                            uintptr
	GetSource                              uintptr
	Navigate                               uintptr
	NavigateToString                       uintptr
	AddNavigationStarting                  uintptr
	RemoveNavigationStarting               uintptr
	AddContentLoading                      uintptr
	RemoveContentLoading                   uintptr
	AddSourceChanged                       uintptr
	RemoveSourceChanged                    uintptr
	AddHistoryChanged                      uintptr
	RemoveHistoryChanged                   uintptr
	AddNavigationCompleted                 uintptr
	RemoveNavigationCompleted              uintptr
	AddFrameNavigationStarting             uintptr
	RemoveFrameNavigationStarting          uintptr
	AddFrameNavigationCompleted            uintptr
	RemoveFrameNavigationCompleted         uintptr
	AddScriptDialogOpening                 uintptr
	RemoveScriptDialogOpening              uintptr
	AddPermissionRequested                 uintptr
	RemovePermissionRequested              uintptr
	AddProcessFailed                       uintptr
	RemoveProcessFailed                    uintptr
	AddScriptToExecuteOnDocumentCreated    uintptr
	RemoveScriptToExecuteOnDocumentCreated uintptr
	ExecuteScript                          uintptr
	CapturePreview                         uintptr
	Reload                                 uintptr
	PostWebMessageAsJSON                   uintptr
	PostWebMessageAsString                 uintptr
	AddWebMessageReceived                  uintptr
	RemoveWebMessageReceived               uintptr
	CallDevToolsProtocolMethod             uintptr
	GetBrowserProcessID                    uintptr
	GetCanGoBack                           uintptr
	GetCanGoForward                        uintptr
	GoBack                                 uintptr
	GoForward                              uintptr
	GetDevToolsProtocolEventReceiver       uintptr
	Stop                                   uintptr
	AddNewWindowRequested                  uintptr
	RemoveNewWindowRequested               uintptr
	AddDocumentTitleChanged                uintptr
	RemoveDocumentTitleChanged             uintptr
	GetDocumentTitle                       uintptr
	AddHostObjectToScript                  uintptr
	RemoveHostObjectFromScript             uintptr
	OpenDevToolsWindow                     uintptr
	AddContainsFullScreenElementChanged    uintptr
	RemoveContainsFullScreenElementChanged uintptr
	GetContainsFullScreenElement           uintptr
	AddWebResourceRequested                uintptr
	RemoveWebResourceRequested             uintptr
	AddWebResourceRequestedFilter          uintptr
	RemoveWebResourceRequestedFilter       uintptr
	AddWindowCloseRequested                uintptr
	RemoveWindowCloseRequested             uintptr
}

type wvCore struct {
	vtbl *wvCoreVtbl
}

type wvSettingsVtbl struct {
	wvUnknownVtbl
	GetIsScriptEnabled                  uintptr
	PutIsScriptEnabled                  uintptr
	GetIsWebMessageEnabled              uintptr
	PutIsWebMessageEnabled              uintptr
	GetAreDefaultScriptDialogsEnabled   uintptr
	PutAreDefaultScriptDialogsEnabled   uintptr
	GetIsStatusBarEnabled               uintptr
	PutIsStatusBarEnabled               uintptr
	GetAreDevToolsEnabled               uintptr
	PutAreDevToolsEnabled               uintptr
	GetAreDefaultContextMenusEnabled    uintptr
	PutAreDefaultContextMenusEnabled    uintptr
	GetAreHostObjectsAllowed            uintptr
	PutAreHostObjectsAllowed            uintptr
	GetIsZoomControlEnabled             uintptr
	PutIsZoomControlEnabled             uintptr
	GetIsBuiltInErrorPageEnabled        uintptr
	PutIsBuiltInErrorPageEnabled        uintptr
	GetUserAgent                        uintptr
	PutUserAgent                        uintptr
	GetAreBrowserAcceleratorKeysEnabled uintptr
	PutAreBrowserAcceleratorKeysEnabled uintptr
	GetIsPasswordAutosaveEnabled        uintptr
	PutIsPasswordAutosaveEnabled        uintptr
	GetIsGeneralAutofillEnabled         uintptr
	PutIsGeneralAutofillEnabled         uintptr
	GetIsPinchZoomEnabled               uintptr
	PutIsPinchZoomEnabled               uintptr
	GetIsSwipeNavigationEnabled         uintptr
	PutIsSwipeNavigationEnabled         uintptr
}

type wvSettings struct {
	vtbl *wvSettingsVtbl
}

type wvWebMessageArgsVtbl struct {
	wvUnknownVtbl
	GetSource                uintptr
	GetWebMessageAsJSON      uintptr
	TryGetWebMessageAsString uintptr
}

type wvWebMessageArgs struct {
	vtbl *wvWebMessageArgsVtbl
}

type wvNewWindowArgsVtbl struct {
	wvUnknownVtbl
	GetUri       uintptr
	PutNewWindow uintptr
	GetNewWindow uintptr
	PutHandled   uintptr
	GetHandled   uintptr
}

type wvNewWindowArgs struct {
	vtbl *wvNewWindowArgsVtbl
}

type wvPermArgsVtbl struct {
	wvUnknownVtbl
	GetURI             uintptr
	GetPermissionKind  uintptr
	GetIsUserInitiated uintptr
	GetState           uintptr
	PutState           uintptr
	GetDeferral        uintptr
}

type wvPermArgs struct {
	vtbl *wvPermArgsVtbl
}

// ---- 包级单次注册 COM Handler VTable（防重复占用 syscall.NewCallback 槽位） ----

type wvCallbackVtbl struct {
	wvUnknownVtbl
	Invoke uintptr
}

type wvHandlerObj struct {
	vtbl *wvCallbackVtbl
	host *nativeWebViewWindow
}

var (
	wvVtblOnce          sync.Once
	wvEnvHandlerVtbl    wvCallbackVtbl
	wvCtrlHandlerVtbl   wvCallbackVtbl
	wvMsgHandlerVtbl    wvCallbackVtbl
	wvNewWinHandlerVtbl wvCallbackVtbl
	wvPermHandlerVtbl   wvCallbackVtbl
)

func initWebViewVtables() {
	wvVtblOnce.Do(func() {
		qi := windows.NewCallback(func(this *wvHandlerObj, iid uintptr, outObj *uintptr) uintptr {
			if outObj != nil {
				*outObj = 0
			}
			return eNoInterface
		})
		addRef := windows.NewCallback(func(this *wvHandlerObj) uintptr { return 1 })
		release := windows.NewCallback(func(this *wvHandlerObj) uintptr { return 1 })
		base := wvUnknownVtbl{QueryInterface: qi, AddRef: addRef, Release: release}

		wvEnvHandlerVtbl = wvCallbackVtbl{
			wvUnknownVtbl: base,
			Invoke: windows.NewCallback(func(this *wvHandlerObj, hr uintptr, env *wvEnvironment) uintptr {
				if this != nil && this.host != nil {
					this.host.onEnvironmentCompleted(hr, env)
				}
				return 0
			}),
		}
		wvCtrlHandlerVtbl = wvCallbackVtbl{
			wvUnknownVtbl: base,
			Invoke: windows.NewCallback(func(this *wvHandlerObj, hr uintptr, ctrl *wvController) uintptr {
				if this != nil && this.host != nil {
					this.host.onControllerCompleted(hr, ctrl)
				}
				return 0
			}),
		}
		wvMsgHandlerVtbl = wvCallbackVtbl{
			wvUnknownVtbl: base,
			Invoke: windows.NewCallback(func(this *wvHandlerObj, sender *wvCore, args *wvWebMessageArgs) uintptr {
				if this != nil && this.host != nil {
					this.host.onWebMessageReceived(args)
				}
				return 0
			}),
		}
		wvNewWinHandlerVtbl = wvCallbackVtbl{
			wvUnknownVtbl: base,
			Invoke: windows.NewCallback(func(this *wvHandlerObj, sender *wvCore, args *wvNewWindowArgs) uintptr {
				if this != nil && this.host != nil {
					this.host.onNewWindowRequested(args)
				}
				return 0
			}),
		}
		wvPermHandlerVtbl = wvCallbackVtbl{
			wvUnknownVtbl: base,
			Invoke: windows.NewCallback(func(this *wvHandlerObj, sender *wvCore, args *wvPermArgs) uintptr {
				if this != nil && this.host != nil {
					this.host.onPermissionRequested(args)
				}
				return 0
			}),
		}
	})
}

// ---- 原生 WebView2 窗口宿主 ----

type nativeWebViewWindow struct {
	hwnd uintptr

	env  *wvEnvironment
	ctrl *wvController
	core *wvCore

	// 强引用保持所有 COM 回调对象生命周期与宿主一致，绝不被 GC 提前回收。
	envHandler    *wvHandlerObj
	ctrlHandler   *wvHandlerObj
	msgHandler    *wvHandlerObj
	newWinHandler *wvHandlerObj
	permHandler   *wvHandlerObj

	initDone bool
	initErr  error
}

type nativeWindowConfig struct {
	HInstance windows.Handle
	ClassName string
	Title     string
	DataPath  string
	HIcon     uintptr
	Width     int
	Height    int
	WndProc   uintptr
}

func computeCenteredWindowRect(screenW, screenH, wantW, wantH, minW, minH int) (x, y, w, h int) {
	w, h = wantW, wantH
	if screenW > 0 {
		maxW := screenW * 9 / 10
		if w > maxW {
			w = maxW
		}
	}
	if screenH > 0 {
		maxH := screenH * 9 / 10
		if h > maxH {
			h = maxH
		}
	}
	if w < minW && (screenW == 0 || screenW >= minW) {
		w = minW
	}
	if h < minH && (screenH == 0 || screenH >= minH) {
		h = minH
	}
	if screenW > w {
		x = (screenW - w) / 2
	}
	if screenH > h {
		y = (screenH - h) / 2
	}
	return x, y, w, h
}

func createNativeWebViewWindow(cfg nativeWindowConfig) (*nativeWebViewWindow, error) {
	initWebViewVtables()

	ver, err := webviewloader.GetInstalledVersion()
	if err != nil {
		return nil, fmt.Errorf("检测 Edge WebView2 运行时失败: %w", err)
	}
	if strings.TrimSpace(ver) == "" {
		return nil, errors.New("未检测到 Microsoft Edge WebView2 Runtime")
	}

	classPtr, err := windows.UTF16PtrFromString(cfg.ClassName)
	if err != nil {
		return nil, err
	}
	titlePtr, err := windows.UTF16PtrFromString(cfg.Title)
	if err != nil {
		return nil, err
	}
	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		LpfnWndProc:   cfg.WndProc,
		HInstance:     cfg.HInstance,
		HIcon:         windows.Handle(cfg.HIcon),
		HIconSm:       windows.Handle(cfg.HIcon),
		HCursor:       windows.Handle(cursor),
		HbrBackground: windows.Handle(colorWindowPlusOne),
		LpszClassName: classPtr,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	sx, _, _ := procGetSystemMetrics.Call(smCxScreen)
	sy, _, _ := procGetSystemMetrics.Call(smCyScreen)
	posX, posY, winW, winH := computeCenteredWindowRect(int(sx), int(sy), cfg.Width, cfg.Height, 960, 640)

	// 先创建隐藏窗口，待 WebView2 Controller 初始化成功后再显示，彻底避免失败时屏幕闪烁空框。
	hwnd, _, callErr := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(classPtr)),
		uintptr(unsafe.Pointer(titlePtr)),
		wsOverlappedWindow,
		uintptr(posX),
		uintptr(posY),
		uintptr(winW),
		uintptr(winH),
		0,
		0,
		uintptr(cfg.HInstance),
		0,
	)
	if hwnd == 0 {
		return nil, fmt.Errorf("创建主窗口失败: %v", callErr)
	}

	host := &nativeWebViewWindow{hwnd: hwnd}
	host.envHandler = &wvHandlerObj{vtbl: &wvEnvHandlerVtbl, host: host}
	host.ctrlHandler = &wvHandlerObj{vtbl: &wvCtrlHandlerVtbl, host: host}
	host.msgHandler = &wvHandlerObj{vtbl: &wvMsgHandlerVtbl, host: host}
	host.newWinHandler = &wvHandlerObj{vtbl: &wvNewWinHandlerVtbl, host: host}
	host.permHandler = &wvHandlerObj{vtbl: &wvPermHandlerVtbl, host: host}

	dataPathPtr, err := windows.UTF16PtrFromString(cfg.DataPath)
	if err != nil {
		_, _, _ = procDestroyWindow.Call(hwnd)
		return nil, err
	}

	hr, loadErr := webviewloader.CreateCoreWebView2EnvironmentWithOptions(
		nil,
		dataPathPtr,
		0,
		uintptr(unsafe.Pointer(host.envHandler)),
	)
	if loadErr != nil {
		_, _, _ = procDestroyWindow.Call(hwnd)
		return nil, fmt.Errorf("调用 WebView2Loader 失败: %w", loadErr)
	}
	if hrFailed(hr) {
		_, _, _ = procDestroyWindow.Call(hwnd)
		return nil, fmt.Errorf("CreateCoreWebView2EnvironmentWithOptions 失败: HRESULT=0x%08x", uint32(hr))
	}

	// 局部初始化消息泵：等待异步 Environment -> Controller 回调完成。
	var msg winMsg
	for !host.initDone {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 || msg.Message == wmQuit {
			if host.initErr == nil && !host.initDone {
				host.initErr = errors.New("WebView2 初始化期间消息循环提前结束")
			}
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	if host.initErr != nil || host.ctrl == nil || host.core == nil {
		errOut := host.initErr
		if errOut == nil {
			errOut = errors.New("WebView2 控制器初始化未完成")
		}
		host.close()
		_, _, _ = procDestroyWindow.Call(hwnd)
		return nil, errOut
	}

	return host, nil
}

func (w *nativeWebViewWindow) finishInit(err error) {
	if err != nil && w.initErr == nil {
		w.initErr = err
	}
	w.initDone = true
	if w.hwnd != 0 {
		_, _, _ = procPostMessageW.Call(w.hwnd, wmNull, 0, 0)
	}
}

func (w *nativeWebViewWindow) onEnvironmentCompleted(hr uintptr, env *wvEnvironment) {
	if hrFailed(hr) || env == nil {
		w.finishInit(fmt.Errorf("CreateCoreWebView2Environment 异步失败: HRESULT=0x%08x", uint32(hr)))
		return
	}
	_, _, _ = syscall.SyscallN(env.vtbl.AddRef, uintptr(unsafe.Pointer(env)))
	w.env = env

	r, _, _ := syscall.SyscallN(
		env.vtbl.CreateCoreWebView2Controller,
		uintptr(unsafe.Pointer(env)),
		w.hwnd,
		uintptr(unsafe.Pointer(w.ctrlHandler)),
	)
	if hrFailed(r) {
		w.finishInit(fmt.Errorf("CreateCoreWebView2Controller 调用失败: HRESULT=0x%08x", uint32(r)))
	}
}

func (w *nativeWebViewWindow) onControllerCompleted(hr uintptr, ctrl *wvController) {
	if hrFailed(hr) || ctrl == nil {
		w.finishInit(fmt.Errorf("CreateCoreWebView2Controller 异步失败: HRESULT=0x%08x", uint32(hr)))
		return
	}
	_, _, _ = syscall.SyscallN(ctrl.vtbl.AddRef, uintptr(unsafe.Pointer(ctrl)))
	w.ctrl = ctrl

	var core *wvCore
	r, _, _ := syscall.SyscallN(
		ctrl.vtbl.GetCoreWebView2,
		uintptr(unsafe.Pointer(ctrl)),
		uintptr(unsafe.Pointer(&core)),
	)
	if hrFailed(r) || core == nil {
		w.finishInit(fmt.Errorf("GetCoreWebView2 失败: HRESULT=0x%08x", uint32(r)))
		return
	}
	_, _, _ = syscall.SyscallN(core.vtbl.AddRef, uintptr(unsafe.Pointer(core)))
	w.core = core

	// 配置桌面端最佳实践 Settings（开启右键复制粘贴、屏蔽左下角悬浮状态栏、允许脚本与快捷键）。
	var settings *wvSettings
	sr, _, _ := syscall.SyscallN(
		core.vtbl.GetSettings,
		uintptr(unsafe.Pointer(core)),
		uintptr(unsafe.Pointer(&settings)),
	)
	if !hrFailed(sr) && settings != nil {
		_, _, _ = syscall.SyscallN(settings.vtbl.PutIsScriptEnabled, uintptr(unsafe.Pointer(settings)), 1)
		_, _, _ = syscall.SyscallN(settings.vtbl.PutIsWebMessageEnabled, uintptr(unsafe.Pointer(settings)), 1)
		_, _, _ = syscall.SyscallN(settings.vtbl.PutAreDefaultScriptDialogsEnabled, uintptr(unsafe.Pointer(settings)), 1)
		_, _, _ = syscall.SyscallN(settings.vtbl.PutIsStatusBarEnabled, uintptr(unsafe.Pointer(settings)), 0)
		_, _, _ = syscall.SyscallN(settings.vtbl.PutAreDefaultContextMenusEnabled, uintptr(unsafe.Pointer(settings)), 1)
		_, _, _ = syscall.SyscallN(settings.vtbl.PutAreDevToolsEnabled, uintptr(unsafe.Pointer(settings)), 1)
		_, _, _ = syscall.SyscallN(settings.vtbl.PutAreBrowserAcceleratorKeysEnabled, uintptr(unsafe.Pointer(settings)), 1)
		_, _, _ = syscall.SyscallN(settings.vtbl.Release, uintptr(unsafe.Pointer(settings)))
	}

	var token int64
	_, _, _ = syscall.SyscallN(core.vtbl.AddNewWindowRequested, uintptr(unsafe.Pointer(core)), uintptr(unsafe.Pointer(w.newWinHandler)), uintptr(unsafe.Pointer(&token)))
	_, _, _ = syscall.SyscallN(core.vtbl.AddWebMessageReceived, uintptr(unsafe.Pointer(core)), uintptr(unsafe.Pointer(w.msgHandler)), uintptr(unsafe.Pointer(&token)))
	_, _, _ = syscall.SyscallN(core.vtbl.AddPermissionRequested, uintptr(unsafe.Pointer(core)), uintptr(unsafe.Pointer(w.permHandler)), uintptr(unsafe.Pointer(&token)))

	if jsPtr, err := windows.UTF16PtrFromString(externalLinkPostMessageJS); err == nil {
		_, _, _ = syscall.SyscallN(core.vtbl.AddScriptToExecuteOnDocumentCreated, uintptr(unsafe.Pointer(core)), uintptr(unsafe.Pointer(jsPtr)), 0)
	}

	w.syncBounds()
	w.setVisible(true)
	w.finishInit(nil)
}

func (w *nativeWebViewWindow) onNewWindowRequested(args *wvNewWindowArgs) {
	if args == nil {
		return
	}
	var uriPtr *uint16
	hr, _, _ := syscall.SyscallN(args.vtbl.GetUri, uintptr(unsafe.Pointer(args)), uintptr(unsafe.Pointer(&uriPtr)))
	if uriPtr != nil {
		defer windows.CoTaskMemFree(unsafe.Pointer(uriPtr))
	}
	if hrFailed(hr) || uriPtr == nil {
		return
	}
	rawURL := windows.UTF16PtrToString(uriPtr)
	if isSafeExternalHTTPURL(rawURL) {
		openSystemBrowser(rawURL)
		_, _, _ = syscall.SyscallN(args.vtbl.PutHandled, uintptr(unsafe.Pointer(args)), 1)
	}
}

func (w *nativeWebViewWindow) onWebMessageReceived(args *wvWebMessageArgs) {
	if args == nil {
		return
	}
	var msgPtr *uint16
	hr, _, _ := syscall.SyscallN(args.vtbl.TryGetWebMessageAsString, uintptr(unsafe.Pointer(args)), uintptr(unsafe.Pointer(&msgPtr)))
	if msgPtr != nil {
		defer windows.CoTaskMemFree(unsafe.Pointer(msgPtr))
	}
	if hrFailed(hr) || msgPtr == nil {
		return
	}
	msg := windows.UTF16PtrToString(msgPtr)
	if strings.HasPrefix(msg, "open_external:") {
		target := strings.TrimPrefix(msg, "open_external:")
		openSystemBrowser(target)
	}
}

func (w *nativeWebViewWindow) onPermissionRequested(args *wvPermArgs) {
	if args == nil {
		return
	}
	var kind uint32
	hr, _, _ := syscall.SyscallN(args.vtbl.GetPermissionKind, uintptr(unsafe.Pointer(args)), uintptr(unsafe.Pointer(&kind)))
	if !hrFailed(hr) && kind == wvPermClipboardRead {
		_, _, _ = syscall.SyscallN(args.vtbl.PutState, uintptr(unsafe.Pointer(args)), wvPermStateAllow)
	}
}

func (w *nativeWebViewWindow) navigate(rawURL string) {
	if w == nil || w.core == nil {
		return
	}
	if uPtr, err := windows.UTF16PtrFromString(rawURL); err == nil {
		_, _, _ = syscall.SyscallN(w.core.vtbl.Navigate, uintptr(unsafe.Pointer(w.core)), uintptr(unsafe.Pointer(uPtr)))
	}
}

func (w *nativeWebViewWindow) syncBounds() {
	if w == nil || w.ctrl == nil || w.hwnd == 0 {
		return
	}
	var rc winRect
	_, _, _ = procGetClientRect.Call(w.hwnd, uintptr(unsafe.Pointer(&rc)))
	switch runtime.GOARCH {
	case "arm64":
		words := (*[2]uintptr)(unsafe.Pointer(&rc))
		_, _, _ = syscall.SyscallN(w.ctrl.vtbl.PutBounds, uintptr(unsafe.Pointer(w.ctrl)), words[0], words[1])
	case "386":
		_, _, _ = syscall.SyscallN(
			w.ctrl.vtbl.PutBounds,
			uintptr(unsafe.Pointer(w.ctrl)),
			uintptr(rc.Left), uintptr(rc.Top), uintptr(rc.Right), uintptr(rc.Bottom),
		)
	default:
		// Windows x64 ABI：16 字节 RECT 结构体按值传参时通过隐藏指针传递。
		_, _, _ = syscall.SyscallN(w.ctrl.vtbl.PutBounds, uintptr(unsafe.Pointer(w.ctrl)), uintptr(unsafe.Pointer(&rc)))
	}
}

func (w *nativeWebViewWindow) setVisible(visible bool) {
	if w == nil || w.ctrl == nil {
		return
	}
	v := uintptr(0)
	if visible {
		v = 1
	}
	_, _, _ = syscall.SyscallN(w.ctrl.vtbl.PutIsVisible, uintptr(unsafe.Pointer(w.ctrl)), v)
}

func (w *nativeWebViewWindow) notifyMoved() {
	if w == nil || w.ctrl == nil {
		return
	}
	_, _, _ = syscall.SyscallN(w.ctrl.vtbl.NotifyParentWindowPositionChanged, uintptr(unsafe.Pointer(w.ctrl)))
}

func (w *nativeWebViewWindow) focus() {
	if w == nil || w.ctrl == nil {
		return
	}
	_, _, _ = syscall.SyscallN(w.ctrl.vtbl.MoveFocus, uintptr(unsafe.Pointer(w.ctrl)), wvMoveFocusProgrammatic)
}

func (w *nativeWebViewWindow) close() {
	if w == nil {
		return
	}
	if w.ctrl != nil {
		_, _, _ = syscall.SyscallN(w.ctrl.vtbl.Close, uintptr(unsafe.Pointer(w.ctrl)))
		_, _, _ = syscall.SyscallN(w.ctrl.vtbl.Release, uintptr(unsafe.Pointer(w.ctrl)))
		w.ctrl = nil
	}
	if w.core != nil {
		_, _, _ = syscall.SyscallN(w.core.vtbl.Release, uintptr(unsafe.Pointer(w.core)))
		w.core = nil
	}
	if w.env != nil {
		_, _, _ = syscall.SyscallN(w.env.vtbl.Release, uintptr(unsafe.Pointer(w.env)))
		w.env = nil
	}
}
