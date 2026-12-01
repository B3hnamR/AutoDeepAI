//go:build windows

package main

//go:generate go run github.com/tc-hib/go-winres@v0.3.3 simply --arch amd64,arm64,386 --icon ../../assets/logo.ico --manifest none --out appicon

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/wailsapp/go-webview2/pkg/combridge"
	"github.com/wailsapp/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
)

const (
	desktopWindowClass  = "AutoDeepAI.Desktop"
	desktopShowMsgName  = "AutoDeepAI.ShowWindow"
	taskbarCreatedEvent = "TaskbarCreated"
)

var (
	user32  = windows.NewLazySystemDLL("user32.dll")
	shell32 = windows.NewLazySystemDLL("shell32.dll")
	ole32   = windows.NewLazySystemDLL("ole32.dll")

	messageBox            = user32.NewProc("MessageBoxW")
	registerClass         = user32.NewProc("RegisterClassExW")
	unregisterClass       = user32.NewProc("UnregisterClassW")
	createWindow          = user32.NewProc("CreateWindowExW")
	destroyWindow         = user32.NewProc("DestroyWindow")
	defWindowProc         = user32.NewProc("DefWindowProcW")
	showWindow            = user32.NewProc("ShowWindow")
	setForegroundWindow   = user32.NewProc("SetForegroundWindow")
	isIconic              = user32.NewProc("IsIconic")
	findWindow            = user32.NewProc("FindWindowW")
	registerWindowMessage = user32.NewProc("RegisterWindowMessageW")
	loadCursor            = user32.NewProc("LoadCursorW")
	loadIcon              = user32.NewProc("LoadIconW")
	loadImage             = user32.NewProc("LoadImageW")
	destroyIcon           = user32.NewProc("DestroyIcon")
	getSystemMetrics      = user32.NewProc("GetSystemMetrics")
	getClientRect         = user32.NewProc("GetClientRect")
	getMessage            = user32.NewProc("GetMessageW")
	translateMessage      = user32.NewProc("TranslateMessage")
	dispatchMessage       = user32.NewProc("DispatchMessageW")
	postQuitMessage       = user32.NewProc("PostQuitMessage")
	postMessage           = user32.NewProc("PostMessageW")
	setTimer              = user32.NewProc("SetTimer")
	killTimer             = user32.NewProc("KillTimer")
	createPopupMenu       = user32.NewProc("CreatePopupMenu")
	appendMenu            = user32.NewProc("AppendMenuW")
	setMenuDefaultItem    = user32.NewProc("SetMenuDefaultItem")
	trackPopupMenu        = user32.NewProc("TrackPopupMenu")
	destroyMenu           = user32.NewProc("DestroyMenu")
	getCursorPos          = user32.NewProc("GetCursorPos")

	shellNotifyIcon = shell32.NewProc("Shell_NotifyIconW")

	coInitialize   = ole32.NewProc("CoInitializeEx")
	coUninitialize = ole32.NewProc("CoUninitialize")
)

var activeDesktopHWND atomic.Uintptr

func registerWinMsg(name string) uintptr {
	msg, _, _ := registerWindowMessage.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(name))))
	return msg
}

func singleInstance() (bool, func(), error) {
	profile, err := desktopProfilePath()
	if err != nil {
		return false, nil, err
	}
	// Copies using this profile share a lock, even with different listen ports.
	id := sha256.Sum256([]byte(strings.ToLower(profile)))
	name := windows.StringToUTF16Ptr(fmt.Sprintf(`Local\AutoDeepAI-WebView2-%x`, id[:16]))
	h, err := windows.CreateMutex(nil, false, name)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		_ = windows.CloseHandle(h)
		return true, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	return false, func() { _ = windows.CloseHandle(h) }, nil
}

func focusExistingDesktop() bool {
	hwnd, _, _ := findWindow.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(desktopWindowClass))), 0)
	if hwnd == 0 {
		return false
	}
	if msg := registerWinMsg(desktopShowMsgName); msg != 0 {
		postMessage.Call(hwnd, msg, 0, 0)
		return true
	}
	showWindow.Call(hwnd, swRestore)
	setForegroundWindow.Call(hwnd)
	return true
}

