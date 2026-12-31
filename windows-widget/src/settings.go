//go:build windows

package main

import (
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	ctrlUsername     = 2001
	ctrlSize         = 2004
	ctrlPollSec      = 2005
	ctrlAlwaysOnTop  = 2006
	ctrlHoverOnly    = 2007
	ctrlStartup      = 2008
	ctrlSave         = 2009
	ctrlCancel       = 2010
	ctrlSchedEnable  = 2012
	ctrlSchedStart   = 2013
	ctrlSchedEnd     = 2014
	ctrlSchedDayBase = 2020 // 2020..2026 (Sun..Sat)
)

type SettingsDialog struct {
	hInstance  uintptr
	hIcon      uintptr
	owner      uintptr
	hwnd       uintptr
	font       uintptr
	onSave     func(Config)
	registered bool

	edUser      uintptr
	edSize      uintptr
	edPoll      uintptr
	cbTop       uintptr
	cbHover     uintptr
	cbStartup   uintptr
	cbSched     uintptr
	cbDays      [7]uintptr
	edSchedFrom uintptr
	edSchedTo   uintptr
}

var activeSettings *SettingsDialog

func NewSettingsDialog(hInstance, hIcon, owner uintptr, onSave func(Config)) *SettingsDialog {
	return &SettingsDialog{
		hInstance: hInstance,
		hIcon:     hIcon,
		owner:     owner,
		onSave:    onSave,
	}
}

func (s *SettingsDialog) IsOpen() bool {
	if s == nil || s.hwnd == 0 {
		return false
	}
	ok, _, _ := procIsWindow.Call(s.hwnd)
	return ok != 0
}

func (s *SettingsDialog) Show(cfg Config) {
	if s.hwnd != 0 {
		ok, _, _ := procIsWindow.Call(s.hwnd)
		if ok != 0 {
			procShowWindow.Call(s.hwnd, SW_SHOW)
			procSetForegroundWindow.Call(s.hwnd)
			return
		}
		s.hwnd = 0
	}

	activeSettings = s
	className := utf16Ptr("ListeningBoxWidgetSettingsClass")

	if !s.registered {
		hCursor, _, _ := procLoadCursorW.Call(0, IDC_ARROW)
		wc := WNDCLASSEXW{
			CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
			Style:         CS_HREDRAW | CS_VREDRAW,
			LpfnWndProc:   syscall.NewCallback(settingsWndProc),
			HInstance:     s.hInstance,
			HIcon:         s.hIcon,
			HCursor:       hCursor,
			HbrBackground: uintptr(COLOR_BTNFACE + 1),
			LpszClassName: className,
			HIconSm:       s.hIcon,
		}
		procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
		s.registered = true
	}

	dpi := getWindowDPI(s.owner)
	sc := func(v int) uintptr {
		return uintptr(v * dpi / 96)
	}

	winW := int(sc(430))
	winH := int(sc(450))

	var wa RECT
	procSystemParametersInfoW.Call(SPI_GETWORKAREA, 0, uintptr(unsafe.Pointer(&wa)), 0)
	posX := int(wa.Left) + (int(wa.Right-wa.Left)-winW)/2
	posY := int(wa.Top) + (int(wa.Bottom-wa.Top)-winH)/2

	hwnd, _, _ := procCreateWindowExW.Call(
		WS_EX_TOPMOST,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16Ptr("ListeningBox Widget — Settings"))),
		WS_OVERLAPPED|WS_CAPTION|WS_SYSMENU,
		uintptr(posX),
		uintptr(posY),
		uintptr(winW),
		uintptr(winH),
		s.owner,
		0,
		s.hInstance,
		0,
	)
	if hwnd == 0 {
		return
	}
	s.hwnd = hwnd

	if s.font != 0 {
		procDeleteObject.Call(s.font)
	}
	s.font = createFont("Segoe UI", int32(sc(15)), FW_NORMAL)

	addCtrl := func(exStyle uintptr, class, text string, style uintptr, x, y, w, h int, id uintptr) uintptr {
		c, _, _ := procCreateWindowExW.Call(
			exStyle,
			uintptr(unsafe.Pointer(utf16Ptr(class))),
			uintptr(unsafe.Pointer(utf16Ptr(text))),
			WS_CHILD|WS_VISIBLE|style,
			sc(x), sc(y), sc(w), sc(h),
			hwnd,
			id,
			s.hInstance,
			0,
		)
		if c != 0 && s.font != 0 {
			procSendMessageW.Call(c, WM_SETFONT, s.font, 1)
		}
		return c
	}

	// ListenBrainz Username (keyless!)
	addCtrl(0, "STATIC", "ListenBrainz Username:", 0, 18, 14, 240, 20, 0)
	s.edUser = addCtrl(WS_EX_CLIENTEDGE, "EDIT", cfg.Username, WS_TABSTOP|ES_AUTOHSCROLL, 18, 36, 376, 26, ctrlUsername)

	// Size & Poll Interval side by side
	addCtrl(0, "STATIC", "Square Size (120–500 px):", 0, 18, 74, 175, 20, 0)
	s.edSize = addCtrl(WS_EX_CLIENTEDGE, "EDIT", strconv.Itoa(cfg.Size), WS_TABSTOP|ES_AUTOHSCROLL, 18, 96, 170, 26, ctrlSize)

	addCtrl(0, "STATIC", "Refresh Interval (sec):", 0, 214, 74, 175, 20, 0)
	s.edPoll = addCtrl(WS_EX_CLIENTEDGE, "EDIT", strconv.Itoa(cfg.PollIntervalSec), WS_TABSTOP|ES_AUTOHSCROLL, 214, 96, 180, 26, ctrlPollSec)

	// General checkboxes
	s.cbTop = addCtrl(0, "BUTTON", "Always on top", WS_TABSTOP|BS_AUTOCHECKBOX, 18, 134, 376, 22, ctrlAlwaysOnTop)
	s.cbHover = addCtrl(0, "BUTTON", "Show track text only when hovering", WS_TABSTOP|BS_AUTOCHECKBOX, 18, 158, 376, 22, ctrlHoverOnly)
	s.cbStartup = addCtrl(0, "BUTTON", "Start automatically with Windows (no admin)", WS_TABSTOP|BS_AUTOCHECKBOX, 18, 182, 376, 22, ctrlStartup)

	// Active Schedule / Quiet Hours section
	tzName, _ := time.Now().Zone()
	if tzName == "" {
		tzName = "Local"
	}
	s.cbSched = addCtrl(0, "BUTTON", fmt.Sprintf("Only ping ListenBrainz during active schedule (%s):", tzName), WS_TABSTOP|BS_AUTOCHECKBOX, 18, 216, 376, 22, ctrlSchedEnable)

	addCtrl(0, "STATIC", "Active Days (unchecked days are blacked out):", 0, 18, 244, 376, 18, 0)
	dayLabels := [7]string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
	for i, lbl := range dayLabels {
		s.cbDays[i] = addCtrl(0, "BUTTON", lbl, WS_TABSTOP|BS_AUTOCHECKBOX, 18+i*54, 266, 52, 22, uintptr(ctrlSchedDayBase+i))
	}

	addCtrl(0, "STATIC", "Active Start (e.g. 9:00 AM):", 0, 18, 298, 175, 20, 0)
	s.edSchedFrom = addCtrl(WS_EX_CLIENTEDGE, "EDIT", cfg.ActiveStart, WS_TABSTOP|ES_AUTOHSCROLL, 18, 320, 170, 26, ctrlSchedStart)

	addCtrl(0, "STATIC", "Active End (e.g. 5:00 PM):", 0, 214, 298, 175, 20, 0)
	s.edSchedTo = addCtrl(WS_EX_CLIENTEDGE, "EDIT", cfg.ActiveEnd, WS_TABSTOP|ES_AUTOHSCROLL, 214, 320, 180, 26, ctrlSchedEnd)

	setChecked := func(h uintptr, v bool) {
		state := uintptr(BST_UNCHECKED)
		if v {
			state = BST_CHECKED
		}
		procSendMessageW.Call(h, BM_SETCHECK, state, 0)
	}
	setChecked(s.cbTop, cfg.AlwaysOnTop)
	setChecked(s.cbHover, cfg.ShowTextOnlyHover)
	setChecked(s.cbStartup, isRunAtStartupEnabled())
	setChecked(s.cbSched, cfg.ScheduleEnabled)
	for i := 0; i < 7; i++ {
		setChecked(s.cbDays[i], cfg.ActiveDays[i])
	}

	// Save / Cancel buttons
	addCtrl(0, "BUTTON", "Save", WS_TABSTOP|BS_DEFPUSHBUTTON, 208, 366, 88, 30, ctrlSave)
	addCtrl(0, "BUTTON", "Cancel", WS_TABSTOP|BS_PUSHBUTTON, 306, 366, 88, 30, ctrlCancel)

	procShowWindow.Call(hwnd, SW_SHOW)
	procUpdateWindow.Call(hwnd)
	procSetForegroundWindow.Call(hwnd)
	procSetFocus.Call(s.edUser)
}

