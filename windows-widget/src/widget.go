//go:build windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2/pkg/edge"
)

const (
	wmTrayIcon     = WM_APP + 1
	wmTrackUpdated = WM_APP + 2
	wmStartDrag    = WM_APP + 3
	wmShowMenu     = WM_APP + 4
	timerAnimID    = 1

	cmdToggleShow   = 1001
	cmdAlwaysOnTop  = 1002
	cmdHoverOnly    = 1003
	cmdRefreshNow   = 1004
	cmdOpenLastFM   = 1005
	cmdSettings     = 1006
	cmdStartup      = 1007
	cmdQuit         = 1008
	cmdLockPosition = 1009
	cmdAnimatedArt  = 1010
	cmdSizeBase     = 1100
	cmdOpacityBase  = 1200
)

var (
	sizePresets    = []int{160, 200, 240, 300, 380}
	opacityPresets = []struct {
		label string
		val   int
	}{
		{"100%", 255},
		{"90%", 230},
		{"80%", 204},
		{"70%", 178},
	}
)

type WidgetApp struct {
	hInstance   uintptr
	hwnd        uintptr
	hIcon       uintptr
	cfg         Config
	client      *ListenBrainzClient
	appleClient *AppleMusicClient
	customArt   *CustomArtClient
	settings    *SettingsDialog

	webServer *LocalWebServer
	webview   *edge.Chromium
	webReady  bool

	mu              sync.RWMutex
	track           TrackInfo
	art             image.Image
	motionURL       string
	appleArtURL     string
	appleLookupKey  string
	lastErr         string
	consecutiveErrs int
	nonLiveStreak   int
	hasTrack        bool
	inQuietHours    bool

	hovering           bool
	trackingLeave      bool
	pulsePhase         float64
	marqueeOffset      float64
	marqueePause       int
	needsMarquee       bool
	topmostTicks       int
	reassertingTopmost bool

	// Reusable offscreen DIB for flicker-free GDI fallback painting
	memDC   uintptr
	dibBmp  uintptr
	dibBits []byte
	dibW    int
	dibH    int

	refreshCh chan struct{}
	stopCh    chan struct{}
}

var globalApp *WidgetApp

func NewWidgetApp(hInstance uintptr, cfg Config) *WidgetApp {
	return &WidgetApp{
		hInstance:   hInstance,
		cfg:         cfg,
		client:      NewListenBrainzClient(),
		appleClient: NewAppleMusicClient(),
		customArt:   NewCustomArtClient(),
		refreshCh:   make(chan struct{}, 1),
		stopCh:      make(chan struct{}),
	}
}

func (a *WidgetApp) Run() error {
	globalApp = a
	a.hIcon = createAppIcon(32)
	if a.hIcon != 0 {
		defer procDestroyIcon.Call(a.hIcon)
	}

	className := utf16Ptr("LastFmDesktopWidgetClass")
	hCursor, _, _ := procLoadCursorW.Call(0, IDC_ARROW)

	wc := WNDCLASSEXW{
		CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
		Style:         CS_HREDRAW | CS_VREDRAW | CS_DBLCLKS,
		LpfnWndProc:   syscall.NewCallback(widgetWndProc),
		HInstance:     a.hInstance,
		HIcon:         a.hIcon,
		HCursor:       hCursor,
		LpszClassName: className,
		HIconSm:       a.hIcon,
	}
	r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	if r == 0 {
		return fmt.Errorf("RegisterClassExW failed: %w", err)
	}

	// Default position: bottom-right of primary work area with 24px margin
	x, y := a.cfg.PosX, a.cfg.PosY
	size := a.cfg.Size
	if !a.cfg.HasPosition {
		var wa RECT
		procSystemParametersInfoW.Call(SPI_GETWORKAREA, 0, uintptr(unsafe.Pointer(&wa)), 0)
		x = int(wa.Right) - size - 24
		y = int(wa.Bottom) - size - 24
		if x < 0 {
			x = 24
		}
		if y < 0 {
			y = 24
		}
	}

	exStyle := uintptr(WS_EX_TOOLWINDOW | WS_EX_LAYERED)
	if a.cfg.AlwaysOnTop {
		exStyle |= WS_EX_TOPMOST
	}

	hwnd, _, err := procCreateWindowExW.Call(
		exStyle,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16Ptr("ListeningBox Widget"))),
		WS_POPUP|WS_VISIBLE,
		uintptr(x),
		uintptr(y),
		uintptr(size),
		uintptr(size),
		0,
		0,
		a.hInstance,
		0,
	)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowExW failed: %w", err)
	}
	a.hwnd = hwnd

	applyRoundedCorners(hwnd)
	a.applyOpacity()
	a.addTrayIcon()

	// Start local loopback server and embed Windows 11 WebView2 inside our frameless HWND.
	if srv, srvErr := StartLocalWebServer(); srvErr == nil {
		a.webServer = srv
		a.initWebView()
	}

	procShowWindow.Call(hwnd, SW_SHOW)
	procUpdateWindow.Call(hwnd)

	// Start animation & topmost watchdog timer (20 FPS)
	procSetTimer.Call(hwnd, timerAnimID, 50, 0)

	// Start background Last.fm poller
	go a.pollLoop()

	// Prompt settings automatically on first launch if unconfigured
	if !a.cfg.IsConfigured() {
		a.openSettings()
	}

	var msg MSG
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	close(a.stopCh)
	if a.webServer != nil {
		a.webServer.Close()
	}
	a.removeTrayIcon()
	a.freeOffscreen()
	return nil
}

