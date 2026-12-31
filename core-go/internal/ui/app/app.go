package app

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"pinea-core/internal/ui/client"
	"pinea-core/internal/ui/display"
	"pinea-core/internal/ui/gfx"
	"pinea-core/internal/ui/input"
	"pinea-core/internal/voice"
)

const (
	TabVoice = 0
	TabRemote = 1
	TabKeyboard = 2
	TabSettings = 3
)

type ChatItem struct {
	ID         string
	Role       string // user | assistant | tool | system
	Text       string
	ToolName   string
	ToolStatus string
	ToolDetail string
	Timestamp  string
}

type SessionInfo struct {
	ID        string
	Title     string
	UpdatedAt string
}

type PermItem struct {
	ID        string
	Label     string
	Summary   string
	Risk      string
	Tool      string
	Command   string
	SessionID string
	CreatedAt float64
}

type AccountItem struct {
	ID          string
	Name        string
	Provider    string
	Model       string
	BaseURL     string
	LoggedIn    bool
	Active      bool
	AuthMode    string
	HasKey      bool
}

type ControlRequestItem struct {
	ID      string
	Client  string
	Purpose string
	Role    string
	Status  string
}

// App is the event-driven 640x480 touchscreen controller for PineaCAM.
type App struct {
	disp   display.Display
	fc     *gfx.FontCache
	reader input.Reader
	cli    *client.GatewayClient
	voice  *voice.Pipeline
	cfg    display.BoardConfig

	mu sync.Mutex

	// UI navigation & overlays
	activeTab      int
	settingsSubtab string // accounts | agent | voice | network | system
	activeModal    string // "" | session | tool_detail | remote_screen | account_edit | model_picker | brand_grid | auth_session | logs | text_input
	toastMsg       string
	toastUntil     time.Time
	dirty          bool

	// Backlight & sleep state
	backlightPct int
	dimmed       bool
	sleeping     bool
	lastActivity time.Time

	// Gateway live snapshot state
	online        bool
	estop         bool
	activeModel   string
	runState      string
	activeRunID   string
	activeSessID  string
	sessions      []SessionInfo
	chatItems     []ChatItem
	chatScroll    int
	chatScrollPx  int
	chatMaxScroll int
	chatTouchDown bool
	chatDragAct   bool
	chatDragY0    int
	chatDragScr0  int
	pendingPerms  []PermItem
	permScroll    int
	accounts      []AccountItem
	accPage       int
	activeAccID   string
	agentConfig   map[string]any
	voiceConfig   map[string]any
	proxyConfig   map[string]any
	networkInfo   map[string]any
	diagInfo      map[string]any
	skillsList    []map[string]any
	toolsList     []map[string]any
	controlMode   string
	lanMCPEnabled bool
	controlReqs   []ControlRequestItem
	logLines      []string

	// Tab 1 PTT & Tool Detail
	pttHeld         bool
	selectedTool    *ChatItem
	toolScroll      int
	toolSessionID   string
	speakingRunIDs  map[string]bool
	voiceWasActive  bool
	streamingRunID  string
	streamingMsgID  string
	lastStreamDirty time.Time
	lastRenderAt    time.Time

	// Tab 2 Remote Desktop
	remoteMode     string // click | right_click | double_click | drag | scroll
	dragActive     bool
	dragStartNX    float64
	dragStartNY    float64
	lastFrame       *client.VideoFrame
	cachedVideoSrc  *client.VideoFrame
	cachedVideoImg  image.Image
	lastFitRect     image.Rectangle
	videoFetching  bool
	videoSource    string
	topology       string
	dispW          int
	dispH          int
	dispHz         int
	hidBackend     string
	btPaired       bool

	// Tab 3 Soft Keyboard + Text Input modal
	kbdMode         string // lower | upper | sym | sym_alt | special | phrases
	kbdSpecialPage  int
	kbdLocalTarget  bool // false = send HID to host, true = local buffer
	kbdCtrl         bool
	kbdAlt          bool
	kbdShift        bool
	kbdMeta         bool
	textInputBuf    string
	textInputTitle  string
	textInputTarget string // chat | acc_model | acc_url | acc_key | agent_instr | auth_code | map_claim
	textInputReturn string // modal or tab to return to

	// Tab 4 Settings & Auth Modals
	editAccountID   string
	pickerAccountID string
	brandPage       int
	sessionPage     int
	modelPage       int
	authProvider    string
	authSession     map[string]any
	mapBinding      map[string]any
	sysLogsScroll   int

	// Current interactive hit regions & async wakeups
	renderMu      sync.Mutex
	canvas        *image.RGBA
	hits          []gfx.HitRegion
	lastCanvas    *image.RGBA
	wakeCh        chan struct{}
	sseCh         chan client.SSEEvent
	frameCh       chan decodedVideoFrame
	injectTouchCh chan input.TouchEvent
	injectKeyCh   chan input.KeyEvent
	injectBtnCh   chan input.ButtonEvent
}

type decodedVideoFrame struct {
	raw *client.VideoFrame
	img image.Image
}

func New(disp display.Display, fc *gfx.FontCache, reader input.Reader, cli *client.GatewayClient, vp *voice.Pipeline, cfg display.BoardConfig) *App {
	bl := 50
	if disp != nil && disp.Backlight() > 0 {
		bl = disp.Backlight()
	}
	return &App{
		disp:           disp,
		fc:             fc,
		reader:         reader,
		cli:            cli,
		voice:          vp,
		cfg:            cfg,
		settingsSubtab: "accounts",
		dirty:          true,
		backlightPct:   bl,
		lastActivity:   time.Now(),
		remoteMode:     "click",
		topology:       "clone",
		dispW:          1920,
		dispH:          1080,
		dispHz:         60,
		kbdMode:        "lower",
		controlMode:    "local",
		speakingRunIDs: make(map[string]bool),
		wakeCh:         make(chan struct{}, 16),
		sseCh:          make(chan client.SSEEvent, 128),
		frameCh:        make(chan decodedVideoFrame, 4),
		injectTouchCh:  make(chan input.TouchEvent, 32),
		injectKeyCh:    make(chan input.KeyEvent, 32),
		injectBtnCh:    make(chan input.ButtonEvent, 16),
	}
}

func (a *App) NotifyDirty() {
	a.mu.Lock()
	a.dirty = true
	a.mu.Unlock()
	select {
	case a.wakeCh <- struct{}{}:
	default:
	}
}

