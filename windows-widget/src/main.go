//go:build windows

package main

import (
	"runtime"
	"unsafe"
)

func main() {
	// Win32 message loops and WebView2 COM must stay pinned to a single STA OS thread.
	runtime.LockOSThread()
	procCoInitializeEx.Call(0, 2) // COINIT_APARTMENTTHREADED

	// Prevent duplicate instances from stacking on top of each other.
	mutexName := utf16Ptr("Local\\LastFmDesktopWidgetMutex")
	procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(mutexName)))
	lastErr, _, _ := procGetLastError.Call()
	if lastErr == ERROR_ALREADY_EXISTS {
		return
	}

	enablePerMonitorDPI()

	hInstance, _, _ := procGetModuleHandleW.Call(0)
	cfg := LoadConfig()

	app := NewWidgetApp(hInstance, cfg)
	_ = app.Run()
}