func debugLog(format string, args ...any) {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		return
	}
	p := filepath.Join(dir, "LastFmWidget", "debug.log")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

func (a *WidgetApp) initWebView() {
	if a.webServer == nil {
		return
	}
	w := edge.NewChromium()
	cfgDir, err := os.UserConfigDir()
	if err != nil || cfgDir == "" {
		cfgDir = "."
	}
	w.DataPath = filepath.Join(cfgDir, "LastFmWidget", "WebView2")
	w.MessageCallback = a.handleWebMessage

	if !w.Embed(a.hwnd) {
		debugLog("webview2 Embed() returned false — using GDI fallback")
		return
	}
	debugLog("webview2 embedded ok, url=%s", a.webServer.BaseURL())
	if settings, err := w.GetSettings(); err == nil && settings != nil {
		_ = settings.PutAreDefaultContextMenusEnabled(false)
		_ = settings.PutAreDevToolsEnabled(false)
		_ = settings.PutIsStatusBarEnabled(false)
		_ = settings.PutIsZoomControlEnabled(false)
		_ = settings.PutAreDefaultScriptDialogsEnabled(false)
	}
	w.Resize()
	a.webview = w
	w.Navigate(a.webServer.BaseURL() + "/")
}

func (a *WidgetApp) handleWebMessage(msg string) {
	if strings.HasPrefix(msg, "log:") {
		debugLog("js: %s", strings.TrimPrefix(msg, "log:"))
		return
	}
	switch msg {
	case "ready":
		a.webReady = true
		a.pushWebState()
	case "drag":
		if !a.cfg.Locked {
			procPostMessageW.Call(a.hwnd, wmStartDrag, 0, 0)
		}
	case "menu":
		procPostMessageW.Call(a.hwnd, wmShowMenu, 0, 0)
	case "toggleLock":
		a.toggleLock()
	case "open":
		if !a.cfg.IsConfigured() {
			a.openSettings()
		} else {
			a.openCurrentTrackURL()
		}
	case "wheel:up":
		if !a.cfg.Locked {
			a.resizeSquare(a.cfg.Size + 20)
		}
	case "wheel:down":
		if !a.cfg.Locked {
			a.resizeSquare(a.cfg.Size - 20)
		}
	}
}

type webUIState struct {
	Title        string `json:"title"`
	Artist       string `json:"artist"`
	ImageURL     string `json:"imageURL"`
	MotionURL    string `json:"motionURL"`
	HasTrack     bool   `json:"hasTrack"`
	IsLive       bool   `json:"isLive"`
	Locked       bool   `json:"locked"`
	HoverOnly    bool   `json:"hoverOnly"`
	ForceOverlay bool   `json:"forceOverlay"`
}

func (a *WidgetApp) pushWebState() {
	if a.webview == nil || !a.webReady || a.webServer == nil {
		return
	}

	a.mu.RLock()
	track := a.track
	lastErr := a.lastErr
	consecutiveErrs := a.consecutiveErrs
	hasTrack := a.hasTrack
	quiet := a.inQuietHours
	configured := a.cfg.IsConfigured()
	hoverOnly := a.cfg.ShowTextOnlyHover
	locked := a.cfg.Locked
	disableAnim := a.cfg.DisableAnimatedArt
	motionURL := a.motionURL
	appleArtURL := a.appleArtURL
	user := a.cfg.Username
	a.mu.RUnlock()

	offline := hasTrack && consecutiveErrs >= 3
	isLive := hasTrack && track.NowPlaying && !offline && !quiet

	var titleText, subText string
	var imgSrc, motionProxy string
	if !configured {
		titleText = "ListeningBox Widget"
		subText = "Double-click to set up"
	} else if quiet {
		titleText = "Quiet Hours"
		subText = "Paused · outside schedule"
		hasTrack = false
	} else if lastErr != "" && !hasTrack {
		titleText = "Connection Error"
		subText = lastErr
	} else if hasTrack {
		titleText = track.Title
		subText = track.Artist
		if offline {
			subText = track.Artist + " · (offline)"
		}
		// Primary static fallback: 600x600 iTunes pull; secondary safety net: Cover Art Archive 500px
		imgSrc = appleArtURL
		if imgSrc == "" {
			imgSrc = caaCoverURL(track.ReleaseMBID)
		}
		if !disableAnim && motionURL != "" {
			motionProxy = a.webServer.ProxyURL(motionURL)
		}
	} else {
		titleText = "Loading…"
		subText = user
	}

	st := webUIState{
		Title:        titleText,
		Artist:       subText,
		ImageURL:     a.webServer.ProxyURL(imgSrc),
		MotionURL:    motionProxy,
		HasTrack:     hasTrack,
		IsLive:       isLive,
		Locked:       locked,
		HoverOnly:    hoverOnly,
		ForceOverlay: !configured || quiet || (!hasTrack && lastErr != ""),
	}

	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	a.webview.Eval("window.updateWidgetState(" + string(b) + ");")
}