func (s *SettingsDialog) saveAndClose() {
	user := strings.TrimSpace(getWindowText(s.edUser))

	size, err := strconv.Atoi(strings.TrimSpace(getWindowText(s.edSize)))
	if err != nil {
		size = 240
	}
	poll, err := strconv.Atoi(strings.TrimSpace(getWindowText(s.edPoll)))
	if err != nil {
		poll = 5
	}

	isChecked := func(h uintptr) bool {
		r, _, _ := procSendMessageW.Call(h, BM_GETCHECK, 0, 0)
		return r == BST_CHECKED
	}

	var days [7]bool
	for i := 0; i < 7; i++ {
		days[i] = isChecked(s.cbDays[i])
	}

	cfg := Config{
		Username:          user,
		Size:              size,
		PollIntervalSec:   poll,
		AlwaysOnTop:       isChecked(s.cbTop),
		ShowTextOnlyHover: isChecked(s.cbHover),
		StartWithWindows:  isChecked(s.cbStartup),
		ScheduleEnabled:   isChecked(s.cbSched),
		ActiveDays:        days,
		ActiveStart:       strings.TrimSpace(getWindowText(s.edSchedFrom)),
		ActiveEnd:         strings.TrimSpace(getWindowText(s.edSchedTo)),
	}
	cfg.Sanitize()

	if s.onSave != nil {
		s.onSave(cfg)
	}
	procDestroyWindow.Call(s.hwnd)
}

func settingsWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	s := activeSettings
	switch msg {
	case WM_COMMAND:
		if s != nil {
			switch int(wParam & 0xFFFF) {
			case ctrlSave:
				s.saveAndClose()
				return 0
			case ctrlCancel:
				procDestroyWindow.Call(hwnd)
				return 0
			}
		}
	case WM_CLOSE:
		procDestroyWindow.Call(hwnd)
		return 0
	case WM_DESTROY:
		if s != nil {
			if s.font != 0 {
				procDeleteObject.Call(s.font)
				s.font = 0
			}
			s.hwnd = 0
		}
		return 0
	}

	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}