func notifyDesktopSettings() {
	if hwnd := activeDesktopHWND.Load(); hwnd != 0 {
		postMessage.Call(hwnd, wmAppSyncTray, 0, 0)
	}
}

func notify(title, message string) {
	messageBox.Call(0, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(message))),
		uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(title))), 0x10010) // MB_SETFOREGROUND | MB_ICONERROR
}

// The desktop window belongs to AutoDeepAI, not the Edge browser. It uses an
// app-only WebView2 data folder and never opens a browser at startup.
func runDesktop(url string, hooks desktopHooks) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hr, _, _ := coInitialize.Call(0, 2) // COINIT_APARTMENTTHREADED
	if int32(hr) < 0 {
		return fmt.Errorf("initialize Windows desktop: %w", syscall.Errno(uint32(hr)))
	}
	defer coUninitialize.Call()

	profile, err := desktopProfilePath()
	if err != nil {
		return fmt.Errorf("locate WebView2 data directory: %w", err)
	}
	if err := os.MkdirAll(profile, 0o700); err != nil {
		return fmt.Errorf("create WebView2 data directory: %w", err)
	}

	window := &desktopWindow{url: url, hooks: hooks}
	return window.run(profile)
}

func desktopProfilePath() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(base, appTitle, "WebView2"))
}

const (
	wmNull          = 0x0000
	wmDestroy       = 0x0002
	wmMove          = 0x0003
	wmSize          = 0x0005
	wmFocus         = 0x0007
	wmClose         = 0x0010
	wmContextMenu   = 0x007B
	wmTimer         = 0x0113
	wmLButtonUp     = 0x0202
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205
	wmApp           = 0x8000
	wmAppTray       = wmApp + 1
	wmAppSyncTray   = wmApp + 2

	swHide    = 0
	swShow    = 5
	swRestore = 9

	imageIcon      = 1
	lrDefaultColor = 0x0000
	smCxSmIcon     = 49
	smCySmIcon     = 50

	nimAdd    = 0x00000000
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	mfString    = 0x00000000
	mfChecked   = 0x00000008
	mfSeparator = 0x00000800

	tpmRightButton = 0x0002
	tpmNonotify    = 0x0080
	tpmReturnCmd   = 0x0100

	cmdTrayShow        = 1001
	cmdTrayHide        = 1002
	cmdTrayCloseToTray = 1003
	cmdTrayOpenBrowser = 1004
	cmdTrayQuit        = 1005

	trayIconID   = 1
	startupTimer = 1
	startTimeout = 20000 // milliseconds, driven by the Win32 message loop
)

// notifyIconData matches Win32 NOTIFYICONDATAW (976 bytes on 64-bit, 956 bytes on 32-bit).
type notifyIconData struct {
	cbSize           uint32
	hwnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         windows.GUID
	hBalloonIcon     uintptr
}

type desktopWindow struct {
	hwnd           uintptr
	url            string
	hooks          desktopHooks
	controller     *webViewController
	startupErr     error
	ready          bool
	trayIcon       uintptr
	trayIconOwned  bool
	trayAdded      bool
	hiddenToTray   bool
	quitting       bool
	taskbarCreated uintptr
	showExisting   uintptr
}