func (a *App) ShowToast(msg string) {
	a.mu.Lock()
	a.toastMsg = msg
	a.toastUntil = time.Now().Add(2500 * time.Millisecond)
	a.dirty = true
	a.mu.Unlock()
	select {
	case a.wakeCh <- struct{}{}:
	default:
	}
}

// Run runs the event-driven UI loop until ctx is canceled.
func (a *App) Run(ctx context.Context) error {
	if a.cli != nil {
		go a.cli.SubscribeSSE(ctx, a.sseCh, func(online bool) {
			a.mu.Lock()
			a.online = online
			a.dirty = true
			a.mu.Unlock()
			select {
			case a.wakeCh <- struct{}{}:
			default:
			}
			if online {
				a.refreshAllAsync(ctx)
			}
		})
		a.refreshAllAsync(ctx)
	}

	videoTicker := time.NewTicker(130 * time.Millisecond)
	defer videoTicker.Stop()
	statusTicker := time.NewTicker(5 * time.Second)
	defer statusTicker.Stop()
	idleTicker := time.NewTicker(1 * time.Second)
	defer idleTicker.Stop()
	voiceTicker := time.NewTicker(250 * time.Millisecond)
	defer voiceTicker.Stop()

	var flushTimer *time.Timer
	var flushCh <-chan time.Time
	defer func() {
		if flushTimer != nil {
			flushTimer.Stop()
		}
	}()

	if err := a.renderIfDirty(true, &flushTimer, &flushCh); err != nil {
		return err
	}

	var touchCh <-chan input.TouchEvent
	var btnCh <-chan input.ButtonEvent
	var keyCh <-chan input.KeyEvent
	if a.reader != nil {
		touchCh = a.reader.TouchCh()
		btnCh = a.reader.ButtonCh()
		keyCh = a.reader.KeyCh()
	}

	for {
		immediate := false
		select {
		case <-ctx.Done():
			return nil
		case te := <-touchCh:
			immediate = a.drainAndHandleTouch(ctx, te, touchCh)
		case te := <-a.injectTouchCh:
			immediate = a.drainAndHandleTouch(ctx, te, a.injectTouchCh)
		case be := <-btnCh:
			a.handleButton(ctx, be)
			immediate = true
		case be := <-a.injectBtnCh:
			a.handleButton(ctx, be)
			immediate = true
		case ke := <-keyCh:
			a.handlePhysicalKey(ctx, ke)
			immediate = true
		case ke := <-a.injectKeyCh:
			a.handlePhysicalKey(ctx, ke)
			immediate = true
		case ev := <-a.sseCh:
			a.handleSSE(ctx, ev)
		case f := <-a.frameCh:
			a.mu.Lock()
			a.lastFrame = f.raw
			if f.img != nil {
				a.cachedVideoSrc = f.raw
				a.cachedVideoImg = f.img
			}
			if a.activeTab == TabRemote && !a.sleeping {
				a.dirty = true
			}
			a.mu.Unlock()
		case <-videoTicker.C:
			a.maybeFetchVideoFrame(ctx)
		case <-statusTicker.C:
			a.refreshLightAsync(ctx)
		case <-voiceTicker.C:
			if a.voice != nil {
				a.mu.Lock()
				holding := a.pttHeld
				wasActive := a.voiceWasActive
				inVoiceTab := a.activeTab == TabVoice && !a.sleeping
				a.mu.Unlock()
				if holding || wasActive || inVoiceTab {
					st := a.voice.Status()
					activeNow := st.IsListening || st.Transcribing || st.IsSpeaking
					a.mu.Lock()
					a.voiceWasActive = activeNow
					if (holding || st.Transcribing || wasActive) && inVoiceTab {
						a.dirty = true
					}
					a.mu.Unlock()
				}
			}
		case <-idleTicker.C:
			a.checkIdleSleep()
		case <-flushCh:
			flushCh = nil
			immediate = true
		case <-a.wakeCh:
		}
		if err := a.renderIfDirty(immediate, &flushTimer, &flushCh); err != nil {
			return err
		}
	}
}

const minUIFrameInterval = 33 * time.Millisecond

// drainAndHandleTouch coalesces buffered drag-move events while preserving every JustPressed/JustReleased transition.
func (a *App) drainAndHandleTouch(ctx context.Context, first input.TouchEvent, ch <-chan input.TouchEvent) bool {
	if first.JustPressed || first.JustReleased {
		a.handleTouch(ctx, first)
		return true
	}
	latest := first
	for {
		select {
		case next := <-ch:
			if next.JustPressed || next.JustReleased {
				a.handleTouch(ctx, latest)
				a.handleTouch(ctx, next)
				return true
			}
			latest = next
		default:
			a.handleTouch(ctx, latest)
			return false
		}
	}
}

func (a *App) renderIfDirty(immediate bool, flushTimer **time.Timer, flushCh *<-chan time.Time) error {
	a.mu.Lock()
	if !a.dirty {
		a.mu.Unlock()
		return nil
	}
	elapsed := time.Since(a.lastRenderAt)
	if !immediate && !a.lastRenderAt.IsZero() && elapsed < minUIFrameInterval {
		rem := minUIFrameInterval - elapsed
		a.mu.Unlock()
		if flushTimer != nil && flushCh != nil {
			if *flushTimer == nil {
				*flushTimer = time.NewTimer(rem)
			} else {
				if !(*flushTimer).Stop() {
					select {
					case <-(*flushTimer).C:
					default:
					}
				}
				(*flushTimer).Reset(rem)
			}
			*flushCh = (*flushTimer).C
		}
		return nil
	}
	a.dirty = false
	a.lastRenderAt = time.Now()
	sleeping := a.sleeping
	a.mu.Unlock()

	if sleeping || a.disp == nil {
		return nil
	}
	a.renderMu.Lock()
	defer a.renderMu.Unlock()
	img, hits := a.renderFrameLocked()
	a.mu.Lock()
	a.hits = hits
	a.lastCanvas = img
	a.mu.Unlock()
	return a.disp.Present(img)
}

// RenderFrame renders one full 640x480 UI frame and returns active HitRegions (testable headless).
func (a *App) RenderFrame() (*image.RGBA, []gfx.HitRegion) {
	a.renderMu.Lock()
	defer a.renderMu.Unlock()
	return a.renderFrameLocked()
}

