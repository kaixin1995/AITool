//go:build windows && !headless_server

package main

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type desktopApp struct {
	rt               *gatewayRuntime
	hInstance        windows.Handle
	msgHwnd          uintptr
	webHwnd          uintptr
	closingWebHwnd   uintptr
	wv               *nativeWebViewWindow
	hIcon            uintptr
	iconOwned        bool
	wmTaskbarCreated uint32

	trayAdded    atomic.Bool
	allowQuit    atomic.Bool
	balloonShown atomic.Bool
	quitOnce     sync.Once
}

var (
	activeDesktopMu  sync.RWMutex
	activeDesktopApp *desktopApp

	wndProcOnce    sync.Once
	msgWndProcPtr  uintptr
	mainWndProcPtr uintptr
)

func getActiveDesktopApp() *desktopApp {
	activeDesktopMu.RLock()
	defer activeDesktopMu.RUnlock()
	return activeDesktopApp
}

func setActiveDesktopApp(app *desktopApp) {
	activeDesktopMu.Lock()
	activeDesktopApp = app
	activeDesktopMu.Unlock()
}

func ensureDesktopWndProcs() {
	wndProcOnce.Do(func() {
		msgWndProcPtr = windows.NewCallback(desktopMsgWndProc)
		mainWndProcPtr = windows.NewCallback(desktopMainWndProc)
	})
}

func runPlatformApp(opts appLaunchOptions) int {
	if opts.Headless {
		return runHeadless(opts)
	}
	return runDesktopApp(opts)
}