func (w *desktopWindow) run(profile string) error {
	var instance windows.Handle
	if err := windows.GetModuleHandleEx(2, nil, &instance); err != nil { // GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT
		return err
	}
	class := windows.StringToUTF16Ptr(desktopWindowClass)
	cursor, _, _ := loadCursor.Call(0, 32512)         // IDC_ARROW
	icon, _, _ := loadIcon.Call(uintptr(instance), 1) // application's icon resource
	if icon == 0 {
		icon, _, _ = loadIcon.Call(0, 32512) // IDI_APPLICATION
	}

	cx, _, _ := getSystemMetrics.Call(smCxSmIcon)
	cy, _, _ := getSystemMetrics.Call(smCySmIcon)
	smallIcon, _, _ := loadImage.Call(uintptr(instance), 1, imageIcon, cx, cy, lrDefaultColor)
	if smallIcon != 0 {
		w.trayIcon = smallIcon
		w.trayIconOwned = true
	} else {
		w.trayIcon = icon
	}
	defer func() {
		if w.trayIconOwned && w.trayIcon != 0 {
			destroyIcon.Call(w.trayIcon)
			w.trayIcon = 0
			w.trayIconOwned = false
		}
	}()

	wc := struct {
		size, style                   uint32
		proc                          uintptr
		classExtra, windowExtra       int32
		instance, icon, cursor, brush uintptr
		menuName, className           *uint16
		smallIcon                     uintptr
	}{instance: uintptr(instance), cursor: cursor, icon: icon, smallIcon: w.trayIcon, className: class}
	wc.size = uint32(unsafe.Sizeof(wc))
	wc.proc = desktopWndProc
	if atom, _, err := registerClass.Call(uintptr(unsafe.Pointer(&wc))); atom == 0 {
		return fmt.Errorf("register desktop window: %w", err)
	}
	defer unregisterClass.Call(uintptr(unsafe.Pointer(class)), uintptr(instance))

	w.taskbarCreated = registerWinMsg(taskbarCreatedEvent)
	w.showExisting = registerWinMsg(desktopShowMsgName)

	activeDesktop = w
	defer func() { activeDesktop = nil }()
	const defaultPosition = 0x80000000 // CW_USEDEFAULT
	hwnd, _, err := createWindow.Call(0, uintptr(unsafe.Pointer(class)),
		uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(appTitle))), 0x00cf0000, // WS_OVERLAPPEDWINDOW
		defaultPosition, defaultPosition, 1280, 820, 0, 0, uintptr(instance), 0)
	if hwnd == 0 {
		return fmt.Errorf("create desktop window: %w", err)
	}
	w.hwnd = hwnd
	activeDesktopHWND.Store(hwnd)
	defer func() {
		activeDesktopHWND.Store(0)
		w.removeTrayIcon()
		w.closeView()
		if w.hwnd != 0 {
			destroyWindow.Call(w.hwnd)
		}
	}()
	if timer, _, err := setTimer.Call(hwnd, startupTimer, startTimeout, 0); timer == 0 {
		return fmt.Errorf("start desktop initialization timer: %w", err)
	}
	if err := webviewloader.CreateCoreWebView2EnvironmentWithOptions(w,
		webviewloader.WithUserDataFolder(profile), webviewloader.WithAdditionalBrowserArguments("--disable-extensions")); err != nil {
		return fmt.Errorf("start WebView2 (Microsoft Edge WebView2 Runtime is required): %w", err)
	}

	var msg struct {
		hwnd    uintptr
		message uint32
		wParam  uintptr
		lParam  uintptr
		time    uint32
		pt      [2]int32
		private uint32
	}
	for {
		ret, _, err := getMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		switch int32(ret) {
		case -1:
			return fmt.Errorf("read desktop window message: %w", err)
		case 0:
			return w.startupErr
		}
		translateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		dispatchMessage.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

// Window and WebView2 callbacks share the one locked Windows UI thread.
var activeDesktop *desktopWindow
var desktopWndProc = windows.NewCallback(func(hwnd, msg, wp, lp uintptr) uintptr {
	if w := activeDesktop; w != nil && w.hwnd == hwnd {
		if w.taskbarCreated != 0 && msg == w.taskbarCreated {
			if w.trayAdded {
				w.trayAdded = false
				w.syncTray()
			}
			return 0
		}
		if w.showExisting != 0 && msg == w.showExisting {
			w.showFromTray()
			return 0
		}
		switch msg {
		case wmSize:
			if wp != 1 && w.controller != nil { // SIZE_MINIMIZED
				_ = w.resize()
			}
		case wmMove:
			if w.controller != nil {
				_ = w.controller.call(controllerNotifyPosition)
			}
		case wmFocus:
			if w.controller != nil {
				_ = w.controller.call(controllerMoveFocus, 0) // PROGRAMMATIC
			}
		case wmAppSyncTray:
			w.syncTray()
			return 0
		case wmAppTray:
			switch lp & 0xFFFF {
			case wmLButtonUp, wmLButtonDblClk:
				w.showFromTray()
			case wmRButtonUp, wmContextMenu:
				w.showTrayMenu()
			}
			return 0
		case wmClose:
			if !w.quitting {
				_, closeToTray := w.traySettings()
				if closeToTray && w.hideToTray() {
					return 0
				}
			}
			w.removeTrayIcon()
			w.closeView()
			destroyWindow.Call(hwnd)
			return 0
		case wmDestroy:
			w.removeTrayIcon()
			activeDesktopHWND.Store(0)
			w.hwnd = 0
			postQuitMessage.Call(0)
			return 0
		case wmTimer:
			if wp == startupTimer && !w.ready {
				w.fail(errors.New("WebView2 did not initialize in time"))
				return 0
			}
		}
	}
	ret, _, _ := defWindowProc.Call(hwnd, msg, wp, lp)
	return ret
})

func (w *desktopWindow) traySettings() (showInTray, closeToTray bool) {
	if w.hooks.traySettings != nil {
		return w.hooks.traySettings()
	}
	return false, false
}

func (w *desktopWindow) addTrayIcon() bool {
	if w.hwnd == 0 {
		return false
	}
	if w.trayAdded {
		return true
	}
	var nid notifyIconData
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hwnd = w.hwnd
	nid.uID = trayIconID
	nid.uFlags = nifMessage | nifIcon | nifTip
	nid.uCallbackMessage = wmAppTray
	nid.hIcon = w.trayIcon
	if tip, err := windows.UTF16FromString(appTitle); err == nil {
		copy(nid.szTip[:len(nid.szTip)-1], tip)
	}
	ret, _, _ := shellNotifyIcon.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	if ret != 0 {
		w.trayAdded = true
		return true
	}
	return false
}

func (w *desktopWindow) removeTrayIcon() {
	if !w.trayAdded || w.hwnd == 0 {
		w.trayAdded = false
		return
	}
	var nid notifyIconData
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hwnd = w.hwnd
	nid.uID = trayIconID
	shellNotifyIcon.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
	w.trayAdded = false
}

func (w *desktopWindow) syncTray() {
	if !w.ready || w.hwnd == 0 {
		return
	}
	showInTray, _ := w.traySettings()
	if showInTray || w.hiddenToTray {
		w.addTrayIcon()
	} else {
		w.removeTrayIcon()
	}
}

func (w *desktopWindow) hideToTray() bool {
	if !w.addTrayIcon() {
		return false
	}
	w.hiddenToTray = true
	if w.controller != nil {
		_ = w.controller.call(controllerPutVisible, 0)
	}
	showWindow.Call(w.hwnd, swHide)
	return true
}

func (w *desktopWindow) showFromTray() {
	if w.hwnd == 0 {
		return
	}
	w.hiddenToTray = false
	if w.controller != nil {
		_ = w.controller.call(controllerPutVisible, 1)
	}
	if iconic, _, _ := isIconic.Call(w.hwnd); iconic != 0 {
		showWindow.Call(w.hwnd, swRestore)
	} else {
		showWindow.Call(w.hwnd, swShow)
	}
	setForegroundWindow.Call(w.hwnd)
	if w.controller != nil {
		_ = w.resize()
	}
	w.syncTray()
}

func (w *desktopWindow) showTrayMenu() {
	menu, _, _ := createPopupMenu.Call()
	if menu == 0 {
		return
	}
	defer destroyMenu.Call(menu)

	_, closeToTray := w.traySettings()
	openLabel := "Show AutoDeepAI"
	if w.hiddenToTray {
		openLabel = "Open AutoDeepAI"
	}
	appendMenu.Call(menu, mfString, cmdTrayShow, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(openLabel))))
	setMenuDefaultItem.Call(menu, cmdTrayShow, 0)
	if !w.hiddenToTray {
		appendMenu.Call(menu, mfString, cmdTrayHide, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("Hide to tray"))))
	}
	appendMenu.Call(menu, mfSeparator, 0, 0)
	closeFlags := uintptr(mfString)
	if closeToTray {
		closeFlags |= mfChecked
	}
	appendMenu.Call(menu, closeFlags, cmdTrayCloseToTray, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("Close to tray"))))
	appendMenu.Call(menu, mfString, cmdTrayOpenBrowser, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("Open in browser"))))
	appendMenu.Call(menu, mfSeparator, 0, 0)
	appendMenu.Call(menu, mfString, cmdTrayQuit, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("Quit AutoDeepAI"))))

	var pt [2]int32
	getCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	setForegroundWindow.Call(w.hwnd)
	cmd, _, _ := trackPopupMenu.Call(menu, tpmRightButton|tpmNonotify|tpmReturnCmd, uintptr(pt[0]), uintptr(pt[1]), 0, w.hwnd, 0)
	postMessage.Call(w.hwnd, wmNull, 0, 0)

	switch cmd {
	case cmdTrayShow:
		w.showFromTray()
	case cmdTrayHide:
		w.hideToTray()
	case cmdTrayCloseToTray:
		if w.hooks.setCloseToTray != nil {
			if err := w.hooks.setCloseToTray(!closeToTray); err != nil {
				log.Printf("save close_to_tray setting: %v", err)
			}
		}
		w.syncTray()
	case cmdTrayOpenBrowser:
		if err := windows.ShellExecute(windows.Handle(w.hwnd), windows.StringToUTF16Ptr("open"), windows.StringToUTF16Ptr(w.url), nil, nil, 1); err != nil {
			log.Printf("open browser link: %v", err)
		}
	case cmdTrayQuit:
		w.quitting = true
		postMessage.Call(w.hwnd, wmClose, 0, 0)
	}
}