func (a *App) renderFrameLocked() (*image.RGBA, []gfx.HitRegion) {
	if a.canvas == nil {
		a.canvas = gfx.NewCanvas()
	} else {
		gfx.FillRect(a.canvas, a.canvas.Bounds(), gfx.BGPrimary)
	}
	img := a.canvas
	var hits []gfx.HitRegion

	a.mu.Lock()
	activeTab := a.activeTab
	topState := gfx.TopBarState{
		Online:      a.online,
		ActiveModel: a.activeModel,
		RunState:    a.runState,
		EStop:       a.estop,
		PendingPerm: len(a.pendingPerms) > 0,
	}
	if a.topology == "extend" {
		topState.RightTag = "副屏"
	}
	hasPerms := len(a.pendingPerms) > 0
	modal := a.activeModal
	toast := ""
	if a.toastMsg != "" && time.Now().Before(a.toastUntil) {
		toast = a.toastMsg
	}
	a.mu.Unlock()

	gfx.DrawTopBar(img, a.fc, topState, &hits)

	switch activeTab {
	case TabVoice:
		a.renderVoiceTab(img, &hits)
	case TabRemote:
		a.renderRemoteTab(img, &hits)
	case TabKeyboard:
		a.renderKeyboardTab(img, &hits)
	case TabSettings:
		a.renderSettingsTab(img, &hits)
	}

	gfx.DrawBottomTabs(img, a.fc, activeTab, hasPerms, &hits)

	// Overlays (Permission Approval Modal has highest priority!)
	if hasPerms {
		a.renderPermissionModal(img, &hits)
	} else if modal != "" {
		a.renderModal(img, modal, &hits)
	}

	if toast != "" {
		padX, padY := 14, 9
		maxW := gfx.ScreenW - 48
		lines, _ := a.fc.WrapTextInfo(toast, gfx.FontSM, maxW-2*padX, 2)
		if len(lines) == 0 {
			lines = []string{toast}
		}
		step := a.fc.LineStep(gfx.FontSM, 4)
		lh := a.fc.LineHeight(gfx.FontSM)
		boxH := padY*2 + lh
		if len(lines) > 1 {
			boxH = padY*2 + step*(len(lines)-1) + lh
		}
		bdr := gfx.AccentTeal
		if strings.Contains(toast, "失败") || strings.Contains(toast, "错误") || strings.Contains(toast, "过短") || strings.Contains(toast, "未检测到") {
			bdr = gfx.DangerRed
		}
		r := image.Rect(24, gfx.TopBarH+4, gfx.ScreenW-24, gfx.TopBarH+4+boxH)
		gfx.FillRoundedRect(img, r, 10, gfx.BGElevated, &bdr, 2)
		a.fc.DrawWrappedText(img, r.Inset(padY), toast, gfx.FontSM, gfx.TextPrimary, 4, 2)
	}

	return img, hits
}

func (a *App) wakeBacklight() bool {
	a.mu.Lock()
	wasAsleep := a.sleeping || a.dimmed
	a.lastActivity = time.Now()
	a.sleeping = false
	a.dimmed = false
	bl := a.backlightPct
	a.mu.Unlock()
	if wasAsleep && a.disp != nil {
		_ = a.disp.SetBacklight(bl)
		a.NotifyDirty()
	}
	return wasAsleep
}

func (a *App) checkIdleSleep() {
	a.mu.Lock()
	idle := time.Since(a.lastActivity)
	activeTab := a.activeTab
	hasPerm := len(a.pendingPerms) > 0
	running := a.runState == "running" || a.runState == "waiting_approval"
	dimmed := a.dimmed
	sleeping := a.sleeping
	bl := a.backlightPct
	toastExpired := a.toastMsg != "" && !time.Now().Before(a.toastUntil)
	if toastExpired {
		a.toastMsg = ""
		a.dirty = true
	}
	a.mu.Unlock()

	if activeTab == TabRemote || hasPerm || running {
		return
	}
	if !dimmed && idle >= 90*time.Second {
		a.mu.Lock()
		a.dimmed = true
		a.mu.Unlock()
		if a.disp != nil && bl > 15 {
			_ = a.disp.SetBacklight(15)
		}
	}
	if !sleeping && idle >= 180*time.Second {
		a.mu.Lock()
		a.sleeping = true
		a.mu.Unlock()
		if a.disp != nil {
			_ = a.disp.SetBacklight(0)
		}
	}
}

func (a *App) handleTouch(ctx context.Context, te input.TouchEvent) {
	if a.wakeBacklight() && te.JustPressed {
		return // first touch wakes screen without triggering accidental tap
	}
	a.mu.Lock()
	hasPerm := len(a.pendingPerms) > 0
	modal := a.activeModal
	activeTab := a.activeTab
	pttHeld := a.pttHeld
	hits := append([]gfx.HitRegion(nil), a.hits...)
	a.mu.Unlock()

	// Release PTT if finger lifts anywhere
	if te.JustReleased && pttHeld {
		a.stopPTTHeld(ctx)
		return
	}

	// Tab 1 Chat list drag scrolling & release-to-tap on bubbles
	if !hasPerm && modal == "" && activeTab == TabVoice {
		listRect := a.voiceChatListRect()
		pt := image.Pt(te.X, te.Y)
		a.mu.Lock()
		down := a.chatTouchDown
		dragAct := a.chatDragAct
		y0 := a.chatDragY0
		s0 := a.chatDragScr0
		maxScr := a.chatMaxScroll
		a.mu.Unlock()
		if te.JustPressed && pt.In(listRect) {
			a.mu.Lock()
			a.chatTouchDown = true
			a.chatDragAct = false
			a.chatDragY0 = te.Y
			a.chatDragScr0 = a.chatScrollPx
			a.mu.Unlock()
			return
		}
		if down && te.Pressed {
			dy := te.Y - y0
			if dy > 10 || dy < -10 || dragAct {
				next := s0 + dy
				if next < 0 {
					next = 0
				} else if next > maxScr {
					next = maxScr
				}
				a.mu.Lock()
				a.chatDragAct = true
				a.chatScrollPx = next
				a.dirty = true
				a.mu.Unlock()
			}
			return
		}
		if down && te.JustReleased {
			a.mu.Lock()
			wasDrag := a.chatDragAct
			a.chatTouchDown = false
			a.chatDragAct = false
			a.mu.Unlock()
			if !wasDrag {
				if hit, ok := gfx.MatchHit(hits, te.X, te.Y); ok {
					a.dispatchHit(ctx, hit)
				}
			}
			return
		}
	}

	// Tab 2 Remote preview custom drag/tap when no modal is open
	if !hasPerm && modal == "" && activeTab == TabRemote {
		if a.handleRemotePreviewTouch(ctx, te) {
			return
		}
	}

	if !te.JustPressed {
		return
	}

	hit, ok := gfx.MatchHit(hits, te.X, te.Y)
	if !ok {
		return
	}
	a.dispatchHit(ctx, hit)
}