func (a *WidgetApp) pollLoop() {
	for {
		a.mu.RLock()
		cfgSnap := a.cfg
		a.mu.RUnlock()

		var waitDur time.Duration
		if cfgSnap.IsQuietAt(time.Now()) {
			a.mu.Lock()
			needsUpdate := !a.inQuietHours || a.hasTrack || a.motionURL != "" || a.lastErr != ""
			a.inQuietHours = true
			a.track = TrackInfo{}
			a.art = nil
			a.motionURL = ""
			a.appleArtURL = ""
			a.appleLookupKey = ""
			a.hasTrack = false
			a.lastErr = ""
			a.consecutiveErrs = 0
			a.nonLiveStreak = 0
			a.mu.Unlock()

			if needsUpdate {
				procPostMessageW.Call(a.hwnd, wmTrackUpdated, 0, 0)
			}
			waitDur = 30 * time.Second
		} else {
			a.mu.Lock()
			a.inQuietHours = false
			a.mu.Unlock()

			a.fetchOnce()

			sec := cfgSnap.PollIntervalSec
			if sec < 3 {
				sec = 3
			}
			waitDur = time.Duration(sec) * time.Second
		}

		timer := time.NewTimer(waitDur)
		select {
		case <-a.stopCh:
			timer.Stop()
			return
		case <-a.refreshCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (a *WidgetApp) fetchOnce() {
	a.mu.RLock()
	user := a.cfg.Username
	a.mu.RUnlock()

	if strings.TrimSpace(user) == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	track, err := a.client.FetchLatestTrack(ctx, user)
	if err != nil {
		a.mu.Lock()
		a.lastErr = err.Error()
		a.consecutiveErrs++
		a.mu.Unlock()
		procPostMessageW.Call(a.hwnd, wmTrackUpdated, 0, 0)
		return
	}

	lookupKey := normalizeKey(track.Artist) + "|" + normalizeKey(track.Title)
	needAppleLookup := false

	a.mu.Lock()
	a.lastErr = ""
	a.consecutiveErrs = 0

	// If we are currently displaying a live track and a poll briefly returns a
	// non-live track (e.g. brief gap between songs), hold until confirmed.
	if a.hasTrack && a.track.NowPlaying && !track.NowPlaying {
		a.nonLiveStreak++
		sameSong := a.track.Title == track.Title && a.track.Artist == track.Artist
		if !sameSong && a.nonLiveStreak < 3 {
			a.mu.Unlock()
			return
		}
		if sameSong && a.nonLiveStreak < 2 {
			a.mu.Unlock()
			return
		}
	} else {
		a.nonLiveStreak = 0
	}

	changed := a.track.Title != track.Title || a.track.Artist != track.Artist
	sameAlbum := a.hasTrack &&
		normalizeKey(a.track.Artist) != "" &&
		normalizeKey(a.track.Artist) == normalizeKey(track.Artist) &&
		normalizeKey(a.track.Album) != "" &&
		normalizeKey(a.track.Album) == normalizeKey(track.Album)
	a.track = track
	a.hasTrack = true
	if changed {
		a.marqueeOffset = 0
		a.marqueePause = 40
		if !sameAlbum {
			a.motionURL = ""
			a.appleArtURL = ""
			a.art = nil
		}
	}
	if lookupKey != "|" && lookupKey != a.appleLookupKey {
		a.appleLookupKey = lookupKey
		needAppleLookup = true
	}
	a.mu.Unlock()

	procPostMessageW.Call(a.hwnd, wmTrackUpdated, 0, 0)

	if needAppleLookup {
		go a.lookupAppleMotion(track.Artist, track.Title, track.Album, track.ReleaseMBID, lookupKey)
	}
}

func (a *WidgetApp) lookupAppleMotion(artist, title, album, releaseMBID, lookupKey string) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	var res AppleMusicResult
	if customURL := a.customArt.Lookup(ctx, artist, album); customURL != "" {
		res = AppleMusicResult{ArtworkURL: customURL}
		debugLog("custom art override %q - %q (%q) -> %s", artist, title, album, customURL)
	} else {
		res = a.appleClient.Lookup(ctx, artist, title, album)
		debugLog("apple lookup %q - %q -> album=%s art=%s motion=%s", artist, title, res.AlbumURL, res.ArtworkURL, res.MotionURL)
	}

	// GDI fallback image decode if WebView2 isn't active
	var gdiImg image.Image
	if a.webview == nil {
		artURL := res.ArtworkURL
		if artURL == "" {
			artURL = caaCoverURL(releaseMBID)
		}
		if artURL != "" {
			if fetched, err := a.client.FetchImage(ctx, artURL); err == nil {
				gdiImg = fetched
			}
		}
	}

	a.mu.Lock()
	currentKey := normalizeKey(a.track.Artist) + "|" + normalizeKey(a.track.Title)
	if currentKey == lookupKey {
		a.motionURL = res.MotionURL
		a.appleArtURL = res.ArtworkURL
		if gdiImg != nil {
			a.art = gdiImg
		}
	}
	a.mu.Unlock()

	if currentKey == lookupKey && (res.MotionURL != "" || res.ArtworkURL != "" || gdiImg != nil) {
		procPostMessageW.Call(a.hwnd, wmTrackUpdated, 0, 0)
	}
}

func (a *WidgetApp) triggerRefresh() {
	select {
	case a.refreshCh <- struct{}{}:
	default:
	}
}

func (a *WidgetApp) applyOpacity() {
	procSetLayeredWindowAttributes.Call(a.hwnd, 0, uintptr(a.cfg.Opacity), LWA_ALPHA)
}

func (a *WidgetApp) applyTopmost() {
	insertAfter := HWND_NOTOPMOST
	if a.cfg.AlwaysOnTop {
		insertAfter = HWND_TOPMOST
	}
	procSetWindowPos.Call(a.hwnd, insertAfter, 0, 0, 0, 0, SWP_NOMOVE|SWP_NOSIZE|SWP_NOACTIVATE)
}

func (a *WidgetApp) resizeSquare(newSize int) {
	if newSize < 120 {
		newSize = 120
	}
	if newSize > 500 {
		newSize = 500
	}
	if newSize == a.cfg.Size {
		return
	}
	a.cfg.Size = newSize
	procSetWindowPos.Call(a.hwnd, 0, 0, 0, uintptr(newSize), uintptr(newSize), SWP_NOMOVE|SWP_NOZORDER|SWP_NOACTIVATE)
	if a.webview != nil {
		a.webview.Resize()
	}
	_ = SaveConfig(a.cfg)
	procInvalidateRect.Call(a.hwnd, 0, 0)
}

func (a *WidgetApp) saveCurrentPosition() {
	var rc RECT
	procGetWindowRect.Call(a.hwnd, uintptr(unsafe.Pointer(&rc)))
	a.cfg.PosX = int(rc.Left)
	a.cfg.PosY = int(rc.Top)
	a.cfg.HasPosition = true
	_ = SaveConfig(a.cfg)
}

func (a *WidgetApp) addTrayIcon() {
	var nid NOTIFYICONDATAW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = a.hwnd
	nid.UID = 1
	nid.UFlags = NIF_MESSAGE | NIF_ICON | NIF_TIP
	nid.UCallbackMessage = wmTrayIcon
	nid.HIcon = a.hIcon
	u16, _ := syscall.UTF16FromString("ListeningBox Widget")
	copy(nid.SzTip[:], u16)
	procShellNotifyIconW.Call(NIM_ADD, uintptr(unsafe.Pointer(&nid)))
}

func (a *WidgetApp) updateTrayTooltip(tip string) {
	var nid NOTIFYICONDATAW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = a.hwnd
	nid.UID = 1
	nid.UFlags = NIF_TIP
	if len(tip) > 120 {
		tip = tip[:120]
	}
	u16, _ := syscall.UTF16FromString(tip)
	copy(nid.SzTip[:], u16)
	procShellNotifyIconW.Call(NIM_MODIFY, uintptr(unsafe.Pointer(&nid)))
}

func (a *WidgetApp) removeTrayIcon() {
	var nid NOTIFYICONDATAW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = a.hwnd
	nid.UID = 1
	procShellNotifyIconW.Call(NIM_DELETE, uintptr(unsafe.Pointer(&nid)))
}

func (a *WidgetApp) showContextMenu() {
	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenu)

	vis, _, _ := procIsWindowVisible.Call(a.hwnd)
	toggleLabel := "Hide Widget"
	if vis == 0 {
		toggleLabel = "Show Widget"
	}
	appendMenuString(hMenu, MF_STRING, cmdToggleShow, toggleLabel)
	appendMenuString(hMenu, MF_SEPARATOR, 0, "")

	topFlags := uintptr(MF_STRING)
	if a.cfg.AlwaysOnTop {
		topFlags |= MF_CHECKED
	}
	appendMenuString(hMenu, topFlags, cmdAlwaysOnTop, "Always on Top")

	lockFlags := uintptr(MF_STRING)
	if a.cfg.Locked {
		lockFlags |= MF_CHECKED
	}
	appendMenuString(hMenu, lockFlags, cmdLockPosition, "Lock Position (Pin)")

	hoverFlags := uintptr(MF_STRING)
	if a.cfg.ShowTextOnlyHover {
		hoverFlags |= MF_CHECKED
	}
	appendMenuString(hMenu, hoverFlags, cmdHoverOnly, "Show Track Text Only on Hover")

	animFlags := uintptr(MF_STRING)
	if !a.cfg.DisableAnimatedArt {
		animFlags |= MF_CHECKED
	}
	appendMenuString(hMenu, animFlags, cmdAnimatedArt, "Animated Album Art (Apple Music)")

	// Size submenu
	hSizeMenu, _, _ := procCreatePopupMenu.Call()
	for i, s := range sizePresets {
		flags := uintptr(MF_STRING)
		if a.cfg.Size == s {
			flags |= MF_CHECKED
		}
		appendMenuString(hSizeMenu, flags, uintptr(cmdSizeBase+i), fmt.Sprintf("%d × %d px", s, s))
	}
	appendMenuString(hMenu, MF_POPUP, hSizeMenu, "Size")

	// Opacity submenu
	hOpMenu, _, _ := procCreatePopupMenu.Call()
	for i, op := range opacityPresets {
		flags := uintptr(MF_STRING)
		if a.cfg.Opacity == op.val {
			flags |= MF_CHECKED
		}
		appendMenuString(hOpMenu, flags, uintptr(cmdOpacityBase+i), op.label)
	}
	appendMenuString(hMenu, MF_POPUP, hOpMenu, "Opacity")

	appendMenuString(hMenu, MF_SEPARATOR, 0, "")
	appendMenuString(hMenu, MF_STRING, cmdRefreshNow, "Refresh Now")

	a.mu.RLock()
	hasURL := a.track.URL != ""
	a.mu.RUnlock()
	openFlags := uintptr(MF_STRING)
	if !hasURL && a.cfg.Username == "" {
		openFlags |= MF_GRAYED
	}
	appendMenuString(hMenu, openFlags, cmdOpenLastFM, "Open on ListenBrainz")

	appendMenuString(hMenu, MF_SEPARATOR, 0, "")
	appendMenuString(hMenu, MF_STRING, cmdSettings, "Settings…")

	startupFlags := uintptr(MF_STRING)
	if isRunAtStartupEnabled() {
		startupFlags |= MF_CHECKED
	}
	appendMenuString(hMenu, startupFlags, cmdStartup, "Start with Windows")

	appendMenuString(hMenu, MF_SEPARATOR, 0, "")
	appendMenuString(hMenu, MF_STRING, cmdQuit, "Quit")

	var pt POINT
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(a.hwnd)
	procTrackPopupMenu.Call(hMenu, TPM_LEFTALIGN|TPM_BOTTOMALIGN|TPM_RIGHTBUTTON, uintptr(pt.X), uintptr(pt.Y), 0, a.hwnd, 0)
}

func appendMenuString(hMenu, flags, id uintptr, label string) {
	if flags == MF_SEPARATOR {
		procAppendMenuW.Call(hMenu, MF_SEPARATOR, 0, 0)
		return
	}
	procAppendMenuW.Call(hMenu, flags, id, uintptr(unsafe.Pointer(utf16Ptr(label))))
}

func (a *WidgetApp) toggleLock() {
	a.cfg.Locked = !a.cfg.Locked
	a.cfg.AlwaysOnTop = a.cfg.Locked
	a.applyTopmost()
	a.saveCurrentPosition()
	a.pushWebState()
	procInvalidateRect.Call(a.hwnd, 0, 0)
}

func (a *WidgetApp) handleCommand(id int) {
	switch {
	case id == cmdToggleShow:
		vis, _, _ := procIsWindowVisible.Call(a.hwnd)
		if vis != 0 {
			procShowWindow.Call(a.hwnd, SW_HIDE)
		} else {
			procShowWindow.Call(a.hwnd, SW_SHOW)
			a.applyTopmost()
		}
	case id == cmdAlwaysOnTop:
		a.cfg.AlwaysOnTop = !a.cfg.AlwaysOnTop
		a.applyTopmost()
		_ = SaveConfig(a.cfg)
	case id == cmdLockPosition:
		a.toggleLock()
	case id == cmdHoverOnly:
		a.cfg.ShowTextOnlyHover = !a.cfg.ShowTextOnlyHover
		_ = SaveConfig(a.cfg)
		a.pushWebState()
		procInvalidateRect.Call(a.hwnd, 0, 0)
	case id == cmdAnimatedArt:
		a.mu.Lock()
		a.cfg.DisableAnimatedArt = !a.cfg.DisableAnimatedArt
		enabled := !a.cfg.DisableAnimatedArt
		if enabled {
			a.appleLookupKey = ""
		}
		a.mu.Unlock()
		_ = SaveConfig(a.cfg)
		a.pushWebState()
		if enabled {
			a.triggerRefresh()
		}
	case id == cmdRefreshNow:
		a.triggerRefresh()
	case id == cmdOpenLastFM:
		a.openCurrentTrackURL()
	case id == cmdSettings:
		a.openSettings()
	case id == cmdStartup:
		enabled := !isRunAtStartupEnabled()
		_ = setRunAtStartup(enabled)
		a.cfg.StartWithWindows = enabled
		_ = SaveConfig(a.cfg)
	case id == cmdQuit:
		procDestroyWindow.Call(a.hwnd)
	case id >= cmdSizeBase && id < cmdSizeBase+len(sizePresets):
		a.resizeSquare(sizePresets[id-cmdSizeBase])
	case id >= cmdOpacityBase && id < cmdOpacityBase+len(opacityPresets):
		a.cfg.Opacity = opacityPresets[id-cmdOpacityBase].val
		a.applyOpacity()
		_ = SaveConfig(a.cfg)
	}
}

func (a *WidgetApp) openCurrentTrackURL() {
	a.mu.RLock()
	u := a.track.URL
	user := a.cfg.Username
	a.mu.RUnlock()

	if u == "" && user != "" {
		u = "https://listenbrainz.org/user/" + user + "/"
	}
	if u != "" {
		openURL(u)
	}
}

func (a *WidgetApp) openSettings() {
	if a.settings == nil {
		a.settings = NewSettingsDialog(a.hInstance, a.hIcon, a.hwnd, func(newCfg Config) {
			a.mu.Lock()
			a.cfg.Username = strings.TrimSpace(newCfg.Username)
			a.cfg.PollIntervalSec = newCfg.PollIntervalSec
			a.cfg.AlwaysOnTop = newCfg.AlwaysOnTop
			a.cfg.ShowTextOnlyHover = newCfg.ShowTextOnlyHover
			a.cfg.StartWithWindows = newCfg.StartWithWindows
			a.cfg.ScheduleEnabled = newCfg.ScheduleEnabled
			a.cfg.ActiveDays = newCfg.ActiveDays
			a.cfg.ActiveStart = newCfg.ActiveStart
			a.cfg.ActiveEnd = newCfg.ActiveEnd
			oldSize := a.cfg.Size
			a.cfg.Size = newCfg.Size
			a.cfg.Sanitize()
			a.lastErr = ""
			a.consecutiveErrs = 0
			a.mu.Unlock()

			_ = setRunAtStartup(a.cfg.StartWithWindows)
			a.applyTopmost()
			if a.cfg.Size != oldSize {
				procSetWindowPos.Call(a.hwnd, 0, 0, 0, uintptr(a.cfg.Size), uintptr(a.cfg.Size), SWP_NOMOVE|SWP_NOZORDER|SWP_NOACTIVATE)
				if a.webview != nil {
					a.webview.Resize()
				}
			}
			_ = SaveConfig(a.cfg)
			a.pushWebState()
			procInvalidateRect.Call(a.hwnd, 0, 0)
			a.triggerRefresh()
		})
	}
	a.settings.Show(a.cfg)
}

func (a *WidgetApp) ensureOffscreen(hdc uintptr, w, h int) bool {
	if w <= 0 || h <= 0 {
		return false
	}
	if a.memDC != 0 && a.dibBmp != 0 && a.dibW == w && a.dibH == h {
		return true
	}
	a.freeOffscreen()

	memDC, _, _ := procCreateCompatibleDC.Call(hdc)
	if memDC == 0 {
		return false
	}

	var bmi BITMAPINFO
	bmi.BmiHeader.BiSize = uint32(unsafe.Sizeof(bmi.BmiHeader))
	bmi.BmiHeader.BiWidth = int32(w)
	bmi.BmiHeader.BiHeight = -int32(h) // top-down
	bmi.BmiHeader.BiPlanes = 1
	bmi.BmiHeader.BiBitCount = 32
	bmi.BmiHeader.BiCompression = BI_RGB

	var bits unsafe.Pointer
	hBmp, _, _ := procCreateDIBSection.Call(
		memDC,
		uintptr(unsafe.Pointer(&bmi)),
		DIB_RGB_COLORS,
		uintptr(unsafe.Pointer(&bits)),
		0,
		0,
	)
	if hBmp == 0 || bits == nil {
		procDeleteDC.Call(memDC)
		return false
	}

	procSelectObject.Call(memDC, hBmp)
	a.memDC = memDC
	a.dibBmp = hBmp
	a.dibBits = unsafe.Slice((*byte)(bits), w*h*4)
	a.dibW = w
	a.dibH = h
	return true
}

func (a *WidgetApp) freeOffscreen() {
	if a.dibBmp != 0 {
		procDeleteObject.Call(a.dibBmp)
		a.dibBmp = 0
	}
	if a.memDC != 0 {
		procDeleteDC.Call(a.memDC)
		a.memDC = 0
	}
	a.dibBits = nil
	a.dibW = 0
	a.dibH = 0
}

func (a *WidgetApp) paint() {
	var ps PAINTSTRUCT
	hdc, _, _ := procBeginPaint.Call(a.hwnd, uintptr(unsafe.Pointer(&ps)))
	if hdc == 0 {
		return
	}
	defer procEndPaint.Call(a.hwnd, uintptr(unsafe.Pointer(&ps)))

	var rc RECT
	procGetClientRect.Call(a.hwnd, uintptr(unsafe.Pointer(&rc)))
	w := int(rc.Right - rc.Left)
	h := int(rc.Bottom - rc.Top)
	if !a.ensureOffscreen(hdc, w, h) {
		return
	}

	a.mu.RLock()
	track := a.track
	art := a.art
	lastErr := a.lastErr
	consecutiveErrs := a.consecutiveErrs
	hasTrack := a.hasTrack
	configured := a.cfg.IsConfigured()
	hoverOnly := a.cfg.ShowTextOnlyHover
	locked := a.cfg.Locked
	a.mu.RUnlock()

	offline := hasTrack && consecutiveErrs >= 3
	isLive := hasTrack && track.NowPlaying && !offline
	showOverlay := !hoverOnly || a.hovering || !configured || (!hasTrack && lastErr != "")

	RenderCanvas(a.dibBits, w, h, art, showOverlay, isLive, a.hovering, locked, a.pulsePhase)

	procSetBkMode.Call(a.memDC, TRANSPARENT)

	// Draw "LIVE" badge text only on hover when actively scrobbling
	if a.hovering && isLive {
		pad := maxInt(10, w/22)
		pillH := maxInt(18, w/13)
		pillW := int(float64(pillH) * 2.2)
		badgeFont := createFont("Segoe UI", int32(maxInt(10, pillH*58/100)), FW_BOLD)
		if badgeFont != 0 {
			oldFont, _, _ := procSelectObject.Call(a.memDC, badgeFont)
			procSetTextColor.Call(a.memDC, rgb(235, 250, 240))
			badgeRC := RECT{
				Left:   int32(pad + pillH - 2),
				Top:    int32(pad),
				Right:  int32(pad + pillW - 4),
				Bottom: int32(pad + pillH),
			}
			txt := utf16Ptr("LIVE")
			procDrawTextW.Call(a.memDC, uintptr(unsafe.Pointer(txt)), ^uintptr(0), uintptr(unsafe.Pointer(&badgeRC)), DT_LEFT|DT_VCENTER|DT_SINGLELINE|DT_NOPREFIX)
			procSelectObject.Call(a.memDC, oldFont)
			procDeleteObject.Call(badgeFont)
		}
	}

	a.needsMarquee = false
	if showOverlay {
		padX := maxInt(12, w/16)
		padBottom := maxInt(10, h/18)
		titleSize := int32(maxInt(13, h/14))
		subSize := int32(maxInt(11, h/18))

		var titleText, subText string
		if !configured {
			titleText = "ListeningBox Widget"
			subText = "Double-click to set up"
		} else if lastErr != "" && !hasTrack {
			titleText = "Connection Error"
			subText = lastErr
		} else if hasTrack {
			titleText = track.Title
			subText = track.Artist
			if offline {
				subText = track.Artist + " · (offline)"
			}
		} else {
			titleText = "Loading…"
			subText = a.cfg.Username
		}

		subTop := h - padBottom - int(subSize) - 2
		titleTop := subTop - int(titleSize) - 3
		availW := w - padX*2

		// Title (Bold White)
		titleFont := createFont("Segoe UI", titleSize, FW_BOLD)
		if titleFont != 0 {
			oldFont, _, _ := procSelectObject.Call(a.memDC, titleFont)
			procSetTextColor.Call(a.memDC, rgb(255, 255, 255))
			if a.drawMarqueeOrStatic(titleText, padX, titleTop, availW, int(titleSize)+4) {
				a.needsMarquee = true
			}
			procSelectObject.Call(a.memDC, oldFont)
			procDeleteObject.Call(titleFont)
		}

		// Artist / Subtitle (Soft Grey)
		subFont := createFont("Segoe UI", subSize, FW_NORMAL)
		if subFont != 0 {
			oldFont, _, _ := procSelectObject.Call(a.memDC, subFont)
			procSetTextColor.Call(a.memDC, rgb(208, 212, 222))
			if a.drawMarqueeOrStatic(subText, padX, subTop, availW, int(subSize)+4) {
				a.needsMarquee = true
			}
			procSelectObject.Call(a.memDC, oldFont)
			procDeleteObject.Call(subFont)
		}
	}

	procBitBlt.Call(hdc, 0, 0, uintptr(w), uintptr(h), a.memDC, 0, 0, SRCCOPY)
}

func (a *WidgetApp) drawMarqueeOrStatic(text string, x, y, maxW, lineH int) bool {
	if text == "" || maxW <= 0 {
		return false
	}
	u16, _ := syscall.UTF16FromString(text)
	n := len(u16) - 1 // exclude NUL
	if n <= 0 {
		return false
	}

	var sz SIZE
	procGetTextExtentPoint32W.Call(a.memDC, uintptr(unsafe.Pointer(&u16[0])), uintptr(n), uintptr(unsafe.Pointer(&sz)))

	if int(sz.CX) <= maxW {
		rc := RECT{Left: int32(x), Top: int32(y), Right: int32(x + maxW), Bottom: int32(y + lineH)}
		procDrawTextW.Call(a.memDC, uintptr(unsafe.Pointer(&u16[0])), uintptr(n), uintptr(unsafe.Pointer(&rc)), DT_LEFT|DT_VCENTER|DT_SINGLELINE|DT_NOPREFIX)
		return false
	}

	// Smoothly scroll overflowing text inside a clipped rect
	saved, _, _ := procSaveDC.Call(a.memDC)
	procIntersectClipRect.Call(a.memDC, uintptr(x), uintptr(y), uintptr(x+maxW), uintptr(y+lineH))

	gap := 40.0
	cycle := float64(sz.CX) + gap
	offset := math.Mod(a.marqueeOffset, cycle)

	rc1 := RECT{Left: int32(float64(x) - offset), Top: int32(y), Right: int32(float64(x) - offset + float64(sz.CX) + 8), Bottom: int32(y + lineH)}
	procDrawTextW.Call(a.memDC, uintptr(unsafe.Pointer(&u16[0])), uintptr(n), uintptr(unsafe.Pointer(&rc1)), DT_LEFT|DT_VCENTER|DT_SINGLELINE|DT_NOPREFIX|DT_NOCLIP)

	rc2 := RECT{Left: int32(float64(x) - offset + cycle), Top: int32(y), Right: int32(float64(x) - offset + cycle + float64(sz.CX) + 8), Bottom: int32(y + lineH)}
	procDrawTextW.Call(a.memDC, uintptr(unsafe.Pointer(&u16[0])), uintptr(n), uintptr(unsafe.Pointer(&rc2)), DT_LEFT|DT_VCENTER|DT_SINGLELINE|DT_NOPREFIX|DT_NOCLIP)

	procRestoreDC.Call(a.memDC, saved)
	return true
}

func widgetWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	a := globalApp
	if a == nil {
		r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
		return r
	}

	switch msg {
	case WM_ERASEBKGND:
		return 1

	case WM_PAINT:
		a.paint()
		return 0

	case WM_LBUTTONDOWN:
		mx := int(int16(lParam & 0xFFFF))
		my := int(int16((lParam >> 16) & 0xFFFF))
		var rc RECT
		procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
		px, py, psize := pinButtonRect(int(rc.Right-rc.Left), int(rc.Bottom-rc.Top))
		if mx >= px-4 && mx <= px+psize+4 && my >= py-4 && my <= py+psize+4 {
			a.toggleLock()
			return 0
		}
		if !a.cfg.Locked {
			procReleaseCapture.Call()
			procSendMessageW.Call(hwnd, WM_NCLBUTTONDOWN, HTCAPTION, 0)
		}
		return 0

	case WM_LBUTTONDBLCLK:
		if !a.cfg.IsConfigured() {
			a.openSettings()
		} else {
			a.openCurrentTrackURL()
		}
		return 0

	case WM_RBUTTONUP:
		a.showContextMenu()
		return 0

	case WM_MOUSEWHEEL:
		if a.cfg.Locked {
			return 0
		}
		delta := int16(wParam >> 16)
		if delta > 0 {
			a.resizeSquare(a.cfg.Size + 20)
		} else if delta < 0 {
			a.resizeSquare(a.cfg.Size - 20)
		}
		return 0

	case WM_MOUSEMOVE:
		if !a.trackingLeave {
			tme := TRACKMOUSEEVENT{
				CbSize:    uint32(unsafe.Sizeof(TRACKMOUSEEVENT{})),
				DwFlags:   TME_LEAVE,
				HwndTrack: hwnd,
			}
			procTrackMouseEvent.Call(uintptr(unsafe.Pointer(&tme)))
			a.trackingLeave = true
		}
		if !a.hovering {
			a.hovering = true
			procInvalidateRect.Call(hwnd, 0, 0)
		}
		return 0

	case WM_MOUSELEAVE:
		a.trackingLeave = false
		if a.hovering {
			a.hovering = false
			procInvalidateRect.Call(hwnd, 0, 0)
		}
		return 0

	case WM_EXITSIZEMOVE:
		a.saveCurrentPosition()
		return 0

	case WM_COMMAND:
		a.handleCommand(int(wParam & 0xFFFF))
		return 0

	case wmTrayIcon:
		switch uint32(lParam & 0xFFFF) {
		case WM_RBUTTONUP:
			a.showContextMenu()
		case WM_LBUTTONDBLCLK, WM_LBUTTONDOWN:
			vis, _, _ := procIsWindowVisible.Call(hwnd)
			if vis == 0 {
				procShowWindow.Call(hwnd, SW_SHOW)
			}
			a.applyTopmost()
			procSetForegroundWindow.Call(hwnd)
		}
		return 0

	case WM_SIZE:
		if a.webview != nil {
			a.webview.Resize()
		}
		return 0

	case wmStartDrag:
		if !a.cfg.Locked {
			procReleaseCapture.Call()
			procSendMessageW.Call(hwnd, WM_NCLBUTTONDOWN, HTCAPTION, 0)
		}
		return 0

	case wmShowMenu:
		a.showContextMenu()
		return 0

	case wmTrackUpdated:
		a.mu.RLock()
		tip := "ListeningBox Widget"
		if a.inQuietHours {
			tip = "ListeningBox Widget (Quiet Hours)"
		} else if a.hasTrack {
			prefix := "Last played: "
			if a.track.NowPlaying {
				prefix = "Now playing: "
			}
			tip = prefix + a.track.Artist + " — " + a.track.Title
		}
		a.mu.RUnlock()
		a.updateTrayTooltip(tip)
		a.pushWebState()
		if a.webview == nil {
			procInvalidateRect.Call(hwnd, 0, 0)
		}
		return 0

	case WM_WINDOWPOSCHANGED:
		r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
		if a.webview != nil {
			_ = a.webview.NotifyParentWindowPositionChanged()
		}
		if a.cfg.AlwaysOnTop && !a.settings.IsOpen() && !a.reassertingTopmost {
			a.reassertingTopmost = true
			procSetWindowPos.Call(hwnd, HWND_TOPMOST, 0, 0, 0, 0, SWP_NOMOVE|SWP_NOSIZE|SWP_NOACTIVATE)
			a.reassertingTopmost = false
		}
		return r

	case WM_TIMER:
		if wParam == timerAnimID {
			vis, _, _ := procIsWindowVisible.Call(hwnd)
			if vis == 0 {
				return 0
			}

			// Re-assert HWND_TOPMOST once per second (without stealing focus) so Windows 11
			// UWP/WinUI apps (like Photos) or multi-monitor focus shifts never demote the widget.
			a.topmostTicks++
			if a.topmostTicks >= 20 {
				a.topmostTicks = 0
				if a.cfg.AlwaysOnTop && !a.settings.IsOpen() {
					procSetWindowPos.Call(hwnd, HWND_TOPMOST, 0, 0, 0, 0, SWP_NOMOVE|SWP_NOSIZE|SWP_NOACTIVATE)
				}
			}

			if a.webview != nil {
				return 0
			}

			a.mu.RLock()
			live := a.hasTrack && a.track.NowPlaying && a.consecutiveErrs < 3
			a.mu.RUnlock()

			dirty := false
			if a.hovering && live {
				a.pulsePhase += 0.14
				if a.pulsePhase > math.Pi*2 {
					a.pulsePhase -= math.Pi * 2
				}
				dirty = true
			}
			if a.needsMarquee {
				if a.marqueePause > 0 {
					a.marqueePause--
				} else {
					a.marqueeOffset += 1.1
					dirty = true
				}
			}
			if dirty {
				procInvalidateRect.Call(hwnd, 0, 0)
			}
		}
		return 0

	case WM_DESTROY:
		procKillTimer.Call(hwnd, timerAnimID)
		procPostQuitMessage.Call(0)
		return 0
	}

	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}
