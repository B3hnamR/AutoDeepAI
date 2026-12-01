//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

// Slots from the WebView2 Win32 IDL, including the three IUnknown entries.
// The loader handles discovery and COM callbacks. These calls avoid importing
// generated bindings that register unsupported Go callback signatures at init.
const (
	comAddRef  = 1
	comRelease = 2

	environmentCreateController = 3

	controllerPutVisible     = 4
	controllerPutBounds      = 6
	controllerMoveFocus      = 12
	controllerNotifyPosition = 23
	controllerClose          = 24
	controllerGetView        = 25

	viewGetSettings           = 3
	viewNavigate              = 5
	viewAddNavigationStarting = 7
	viewAddNewWindowRequested = 44

	settingsPutWebMessages = 6
	settingsPutDevTools    = 12
	settingsPutHostObjects = 16

	eventGetURI         = 3
	navigationPutCancel = 8
	popupPutHandled     = 6
)

type webViewCOM struct {
	vtable *uintptr
}

type webViewController = webViewCOM

//go:uintptrescapes
func (obj *webViewCOM) invoke(slot int, args ...uintptr) uintptr {
	method := *(*uintptr)(unsafe.Add(unsafe.Pointer(obj.vtable), uintptr(slot)*unsafe.Sizeof(uintptr(0))))
	ret, _, _ := syscall.SyscallN(method, append([]uintptr{uintptr(unsafe.Pointer(obj))}, args...)...)
	return ret
}

//go:uintptrescapes
func (obj *webViewCOM) call(slot int, args ...uintptr) error {
	if hr := obj.invoke(slot, args...); int32(hr) < 0 {
		return syscall.Errno(uint32(hr))
	}
	return nil
}