func (a *App) handleButton(ctx context.Context, be input.ButtonEvent) {
	if a.wakeBacklight() && be.Pressed {
		return
	}
	if be.LongPress {
		a.toggleEStop(ctx)
		return
	}
	if !be.Pressed {
		return
	}
	if a.voice != nil {
		if a.voice.Status().IsListening {
			go func() {
				txt, err := a.voice.StopPTT()
				if err != nil {
					a.ShowToast("识别失败: " + err.Error())
				} else if txt == "" {
					a.ShowToast("未检测到有效语音")
				}
			}()
		} else {
			if err := a.voice.StartPTT(); err != nil {
				a.ShowToast(err.Error())
			} else {
				a.ShowToast("正在聆听，再次按按键结束")
			}
		}
	}
}

func (a *App) handlePhysicalKey(ctx context.Context, ke input.KeyEvent) {
	a.wakeBacklight()
	a.mu.Lock()
	localEdit := a.activeModal == "text_input" || (a.activeTab == TabKeyboard && a.kbdLocalTarget)
	a.mu.Unlock()

	if localEdit {
		if ke.Key == "backspace" {
			a.mu.Lock()
			rs := []rune(a.textInputBuf)
			if len(rs) > 0 {
				a.textInputBuf = string(rs[:len(rs)-1])
			}
			a.dirty = true
			a.mu.Unlock()
		} else if ke.Key == "enter" {
			a.commitTextInput(ctx)
		} else if ke.Text != "" {
			a.mu.Lock()
			a.textInputBuf += ke.Text
			a.dirty = true
			a.mu.Unlock()
		}
		return
	}

	if a.cli == nil {
		return
	}
	var mods []string
	if ke.Ctrl {
		mods = append(mods, "ctrl")
	}
	if ke.Alt {
		mods = append(mods, "alt")
	}
	if ke.Shift {
		mods = append(mods, "shift")
	}
	if ke.Meta {
		mods = append(mods, "meta")
	}
	go func() {
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if len(mods) > 0 && ke.Key != "" {
			_, _ = a.cli.SendHIDAction(c, map[string]any{"action": "hotkey", "keys": append(mods, ke.Key)})
		} else if ke.Text != "" && ke.Key != "enter" && ke.Key != "tab" && ke.Key != "esc" && ke.Key != "backspace" {
			_, _ = a.cli.SendHIDAction(c, map[string]any{"action": "type", "text": ke.Text})
		} else if ke.Key != "" {
			_, _ = a.cli.SendHIDAction(c, map[string]any{"action": "key", "key": ke.Key})
		}
	}()
}

func (a *App) toggleEStop(ctx context.Context) {
	if a.cli == nil {
		return
	}
	a.mu.Lock()
	next := !a.estop
	a.mu.Unlock()
	if next && a.voice != nil {
		a.voice.Interrupt()
	}
	go func() {
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_, err := a.cli.SetEStop(c, next, "touch_ui")
		if err == nil {
			a.mu.Lock()
			a.estop = next
			a.dirty = true
			a.mu.Unlock()
			a.NotifyDirty()
		}
	}()
}

func (a *App) dispatchHit(ctx context.Context, hit gfx.HitRegion) {
	switch hit.Action {
	case "switch_tab":
		idx, _ := strconv.Atoi(hit.Arg)
		if idx >= 0 && idx < 4 {
			a.mu.Lock()
			wasRemote := a.activeTab == TabRemote && idx != TabRemote
			a.activeTab = idx
			a.activeModal = ""
			if wasRemote {
				a.lastFrame = nil
				a.cachedVideoSrc = nil
				a.cachedVideoImg = nil
			}
			a.dirty = true
			a.mu.Unlock()
			if wasRemote {
				go runtime.GC()
			}
			if idx == TabRemote {
				a.maybeFetchVideoFrame(ctx)
			} else if idx == TabSettings {
				a.refreshSettingsAsync(ctx)
			}
		}
	case "close_modal":
		a.mu.Lock()
		a.activeModal = ""
		a.dirty = true
		a.mu.Unlock()
	case "toggle_estop":
		a.toggleEStop(ctx)
	case "topbar_status":
		a.mu.Lock()
		a.activeTab = TabSettings
		a.settingsSubtab = "system"
		a.activeModal = ""
		a.dirty = true
		a.mu.Unlock()
		a.refreshSettingsAsync(ctx)
	default:
		if a.dispatchVoiceHit(ctx, hit) ||
			a.dispatchCoreModalHit(ctx, hit) ||
			a.dispatchRemoteHit(ctx, hit) ||
			a.dispatchKeyboardHit(ctx, hit) ||
			a.dispatchSettingsHit(ctx, hit) {
			return
		}
	}
}

func (a *App) refreshAllAsync(ctx context.Context) {
	go a.refreshAll(ctx)
}

func (a *App) refreshAll(ctx context.Context) {
	if a.cli == nil {
		return
	}
	c, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	if st, err := a.cli.GetState(c); err == nil && st != nil {
		a.applyStatePayload(st)
	}
	if status, err := a.cli.GetStatus(c); err == nil && status != nil {
		a.applyStatusPayload(status)
	}
	if dg, err := a.cli.GetSystemDiagnostics(c); err == nil && dg != nil {
		a.mu.Lock()
		a.diagInfo = dg
		a.mu.Unlock()
	}
	if perms, err := a.cli.ListPermissions(c); err == nil && perms != nil {
		a.applyPermissionsPayload(perms)
	}
	if vc, err := a.cli.GetVoiceConfig(c); err == nil && vc != nil {
		if cfgMap, ok := vc["config"].(map[string]any); ok {
			a.mu.Lock()
			a.voiceConfig = cfgMap
			a.mu.Unlock()
			if a.voice != nil {
				a.voice.ApplyConfig(cfgMap)
			}
		}
	}
	a.mu.Lock()
	sid := a.activeSessID
	a.mu.Unlock()
	if sid != "" {
		if msgs, err := a.cli.GetSessionMessages(c, sid); err == nil && msgs != nil {
			a.applyMessagesPayload(msgs)
		}
	}
	a.NotifyDirty()
}