func (w *desktopWindow) resize() error {
	var bounds [4]int32 // RECT: left, top, right, bottom
	if ok, _, err := getClientRect.Call(w.hwnd, uintptr(unsafe.Pointer(&bounds))); ok == 0 {
		return err
	}
	// On 32-bit Windows stdcall, a 16-byte RECT by value is passed as 4 stack slots; on 64-bit it is passed by pointer.
	if unsafe.Sizeof(uintptr(0)) == 4 {
		return w.controller.call(controllerPutBounds,
			uintptr(uint32(bounds[0])), uintptr(uint32(bounds[1])),
			uintptr(uint32(bounds[2])), uintptr(uint32(bounds[3])))
	}
	return w.controller.call(controllerPutBounds, uintptr(unsafe.Pointer(&bounds)))
}

func (w *desktopWindow) closeView() {
	if ctl := w.controller; ctl != nil {
		w.controller = nil
		_ = ctl.call(controllerClose)
		ctl.invoke(comRelease)
	}
}

func (w *desktopWindow) fail(err error) {
	if w.startupErr == nil {
		w.startupErr = fmt.Errorf("could not open the AutoDeepAI desktop window: %w", err)
		postQuitMessage.Call(0)
	}
}

func (w *desktopWindow) EnvironmentCompleted(hr webviewloader.HRESULT, env *webviewloader.ICoreWebView2Environment) webviewloader.HRESULT {
	if w.hwnd == 0 || w.startupErr != nil {
		return 0
	}
	if hr < 0 || env == nil {
		w.fail(fmt.Errorf("create WebView2 environment (HRESULT 0x%08x)", uint32(hr)))
		return 0
	}
	cb := combridge.New[controllerComplete](w)
	defer cb.Close()
	if err := (*webViewCOM)(unsafe.Pointer(env)).call(environmentCreateController, w.hwnd, cb.Ref()); err != nil {
		w.fail(err)
	}
	return 0
}