func runDesktopApp(opts appLaunchOptions) int {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	enablePerMonitorDPIV2()
	initCOMApartment()
	ensureDesktopWndProcs()

	instID := desktopInstanceID(opts.Paths.DataDir)
	msgClassName := "AIToolDesktopMsgWnd_" + instID
	mainClassName := "AIToolDesktopMainWnd_" + instID
	mutexName := `Local\AIToolDesktopMutex_` + instID

	mutexNamePtr, _ := windows.UTF16PtrFromString(mutexName)
	mutexHandle, mutexErr := windows.CreateMutex(nil, false, mutexNamePtr)
	if mutexErr == windows.ERROR_ALREADY_EXISTS {
		// 检测到同数据目录已有实例运行：向其隐藏消息窗口发送唤醒指令并静默退出当前进程。
		classPtr, _ := windows.UTF16PtrFromString(msgClassName)
		if existing, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(classPtr)), 0); existing != 0 {
			_, _, _ = procPostMessageW.Call(existing, wmShowExistingWindow, 0, 0)
		}
		if mutexHandle != 0 {
			_ = windows.CloseHandle(mutexHandle)
		}
		return 0
	}
	if mutexHandle != 0 {
		defer func() { _ = windows.CloseHandle(mutexHandle) }()
	}

	rt, err := startGatewayRuntime(opts.Paths, opts.PortOverride, opts.PprofAddr)
	if err != nil {
		if isInteractiveDefaultDesktop() {
			showErrorMessageBox(
				"AI-Tool 启动失败",
				fmt.Sprintf("本地网关初始化失败，程序无法启动：\n\n%v", err),
			)
		}
		return 1
	}
	defer rt.Shutdown()

	var hInstance windows.Handle
	_ = windows.GetModuleHandleEx(0, nil, &hInstance)
	hIcon, iconOwned := loadAppIcon(hInstance)

	app := &desktopApp{
		rt:        rt,
		hInstance: hInstance,
		hIcon:     hIcon,
		iconOwned: iconOwned,
	}
	if msgNamePtr, err := windows.UTF16PtrFromString("TaskbarCreated"); err == nil {
		id, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(msgNamePtr)))
		app.wmTaskbarCreated = uint32(id)
	}
	setActiveDesktopApp(app)
	defer func() {
		app.removeTrayIcon()
		if app.wv != nil {
			app.wv.close()
			app.wv = nil
		}
		if app.msgHwnd != 0 {
			_, _, _ = procDestroyWindow.Call(app.msgHwnd)
			app.msgHwnd = 0
		}
		if app.iconOwned && app.hIcon != 0 {
			_, _, _ = procDestroyIcon.Call(app.hIcon)
			app.hIcon = 0
		}
		setActiveDesktopApp(nil)
	}()

	if err := app.createMessageWindow(msgClassName); err != nil {
		if isInteractiveDefaultDesktop() {
			showErrorMessageBox("AI-Tool 启动失败", fmt.Sprintf("创建托盘宿主窗口失败：\n\n%v", err))
		}
		return 1
	}
	app.addTrayIcon()

	// 监听系统信号与本地网关异常退出：安全通知 UI 主线程优雅退出消息循环。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	stopWatcher := make(chan struct{})
	defer func() {
		signal.Stop(sigCh)
		close(stopWatcher)
	}()
	go func() {
		select {
		case <-stopWatcher:
		case <-sigCh:
			app.postQuitToUI()
		case srvErr := <-rt.Wait():
			if srvErr != nil && !app.allowQuit.Load() && rt.Logger != nil {
				rt.Logger.Error("桌面宿主: 本地网关意外退出", "error", srvErr)
			}
			app.postQuitToUI()
		}
	}()

	// 创建零崩溃纯 Go WebView2 原生主窗口（无闪烁：初始化完全就绪后才 ShowWindow）。
	wvDataPath := filepath.Join(rt.DataDir, "webview2")
	_ = os.MkdirAll(wvDataPath, 0o755)
	wv, wvErr := createNativeWebViewWindow(nativeWindowConfig{
		HInstance: hInstance,
		ClassName: mainClassName,
		Title:     "AI-Tool",
		DataPath:  wvDataPath,
		HIcon:     hIcon,
		Width:     1360,
		Height:    860,
		WndProc:   mainWndProcPtr,
	})
	if wvErr != nil {
		if rt.Logger != nil {
			rt.Logger.Warn("桌面宿主: 原生 WebView2 窗口不可用，已切换为后台托盘 + 浏览器模式", "error", wvErr, "url", rt.LocalURL)
		}
		if isInteractiveDefaultDesktop() {
			openSystemBrowser(rt.LocalURL)
			app.showTrayBalloon(
				"AI-Tool 已在浏览器打开",
				"当前环境未启用内置窗口，已为您打开默认浏览器；本地网关在托盘持续运行。",
			)
		}
	} else {
		app.wv = wv
		app.webHwnd = wv.hwnd
		if app.hIcon != 0 {
			_, _, _ = procSendMessageW.Call(app.webHwnd, wmSetIcon, iconBig, app.hIcon)
			_, _, _ = procSendMessageW.Call(app.webHwnd, wmSetIcon, iconSmall, app.hIcon)
		}
		_, _, _ = procShowWindow.Call(app.webHwnd, swShow)
		_, _, _ = procUpdateWindow.Call(app.webHwnd)
		_, _, _ = procSetForegroundWindow.Call(app.webHwnd)
		wv.setVisible(true)
		wv.syncBounds()
		wv.navigate(rt.LocalURL)
		wv.focus()
	}

	// 统一 Win32 主消息循环（同时服务主窗口、系统托盘、单实例唤醒及无 WebView2 降级模式）。
	app.runMessageLoop()

	if rt.Logger != nil {
		rt.Logger.Info("桌面宿主: 窗口消息循环已退出，开始优雅关闭网关")
	}
	return 0
}

func (a *desktopApp) createMessageWindow(className string) error {
	classPtr, err := windows.UTF16PtrFromString(className)
	if err != nil {
		return err
	}
	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		LpfnWndProc:   msgWndProcPtr,
		HInstance:     a.hInstance,
		LpszClassName: classPtr,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, callErr := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(classPtr)),
		uintptr(unsafe.Pointer(classPtr)),
		0,
		0, 0, 0, 0,
		0,
		0,
		uintptr(a.hInstance),
		0,
	)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowExW 失败: %v", callErr)
	}
	a.msgHwnd = hwnd
	return nil
}

func (a *desktopApp) trayTooltip() string {
	hostPort := strings.TrimPrefix(a.rt.LocalURL, "http://")
	return fmt.Sprintf("AI-Tool 本地网关 (%s)", hostPort)
}