func (a *App) refreshLightAsync(ctx context.Context) {
	if a.cli == nil {
		return
	}
	go func() {
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if st, err := a.cli.GetStatus(c); err == nil && st != nil {
			if a.applyStatusPayload(st) {
				a.NotifyDirty()
			}
		}
	}()
}

func (a *App) refreshSettingsAsync(ctx context.Context) {
	if a.cli == nil {
		return
	}
	go func() {
		c, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if accs, err := a.cli.ListAccounts(c); err == nil {
			a.applyAccountsPayload(accs)
		}
		if ag, err := a.cli.GetAgentConfig(c); err == nil {
			if m, ok := ag["config"].(map[string]any); ok {
				a.mu.Lock()
				a.agentConfig = m
				a.mu.Unlock()
			}
		}
		if sk, err := a.cli.GetSkills(c); err == nil {
			a.mu.Lock()
			a.skillsList = sliceOfMaps(sk["skills"])
			a.mu.Unlock()
		}
		if tl, err := a.cli.GetTools(c); err == nil {
			a.mu.Lock()
			a.toolsList = sliceOfMaps(tl["tools"])
			a.mu.Unlock()
		}
		if pr, err := a.cli.GetProxyConfig(c); err == nil {
			a.mu.Lock()
			a.proxyConfig = pr
			a.mu.Unlock()
		}
		if nw, err := a.cli.GetSystemNetwork(c); err == nil {
			a.mu.Lock()
			a.networkInfo = nw
			a.mu.Unlock()
		}
		if dg, err := a.cli.GetSystemDiagnostics(c); err == nil {
			a.mu.Lock()
			a.diagInfo = dg
			a.mu.Unlock()
		}
		if cr, err := a.cli.ListControlRequests(c); err == nil {
			a.applyControlReqs(cr)
		}
		a.NotifyDirty()
	}()
}

func (a *App) applyStatePayload(st map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.online = true
	if b, ok := st["estop_active"].(bool); ok {
		a.estop = b
	}
	if s, ok := st["active_session_id"].(string); ok && s != "" {
		a.activeSessID = s
	}
	if s, ok := st["active_account_id"].(string); ok && s != "" {
		a.activeAccID = s
	}
	if arr, ok := st["sessions"].([]any); ok {
		var list []SessionInfo
		for _, it := range arr {
			if m, ok := it.(map[string]any); ok {
				id := asStr(m["session_id"])
				if id != "" {
					list = append(list, SessionInfo{
						ID:        id,
						Title:     firstNonEmpty(asStr(m["title"]), id),
						UpdatedAt: asStr(m["updated_at"]),
					})
				}
			}
		}
		a.sessions = list
		if a.activeSessID == "" && len(list) > 0 {
			a.activeSessID = list[0].ID
		}
	}
	if accs, ok := st["accounts"].([]any); ok {
		a.parseAccountsSliceLocked(accs)
	}
	if ctrl, ok := st["control"].(map[string]any); ok {
		if m := asStr(ctrl["mode"]); m != "" {
			a.controlMode = m
		}
		a.parseControlReqsLocked(ctrl["requests"])
	}
}

func (a *App) applyStatusPayload(st map[string]any) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	changed := !a.online
	a.online = true
	if b, ok := st["estop"].(bool); ok {
		if a.estop != b {
			a.estop = b
			changed = true
		}
	} else if b, ok := st["estop_active"].(bool); ok {
		if a.estop != b {
			a.estop = b
			changed = true
		}
	}
	if s := asStr(st["hid_backend"]); s != "" && a.hidBackend != s {
		a.hidBackend = s
		changed = true
	}
	if b, ok := st["bt_hid_paired"].(bool); ok && a.btPaired != b {
		a.btPaired = b
		changed = true
	}
	if s := asStr(st["video_source"]); s != "" && a.videoSource != s {
		a.videoSource = s
		changed = true
	}
	if dc, ok := st["display_config"].(map[string]any); ok {
		if w := asInt(dc["width"]); w > 0 && a.dispW != w {
			a.dispW = w
			changed = true
		}
		if h := asInt(dc["height"]); h > 0 && a.dispH != h {
			a.dispH = h
			changed = true
		}
		if hz := asInt(dc["refresh_hz"]); hz > 0 && a.dispHz != hz {
			a.dispHz = hz
			changed = true
		}
		if top := asStr(dc["topology"]); top != "" && a.topology != top {
			a.topology = top
			changed = true
		}
	} else if top := asStr(st["desired_topology"]); top != "" && a.topology != top {
		a.topology = top
		changed = true
	}
	if s := asStr(st["active_model"]); s != "" && a.activeModel != s {
		a.activeModel = s
		changed = true
	}
	if s := asStr(st["run_state"]); s != "" && a.runState != s {
		a.runState = s
		changed = true
	}
	if b, ok := st["lan_mcp_enabled"].(bool); ok && a.lanMCPEnabled != b {
		a.lanMCPEnabled = b
		changed = true
	}
	return changed
}

func (a *App) applyPermissionsPayload(res map[string]any) {
	arr := sliceOfMaps(res["permissions"])
	a.mu.Lock()
	defer a.mu.Unlock()
	var items []PermItem
	for _, m := range arr {
		id := firstNonEmpty(asStr(m["permission_id"]), asStr(m["perm_id"]), asStr(m["id"]))
		if id == "" {
			continue
		}
		items = append(items, PermItem{
			ID:        id,
			Label:     firstNonEmpty(asStr(m["label"]), asStr(m["tool_name"]), asStr(m["raw_tool_name"]), asStr(m["tool"]), "操作授权"),
			Summary:   firstNonEmpty(asStr(m["summary"]), asStr(m["command_preview"]), asStr(m["command"]), asStr(m["reason"])),
			Risk:      firstNonEmpty(asStr(m["risk_level"]), asStr(m["risk"]), "medium"),
			Tool:      firstNonEmpty(asStr(m["tool_name"]), asStr(m["raw_tool_name"]), asStr(m["tool"])),
			Command:   firstNonEmpty(asStr(m["command_preview"]), asStr(m["command"])),
			SessionID: asStr(m["session_id"]),
		})
	}
	a.pendingPerms = items
}