func (w *desktopWindow) controllerCompleted(hr uintptr, ctl *webViewController) uintptr {
	if w.hwnd == 0 || w.startupErr != nil {
		return 0
	}
	if int32(hr) < 0 || ctl == nil {
		w.fail(fmt.Errorf("create WebView2 controller (HRESULT 0x%08x)", uint32(hr)))
		return 0
	}
	ctl.invoke(comAddRef)
	w.controller = ctl
	if err := w.configureView(); err != nil {
		w.fail(err)
		return 0
	}
	w.ready = true
	killTimer.Call(w.hwnd, startupTimer)
	showWindow.Call(w.hwnd, swShow)
	w.syncTray()
	return 0
}

func (w *desktopWindow) configureView() error {
	var view *webViewCOM
	if err := w.controller.call(controllerGetView, uintptr(unsafe.Pointer(&view))); err != nil {
		return err
	}
	defer view.invoke(comRelease)
	var settings *webViewCOM
	if err := view.call(viewGetSettings, uintptr(unsafe.Pointer(&settings))); err != nil {
		return err
	}
	defer settings.invoke(comRelease)
	for _, method := range []int{settingsPutHostObjects, settingsPutWebMessages, settingsPutDevTools} {
		if err := settings.call(method, 0); err != nil {
			return err
		}
	}
	nav := combridge.New[navigationStarting](w)
	defer nav.Close()
	if err := addViewHandler(view, viewAddNavigationStarting, nav.Ref()); err != nil {
		return err
	}
	popup := combridge.New[newWindowRequested](w)
	defer popup.Close()
	if err := addViewHandler(view, viewAddNewWindowRequested, popup.Ref()); err != nil {
		return err
	}
	if err := w.resize(); err != nil {
		return err
	}
	if err := w.controller.call(controllerPutVisible, 1); err != nil {
		return err
	}
	return view.call(viewNavigate, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(w.url))))
}