func (a *desktopApp) addTrayIcon() {
	if a.msgHwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = a.msgHwnd
	nid.UID = 1
	nid.UFlags = nifMessage | nifIcon | nifTip
	nid.UCallbackMessage = wmTrayCallback
	nid.HIcon = a.hIcon
	copyUTF16Fixed(nid.SzTip[:], a.trayTooltip())

	ret, _, _ := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	if ret != 0 {
		a.trayAdded.Store(true)
	}
}

func (a *desktopApp) removeTrayIcon() {
	if !a.trayAdded.Swap(false) || a.msgHwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = a.msgHwnd
	nid.UID = 1
	_, _, _ = procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
}

func (a *desktopApp) showTrayBalloon(title, body string) {
	if !a.trayAdded.Load() || a.msgHwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = a.msgHwnd
	nid.UID = 1
	nid.UFlags = nifInfo
	nid.DwInfoFlags = niifInfo
	copyUTF16Fixed(nid.SzInfoTitle[:], title)
	copyUTF16Fixed(nid.SzInfo[:], body)
	_, _, _ = procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func (a *desktopApp) restoreMainWindow() {
	if a.webHwnd == 0 {
		if isInteractiveDefaultDesktop() {
			openSystemBrowser(a.rt.LocalURL)
		}
		return
	}
	iconic, _, _ := procIsIconic.Call(a.webHwnd)
	if iconic != 0 {
		_, _, _ = procShowWindow.Call(a.webHwnd, swRestore)
	} else {
		_, _, _ = procShowWindow.Call(a.webHwnd, swShow)
	}
	if a.wv != nil {
		a.wv.setVisible(true)
		a.wv.syncBounds()
	}
	_, _, _ = procBringWindowToTop.Call(a.webHwnd)
	_, _, _ = procSetForegroundWindow.Call(a.webHwnd)
	_, _, _ = procSetFocus.Call(a.webHwnd)
	if a.wv != nil {
		a.wv.focus()
	}
}

func (a *desktopApp) showTrayContextMenu() {
	if a.msgHwnd == 0 {
		return
	}
	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer func() { _, _, _ = procDestroyMenu.Call(hMenu) }()

	appendItem := func(flags uintptr, id uintptr, label string) {
		if label == "" {
			_, _, _ = procAppendMenuW.Call(hMenu, flags, id, 0)
			return
		}
		ptr, _ := windows.UTF16PtrFromString(label)
		_, _, _ = procAppendMenuW.Call(hMenu, flags, id, uintptr(unsafe.Pointer(ptr)))
	}

	hostPort := strings.TrimPrefix(a.rt.LocalURL, "http://")
	appendItem(mfString, trayMenuOpenMain, "打开 AI-Tool 主界面")
	appendItem(mfString, trayMenuOpenBrowser, fmt.Sprintf("在浏览器中打开 (%s)", hostPort))
	appendItem(mfString, trayMenuOpenDataDir, "打开数据目录")
	appendItem(mfSeparator, 0, "")
	appendItem(mfString, trayMenuQuit, "退出 AI-Tool")
	_, _, _ = procSetMenuDefaultItem.Call(hMenu, trayMenuOpenMain, 0)

	var pt winPoint
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	_, _, _ = procSetForegroundWindow.Call(a.msgHwnd)

	cmd, _, _ := procTrackPopupMenu.Call(
		hMenu,
		tpmRightButton|tpmBottomAlign|tpmReturnCmd,
		uintptr(pt.X),
		uintptr(pt.Y),
		0,
		a.msgHwnd,
		0,
	)
	_, _, _ = procPostMessageW.Call(a.msgHwnd, wmNull, 0, 0)

	switch cmd {
	case trayMenuOpenMain:
		a.restoreMainWindow()
	case trayMenuOpenBrowser:
		openSystemBrowser(a.rt.LocalURL)
	case trayMenuOpenDataDir:
		openExplorerDir(a.rt.DataDir)
	case trayMenuQuit:
		a.requestQuitOnUIThread()
	}
}

// postQuitToUI 供后台协程安全通知 UI 主线程执行退出。
func (a *desktopApp) postQuitToUI() {
	a.allowQuit.Store(true)
	if a.msgHwnd != 0 {
		_, _, _ = procPostMessageW.Call(a.msgHwnd, wmRequestQuit, 0, 0)
	}
}

// requestQuitOnUIThread 必须在 UI 线程调用：移除托盘图标并销毁主窗口以优雅退出消息循环。
func (a *desktopApp) requestQuitOnUIThread() {
	a.quitOnce.Do(func() {
		a.allowQuit.Store(true)
		a.removeTrayIcon()
		if a.wv != nil {
			a.wv.close()
			a.wv = nil
		}
		if a.webHwnd != 0 {
			hwnd := a.webHwnd
			a.webHwnd = 0
			a.closingWebHwnd = hwnd
			_, _, _ = procDestroyWindow.Call(hwnd)
			return
		}
		_, _, _ = procPostQuitMessage.Call(0)
	})
}

func (a *desktopApp) runMessageLoop() {
	var msg winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 || msg.Message == wmQuit {
			return
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

// desktopMsgWndProc 隐藏消息窗口过程：负责系统托盘点击、右键菜单、单实例唤醒与任务栏重建恢复。
func desktopMsgWndProc(hwnd, msg, wp, lp uintptr) uintptr {
	app := getActiveDesktopApp()
	if app != nil {
		if app.wmTaskbarCreated != 0 && uint32(msg) == app.wmTaskbarCreated {
			app.trayAdded.Store(false)
			app.addTrayIcon()
			return 0
		}
		switch msg {
		case wmTrayCallback:
			switch uint16(lp & 0xffff) {
			case wmLButtonUp, wmLButtonDblClk:
				app.restoreMainWindow()
			case wmRButtonUp, wmContextMenu:
				app.showTrayContextMenu()
			}
			return 0
		case wmShowExistingWindow:
			app.restoreMainWindow()
			return 0
		case wmRequestQuit:
			app.requestQuitOnUIThread()
			return 0
		case wmQueryEndSession:
			app.allowQuit.Store(true)
			return 1
		case wmEndSession:
			if wp != 0 {
				app.requestQuitOnUIThread()
			}
			return 0
		case wmDestroy:
			app.removeTrayIcon()
			return 0
		}
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

// desktopMainWndProc 原生主窗口过程：处理 WebView2 缩放/移动/聚焦与关闭最小化到系统托盘。
func desktopMainWndProc(hwnd, msg, wp, lp uintptr) uintptr {
	app := getActiveDesktopApp()
	if app != nil {
		switch msg {
		case wmSize:
			if wp != sizeMinimized && app.wv != nil {
				app.wv.syncBounds()
			}
		case wmMove, wmMoving:
			if app.wv != nil {
				app.wv.notifyMoved()
			}
		case wmActivate:
			if uint16(wp&0xffff) != 0 && app.wv != nil {
				app.wv.focus()
			}
		case wmGetMinMaxInfo:
			if lp != 0 {
				mmi := *(**minMaxInfo)(unsafe.Pointer(&lp))
				mmi.PtMinTrackSize = winPoint{X: 960, Y: 640}
			}
			return 0
		case wmClose:
			if !app.allowQuit.Load() {
				_, _, _ = procShowWindow.Call(hwnd, swHide)
				if app.wv != nil {
					app.wv.setVisible(false)
				}
				if !app.balloonShown.Swap(true) {
					app.showTrayBalloon(
						"AI-Tool 已最小化到系统托盘",
						"本地代理网关仍在后台运行，点击右下角托盘图标可随时恢复界面。",
					)
				}
				return 0
			}
			app.requestQuitOnUIThread()
			return 0
		case wmQueryEndSession:
			app.allowQuit.Store(true)
			return 1
		case wmEndSession:
			if wp != 0 {
				app.requestQuitOnUIThread()
			}
			return 0
		case wmDestroy:
			if hwnd == app.closingWebHwnd {
				_, _, _ = procPostQuitMessage.Call(0)
			}
			return 0
		}
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}