func extractMessageText(m map[string]any) (string, []ChatItem) {
	var textParts []string
	var extraTools []ChatItem

	if s := asStr(m["content"]); s != "" {
		textParts = append(textParts, s)
	} else if s := asStr(m["text"]); s != "" {
		textParts = append(textParts, s)
	}

	if blocks, ok := m["content_blocks"].([]any); ok {
		for _, blk := range blocks {
			bm, ok := blk.(map[string]any)
			if !ok {
				continue
			}
			bt := strings.ToLower(asStr(bm["type"]))
			switch bt {
			case "text", "output_text", "input_text", "":
				if t := asStr(bm["text"]); t != "" {
					textParts = append(textParts, t)
				}
			case "tool_use", "tool_call":
				tName := firstNonEmpty(asStr(bm["name"]), asStr(bm["tool_name"]), asStr(bm["tool"]), "tool")
				extraTools = append(extraTools, ChatItem{
					ID:         asStr(bm["id"]),
					Role:       "tool",
					ToolName:   tName,
					ToolStatus: firstNonEmpty(asStr(bm["status"]), "done"),
					ToolDetail: firstNonEmpty(asStr(bm["input"]), asStr(bm["arguments"]), asStr(bm["command"]), tName),
				})
			}
		}
	}

	if tcs, ok := m["tool_calls"].([]any); ok {
		for _, tc := range tcs {
			tm, ok := tc.(map[string]any)
			if !ok {
				continue
			}
			tName := firstNonEmpty(asStr(tm["name"]), asStr(tm["tool_name"]), asStr(tm["tool"]))
			if fn, ok := tm["function"].(map[string]any); ok && tName == "" {
				tName = asStr(fn["name"])
			}
			if tName == "" {
				tName = "tool"
			}
			extraTools = append(extraTools, ChatItem{
				ID:         asStr(tm["id"]),
				Role:       "tool",
				ToolName:   tName,
				ToolStatus: firstNonEmpty(asStr(tm["status"]), "done"),
				ToolDetail: firstNonEmpty(asStr(tm["command"]), asStr(tm["arguments"]), asStr(tm["summary"]), tName),
			})
		}
	}
	return strings.TrimSpace(strings.Join(textParts, "\n")), extraTools
}

func (a *App) applyMessagesPayload(res map[string]any) {
	arr := sliceOfMaps(res["messages"])
	a.mu.Lock()
	defer a.mu.Unlock()
	var items []ChatItem
	hasServerTools := false
	for _, m := range arr {
		role := firstNonEmpty(asStr(m["role"]), "assistant")
		txt, extraTools := extractMessageText(m)
		toolName := firstNonEmpty(asStr(m["tool_name"]), asStr(m["tool"]))
		if role == "tool" || toolName != "" || len(extraTools) > 0 {
			hasServerTools = true
		}
		if txt != "" || toolName != "" {
			items = append(items, ChatItem{
				ID:         firstNonEmpty(asStr(m["id"]), asStr(m["message_id"])),
				Role:       role,
				Text:       txt,
				ToolName:   toolName,
				ToolStatus: asStr(m["status"]),
				ToolDetail: firstNonEmpty(asStr(m["detail"]), asStr(m["command"]), txt),
				Timestamp:  firstNonEmpty(asStr(m["created_at"]), asStr(m["timestamp"])),
			})
		}
		items = append(items, extraTools...)
	}
	if !hasServerTools && a.toolSessionID == a.activeSessID && len(a.chatItems) > 0 {
		var savedTools []ChatItem
		for _, it := range a.chatItems {
			if it.Role == "tool" || it.ToolName != "" {
				savedTools = append(savedTools, it)
			}
		}
		if len(savedTools) > 12 {
			savedTools = savedTools[len(savedTools)-12:]
		}
		if len(savedTools) > 0 {
			if len(items) > 0 && items[len(items)-1].Role == "assistant" {
				last := items[len(items)-1]
				combined := make([]ChatItem, 0, len(items)+len(savedTools))
				combined = append(combined, items[:len(items)-1]...)
				combined = append(combined, savedTools...)
				combined = append(combined, last)
				items = combined
			} else {
				items = append(items, savedTools...)
			}
		}
	}
	a.chatItems = items
	a.chatScroll = 0
	a.chatScrollPx = 0
}

func (a *App) applyAccountsPayload(res map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if id := asStr(res["active_id"]); id != "" {
		a.activeAccID = id
	}
	if arr, ok := res["accounts"].([]any); ok {
		a.parseAccountsSliceLocked(arr)
	}
}

func (a *App) parseAccountsSliceLocked(arr []any) {
	var list []AccountItem
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		id := asStr(m["account_id"])
		if id == "" {
			continue
		}
		active, _ := m["active"].(bool)
		loggedIn, _ := m["logged_in"].(bool)
		hasKey, _ := m["has_api_key"].(bool)
		if !hasKey {
			hasKey, _ = m["has_secret"].(bool)
		}
		model := asStr(m["model"])
		baseURL := asStr(m["base_url"])
		authMode := asStr(m["auth_mode"])
		prefBind := firstNonEmpty(asStr(m["execution_binding_id"]), asStr(m["coordinator_binding_id"]))
		if bindings, ok := m["bindings"].([]any); ok {
			var chosen map[string]any
			for _, b := range bindings {
				bm, ok := b.(map[string]any)
				if !ok {
					continue
				}
				if chosen == nil {
					chosen = bm
				}
				if prefBind != "" && asStr(bm["binding_id"]) == prefBind {
					chosen = bm
					break
				}
			}
			if chosen != nil {
				model = firstNonEmpty(model, asStr(chosen["model"]))
				baseURL = firstNonEmpty(baseURL, asStr(chosen["base_url"]))
				authMode = firstNonEmpty(authMode, asStr(chosen["auth_mode"]))
				if lb, ok := chosen["logged_in"].(bool); ok {
					loggedIn = loggedIn || lb
				}
				if hb, ok := chosen["has_secret"].(bool); ok {
					hasKey = hasKey || hb
				}
			}
		}
		acc := AccountItem{
			ID:       id,
			Name:     firstNonEmpty(asStr(m["name"]), id),
			Provider: asStr(m["provider"]),
			Model:    model,
			BaseURL:  baseURL,
			LoggedIn: loggedIn,
			Active:   active || id == a.activeAccID,
			AuthMode: authMode,
			HasKey:   hasKey,
		}
		if acc.Active && acc.Model != "" {
			a.activeModel = acc.Model
		}
		list = append(list, acc)
	}
	a.accounts = list
}