func addViewHandler(view *webViewCOM, method int, handler uintptr) error {
	var token int64 // EventRegistrationToken
	return view.call(method, handler, uintptr(unsafe.Pointer(&token)))
}

type controllerComplete interface {
	controllerCompleted(uintptr, *webViewController) uintptr
}

type navigationStarting interface {
	navigationStarted(*webViewCOM) uintptr
}

type newWindowRequested interface {
	newWindow(*webViewCOM) uintptr
}

func init() {
	combridge.RegisterVTable[combridge.IUnknown, controllerComplete]("{6C4819F3-C9B7-4260-8127-C9F5BDE7F68C}",
		func(this, hr uintptr, ctl *webViewController) uintptr {
			return combridge.Resolve[controllerComplete](this).controllerCompleted(hr, ctl)
		})
	combridge.RegisterVTable[combridge.IUnknown, navigationStarting]("{9ADBE429-F36D-432B-9DDC-F8881FBD76E3}",
		func(this, _ uintptr, args *webViewCOM) uintptr {
			return combridge.Resolve[navigationStarting](this).navigationStarted(args)
		})
	combridge.RegisterVTable[combridge.IUnknown, newWindowRequested]("{D4C185FE-C81C-4989-97AF-2D3FA7AB5651}",
		func(this, _ uintptr, args *webViewCOM) uintptr {
			return combridge.Resolve[newWindowRequested](this).newWindow(args)
		})
}

func eventURI(event *webViewCOM) string {
	var value *uint16
	if err := event.call(eventGetURI, uintptr(unsafe.Pointer(&value))); err != nil || value == nil {
		return ""
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(value))
	return windows.UTF16PtrToString(value)
}

func (w *desktopWindow) navigationStarted(args *webViewCOM) uintptr {
	if !desktopLocalURL(w.url, eventURI(args)) {
		return args.invoke(navigationPutCancel, 1)
	}
	return 0
}

func (w *desktopWindow) newWindow(args *webViewCOM) uintptr {
	hr := args.invoke(popupPutHandled, 1)
	if int32(hr) < 0 {
		return hr
	}
	raw := eventURI(args)
	if desktopExternalURL(w.url, raw) {
		if err := windows.ShellExecute(windows.Handle(w.hwnd), windows.StringToUTF16Ptr("open"), windows.StringToUTF16Ptr(raw), nil, nil, 1); err != nil {
			log.Printf("open browser link: %v", err)
		}
	}
	return 0
}