func (a *App) applyControlReqs(res map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.parseControlReqsLocked(res["requests"])
}

func (a *App) parseControlReqsLocked(raw any) {
	var list []ControlRequestItem
	for _, m := range sliceOfMaps(raw) {
		id := asStr(m["request_id"])
		if id == "" {
			continue
		}
		list = append(list, ControlRequestItem{
			ID:      id,
			Client:  firstNonEmpty(asStr(m["client_id"]), asStr(m["target_id"])),
			Purpose: asStr(m["purpose"]),
			Role:    asStr(m["display_role"]),
			Status:  asStr(m["status"]),
		})
	}
	a.controlReqs = list
}

func (a *App) handleSSE(ctx context.Context, ev client.SSEEvent) {
	if ev.Data == nil {
		return
	}
	inner, _ := ev.Data["data"].(map[string]any)
	field := func(keys ...string) string {
		for _, k := range keys {
			if inner != nil {
				if s := asStr(inner[k]); s != "" {
					return s
				}
			}
			if s := asStr(ev.Data[k]); s != "" {
				return s
			}
		}
		return ""
	}
	permIDFromEvent := func() string {
		return firstNonEmpty(
			asStr(ev.Data["permission_id"]),
			asStr(inner["permission_id"]),
			asStr(ev.Data["perm_id"]),
			asStr(inner["perm_id"]),
			asStr(inner["id"]),
			asStr(ev.Data["id"]),
		)
	}
	evType := strings.ToLower(ev.Event)
	switch evType {
	case "permission.requested", "permission_requested":
		pid := permIDFromEvent()
		if pid != "" {
			item := PermItem{
				ID:        pid,
				Label:     firstNonEmpty(field("label", "tool_name", "raw_tool_name", "tool"), "操作授权"),
				Summary:   field("summary", "command_preview", "command", "reason"),
				Risk:      firstNonEmpty(field("risk_level", "risk"), "medium"),
				Tool:      field("tool_name", "raw_tool_name", "tool"),
				Command:   field("command_preview", "command"),
				SessionID: field("session_id"),
			}
			a.mu.Lock()
			found := false
			for i := range a.pendingPerms {
				if a.pendingPerms[i].ID == pid {
					a.pendingPerms[i] = item
					found = true
					break
				}
			}
			if !found {
				a.pendingPerms = append(a.pendingPerms, item)
			}
			a.dirty = true
			a.mu.Unlock()
			a.wakeBacklight()
		}
	case "permission.resolved", "permission_resolved", "permission.expired":
		pid := permIDFromEvent()
		a.mu.Lock()
		filtered := a.pendingPerms[:0]
		for _, p := range a.pendingPerms {
			if p.ID != pid {
				filtered = append(filtered, p)
			}
		}
		a.pendingPerms = filtered
		a.dirty = true
		a.mu.Unlock()
	case "run.started", "run.updated", "run.completed", "run.failed", "run.cancelled", "run_state":
		a.mu.Lock()
		if rid := field("run_id"); rid != "" {
			a.activeRunID = rid
		}
		if st := field("state"); st != "" {
			a.runState = st
		} else if evType == "run.completed" {
			a.runState = "completed"
		} else if evType == "run.failed" {
			a.runState = "failed"
		} else if evType == "run.cancelled" {
			a.runState = "cancelled"
		} else if evType == "run.started" {
			a.runState = "running"
		}
		reply := field("reply", "content", "text")
		rid := a.activeRunID
		alreadySpoken := rid != "" && a.speakingRunIDs[rid]
		if (evType == "run.completed" || a.runState == "completed") && reply != "" && !alreadySpoken {
			a.speakingRunIDs[rid] = true
			if a.voice != nil {
				go a.voice.Speak(reply)
			}
		}
		a.dirty = true
		a.mu.Unlock()
		if evType == "run.completed" || evType == "run.failed" || evType == "run.cancelled" {
			a.mu.Lock()
			a.streamingRunID = ""
			a.streamingMsgID = ""
			a.mu.Unlock()
			a.refreshMessagesForActiveSession(ctx)
		}
	case "tool.start":
		callID := firstNonEmpty(asStr(ev.Data["call_id"]), field("call_id"))
		label := firstNonEmpty(field("label", "tool_name", "raw_tool", "tool"), "工具")
		summary := firstNonEmpty(field("summary", "command"), label)
		a.mu.Lock()
		a.toolSessionID = a.activeSessID
		updated := false
		if callID != "" {
			for i := range a.chatItems {
				if a.chatItems[i].Role == "tool" && a.chatItems[i].ID == callID {
					a.chatItems[i].ToolName = label
					a.chatItems[i].ToolStatus = "执行中..."
					a.chatItems[i].ToolDetail = summary
					updated = true
					break
				}
			}
		}
		if !updated {
			a.chatItems = append(a.chatItems, ChatItem{
				ID:         firstNonEmpty(callID, fmt.Sprintf("tool_%d", time.Now().UnixNano())),
				Role:       "tool",
				ToolName:   label,
				ToolStatus: "执行中...",
				ToolDetail: summary,
			})
		}
		a.chatScroll = 0
		a.chatScrollPx = 0
		a.dirty = true
		a.mu.Unlock()
	case "tool.end":
		callID := firstNonEmpty(asStr(ev.Data["call_id"]), field("call_id"))
		label := firstNonEmpty(field("label", "tool_name", "raw_tool", "tool"), "工具")
		summary := field("summary", "command")
		output := field("output")
		durMS := asInt(ev.Data["duration_ms"])
		if durMS == 0 && inner != nil {
			durMS = asInt(inner["duration_ms"])
		}
		isErr := false
		if b, ok := ev.Data["is_error"].(bool); ok {
			isErr = b
		} else if inner != nil {
			if b, ok := inner["is_error"].(bool); ok {
				isErr = b
			} else if okVal, hasOK := inner["ok"].(bool); hasOK && !okVal {
				isErr = true
			}
		}
		statusText := "完成"
		if isErr {
			statusText = "失败"
		} else if durMS > 0 {
			statusText = fmt.Sprintf("完成 %dms", durMS)
		}
		detail := summary
		if output != "" {
			if detail != "" {
				detail += "\n" + output
			} else {
				detail = output
			}
		}
		a.mu.Lock()
		targetIdx := -1
		if callID != "" {
			for i := len(a.chatItems) - 1; i >= 0; i-- {
				if a.chatItems[i].Role == "tool" && a.chatItems[i].ID == callID {
					targetIdx = i
					break
				}
			}
		}
		if targetIdx < 0 {
			for i := len(a.chatItems) - 1; i >= 0; i-- {
				if a.chatItems[i].Role == "tool" && a.chatItems[i].ToolStatus == "执行中..." {
					targetIdx = i
					break
				}
			}
		}
		if targetIdx >= 0 {
			if label != "" {
				a.chatItems[targetIdx].ToolName = label
			}
			a.chatItems[targetIdx].ToolStatus = statusText
			if detail != "" {
				a.chatItems[targetIdx].ToolDetail = detail
			}
		} else {
			a.chatItems = append(a.chatItems, ChatItem{
				ID:         firstNonEmpty(callID, fmt.Sprintf("tool_%d", time.Now().UnixNano())),
				Role:       "tool",
				ToolName:   label,
				ToolStatus: statusText,
				ToolDetail: detail,
			})
		}
		a.chatScroll = 0
		a.chatScrollPx = 0
		a.dirty = true
		a.mu.Unlock()
	case "message.delta":
		delta := field("delta", "text")
		if delta != "" {
			rid := firstNonEmpty(asStr(ev.Data["run_id"]), field("run_id"), a.activeRunID)
			a.mu.Lock()
			targetIdx := -1
			if a.streamingMsgID != "" && (rid == "" || a.streamingRunID == rid) {
				for i := len(a.chatItems) - 1; i >= 0; i-- {
					if a.chatItems[i].Role == "assistant" && a.chatItems[i].ID == a.streamingMsgID {
						targetIdx = i
						break
					}
				}
			}
			if targetIdx < 0 {
				msgID := fmt.Sprintf("stream_%s_%d", firstNonEmpty(rid, "run"), time.Now().UnixNano())
				a.streamingRunID = rid
				a.streamingMsgID = msgID
				a.chatItems = append(a.chatItems, ChatItem{
					ID:   msgID,
					Role: "assistant",
					Text: delta,
				})
				a.chatScroll = 0
				a.chatScrollPx = 0
				a.lastStreamDirty = time.Now()
				a.dirty = true
			} else {
				a.chatItems[targetIdx].Text += delta
				if time.Since(a.lastStreamDirty) >= 120*time.Millisecond {
					a.lastStreamDirty = time.Now()
					a.chatScroll = 0
					a.chatScrollPx = 0
					a.dirty = true
				}
			}
			a.mu.Unlock()
		}
	case "message.added", "chat.message", "chat_message", "tool.called", "tool.result":
		a.refreshMessagesForActiveSession(ctx)
	case "estop.changed", "estop_changed":
		a.mu.Lock()
		if b, ok := ev.Data["active"].(bool); ok {
			a.estop = b
		} else if inner != nil {
			if b, ok := inner["active"].(bool); ok {
				a.estop = b
			} else if b, ok := inner["estop"].(bool); ok {
				a.estop = b
			}
		}
		a.dirty = true
		a.mu.Unlock()
	case "session.updated", "accounts.updated", "config.updated":
		a.refreshAllAsync(ctx)
	}
}

func (a *App) refreshMessagesForActiveSession(ctx context.Context) {
	if a.cli == nil {
		return
	}
	a.mu.Lock()
	sid := a.activeSessID
	a.mu.Unlock()
	if sid == "" {
		return
	}
	go func() {
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if msgs, err := a.cli.GetSessionMessages(c, sid); err == nil && msgs != nil {
			a.applyMessagesPayload(msgs)
			a.NotifyDirty()
		}
	}()
}

func (a *App) SubmitVoiceTranscript(ctx context.Context, transcript string) {
	txt := strings.TrimSpace(transcript)
	if txt == "" {
		return
	}
	a.mu.Lock()
	sid := a.activeSessID
	a.toolSessionID = sid
	a.chatItems = append(a.chatItems, ChatItem{
		ID:   fmt.Sprintf("voice_%d", time.Now().UnixNano()),
		Role: "user",
		Text: txt,
	})
	a.chatScroll = 0
	a.chatScrollPx = 0
	a.dirty = true
	a.mu.Unlock()
	a.NotifyDirty()

	if a.cli == nil {
		a.ShowToast("语音: " + txt)
		return
	}
	a.ShowToast("语音已发送: " + txt)
	go func() {
		c, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if _, err := a.cli.SendChat(c, sid, txt); err != nil {
			a.ShowToast("语音发送失败: " + err.Error())
		} else {
			a.refreshMessagesForActiveSession(ctx)
		}
	}()
}

// InjectTouchForTest exposes synchronous frame touch handling for headless tests.
func (a *App) InjectTouchForTest(ctx context.Context, te input.TouchEvent) {
	a.handleTouch(ctx, te)
}

func readMemInfoLine() (totalMB, availMB, selfRSSMB float64) {
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			v, _ := strconv.ParseFloat(fields[1], 64)
			if strings.HasPrefix(line, "MemTotal:") {
				totalMB = v / 1024.0
			} else if strings.HasPrefix(line, "MemAvailable:") {
				availMB = v / 1024.0
			}
		}
	}
	if raw, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					v, _ := strconv.ParseFloat(fields[1], 64)
					selfRSSMB = v / 1024.0
				}
				break
			}
		}
	}
	return totalMB, availMB, selfRSSMB
}

func fetchJournalLogs() []string {
	out, err := exec.Command("journalctl", "-u", "pinea-gateway", "-u", "pinea-ui", "-n", "28", "--no-pager", "-o", "short").Output()
	if err == nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) > 0 && lines[0] != "" {
			return lines
		}
	}
	return []string{"暂无日志或正在等待 systemd 输出..."}
}

func asStr(v any) string {
	if v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return fmt.Sprintf("%.2f", t)
	case json.Number:
		return t.String()
	default:
		return fmt.Sprintf("%v", v)
	}
}

func asInt(v any) int {
	switch t := v.(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	case string:
		n, _ := strconv.Atoi(t)
		return n
	default:
		return 0
	}
}

func sliceOfMaps(v any) []map[string]any {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(arr))
	for _, it := range arr {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
