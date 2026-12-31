package app

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"pinea-core/internal/ui/client"
	"pinea-core/internal/ui/display"
	"pinea-core/internal/ui/gfx"
	"pinea-core/internal/ui/input"
	"pinea-core/internal/voice"
)

type memDisplay struct {
	mu        sync.RWMutex
	latest    *image.RGBA
	backlight int
	presents  int
}

func newMemDisplay() *memDisplay { return &memDisplay{backlight: 80} }
func (m *memDisplay) Size() (int, int) { return display.LogicalW, display.LogicalH }
func (m *memDisplay) Present(frame *image.RGBA) error {
	if frame == nil {
		return nil
	}
	cp := image.NewRGBA(image.Rect(0, 0, display.LogicalW, display.LogicalH))
	copy(cp.Pix, frame.Pix)
	m.mu.Lock()
	m.latest = cp
	m.presents++
	m.mu.Unlock()
	return nil
}
func (m *memDisplay) PresentCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.presents
}
func (m *memDisplay) LatestFrame() *image.RGBA {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.latest == nil {
		return nil
	}
	cp := image.NewRGBA(m.latest.Bounds())
	copy(cp.Pix, m.latest.Pix)
	return cp
}
func (m *memDisplay) SetBacklight(percent int) error {
	if percent < 0 {
		percent = 0
	} else if percent > 100 {
		percent = 100
	}
	m.mu.Lock()
	m.backlight = percent
	m.mu.Unlock()
	return nil
}
func (m *memDisplay) Backlight() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.backlight
}
func (m *memDisplay) BackendName() string { return "mem_test" }
func (m *memDisplay) Close() error        { return nil }

type stubInputReader struct {
	touchCh  chan input.TouchEvent
	buttonCh chan input.ButtonEvent
	keyCh    chan input.KeyEvent
}

func newStubInputReader() *stubInputReader {
	return &stubInputReader{
		touchCh:  make(chan input.TouchEvent, 64),
		buttonCh: make(chan input.ButtonEvent, 16),
		keyCh:    make(chan input.KeyEvent, 64),
	}
}
func (s *stubInputReader) TouchCh() <-chan input.TouchEvent   { return s.touchCh }
func (s *stubInputReader) ButtonCh() <-chan input.ButtonEvent { return s.buttonCh }
func (s *stubInputReader) KeyCh() <-chan input.KeyEvent       { return s.keyCh }
func (s *stubInputReader) Close() error                       { return nil }
func (s *stubInputReader) InjectTouch(ev input.TouchEvent) {
	select {
	case s.touchCh <- ev:
	default:
	}
}

type stubAudioIO struct{}

func (s *stubAudioIO) CaptureStream(ctx context.Context, _ int) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	go func() {
		<-ctx.Done()
		_ = pw.Close()
	}()
	return pr, nil
}
func (s *stubAudioIO) PlayWAV(_ context.Context, _ []byte, _ float64) error { return nil }
func (s *stubAudioIO) StopPlayback()                                        {}
func (s *stubAudioIO) IsPlaying() bool                                      { return false }
func (s *stubAudioIO) InEchoTail(_ int) bool                                { return false }
func (s *stubAudioIO) Close() error                                         { return nil }

type stubASR struct{}

func (s *stubASR) Name() string                                           { return "stub_asr" }
func (s *stubASR) Close() error                                           { return nil }
func (s *stubASR) Transcribe(_ context.Context, _ []byte, _ int) (string, error) { return "test", nil }

type stubTTS struct{}

func (s *stubTTS) Name() string                                        { return "stub_tts" }
func (s *stubTTS) Close() error                                        { return nil }
func (s *stubTTS) Synthesize(_ context.Context, _ string) ([]byte, error) { return nil, nil }

func TestGatewayNestedPermissionSSEAndPolling(t *testing.T) {
	var mu sync.Mutex
	var resolvedPath string
	var resolvedBody map[string]any
	polledCh := make(chan struct{})
	var polledOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state", "/api/v1/status":
			_, _ = w.Write([]byte(`{"ok":true,"estop":false,"mode":"chat"}`))
		case "/api/v1/sessions", "/api/v1/accounts", "/api/v1/control/requests":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/v1/permissions":
			_, _ = w.Write([]byte(`{"ok":true,"permissions":[{"permission_id":"perm_bash_abc123","label":"按键","summary":"Win+R","tool_name":"key_press","command_preview":"hotkey win+r","risk_level":"medium","session_id":"sess_1"}]}`))
			polledOnce.Do(func() { close(polledCh) })
		case "/api/v1/permissions/perm_bash_abc123":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			resolvedPath = r.URL.Path
			resolvedBody = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/v1/events", "/api/v1/chat/events":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(": connected\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-polledCh:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte("event: permission.requested\ndata: {\"id\":\"e1-42\",\"type\":\"permission.requested\",\"permission_id\":\"perm_bash_xyz789\",\"data\":{\"label\":\"键鼠\",\"summary\":\"Win+R 2\",\"tool_name\":\"key_press\",\"command_preview\":\"hotkey win+r\",\"risk_level\":\"medium\"}}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()

	disp := newMemDisplay()
	fc := gfx.NewFontCache("")
	defer fc.Close()
	reader := newStubInputReader()
	cli := client.New(srv.URL)
	vp := voice.NewPipeline(voice.DefaultConfig(), &stubAudioIO{}, nil)
	vp.SetProvidersForTest(&stubASR{}, &stubTTS{})
	defer func() { _ = vp.Close() }()
	application := New(disp, fc, reader, cli, vp, display.DefaultBoardConfig())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- application.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snap := application.StateSnapshot()
		perms, _ := snap["pending_perms"].([]map[string]any)
		if len(perms) >= 2 && disp.PresentCount() > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	snap := application.StateSnapshot()
	perms, _ := snap["pending_perms"].([]map[string]any)
	if len(perms) == 0 || perms[0]["perm_id"] != "perm_bash_abc123" {
		t.Fatalf("expected polled permission_id perm_bash_abc123, got %+v", snap["pending_perms"])
	}
	if len(perms) < 2 || perms[1]["perm_id"] != "perm_bash_xyz789" {
		t.Fatalf("expected nested SSE permission_id perm_bash_xyz789 (not e1-42), got %+v", snap["pending_perms"])
	}

	// Tap perm_allow_once on rendered modal -> resolves perm_bash_abc123
	hits, _ := snap["hits"].([]map[string]any)
	var tapX, tapY int
	foundTap := false
	for _, h := range hits {
		if h["action"] == "perm_allow_once" {
			tapX, _ = h["cx"].(int)
			tapY, _ = h["cy"].(int)
			foundTap = true
			break
		}
	}
	if !foundTap {
		t.Fatalf("expected perm_allow_once hit region, got %+v", hits)
	}
	application.InjectTap(tapX, tapY)

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		rp := resolvedPath
		rb := resolvedBody
		mu.Unlock()
		if rp == "/api/v1/permissions/perm_bash_abc123" && rb != nil && rb["approved"] == true {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Fatalf("expected /api/v1/permissions/perm_bash_abc123 resolution, got path=%q body=%+v", resolvedPath, resolvedBody)
}

func TestAppAllTabsPermHIDKeyboardAndSettings(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	var lastPermBody map[string]any
	var lastHIDBody map[string]any
	var lastChatBody map[string]any
	var lastTopBody map[string]any

	// Small 160x90 JPEG frame for Tab 2
	srcImg := image.NewRGBA(image.Rect(0, 0, 160, 90))
	gfx.FillRect(srcImg, srcImg.Bounds(), gfx.AccentTeal)
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, srcImg, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()

		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/state":
			_, _ = w.Write([]byte(`{"ok":true,"active_session_id":"s1","sessions":[{"session_id":"s1","title":"默认对话"}],"accounts":[{"account_id":"a1","name":"OpenBMB","provider":"openbmb","model":"MiniCPM-V-4.7","active":true,"logged_in":true}]}`))
		case "/api/v1/status":
			_, _ = w.Write([]byte(`{"ok":true,"hid_backend":"usb_gadget","video_source":"gud","desired_topology":"clone","display_config":{"width":1920,"height":1080,"refresh_hz":60,"topology":"clone"}}`))
		case "/api/v1/permissions":
			_, _ = w.Write([]byte(`{"ok":true,"permissions":[]}`))
		case "/api/v1/config/voice":
			_, _ = w.Write([]byte(`{"ok":true,"config":{"asr_provider":"sensevoice_npu","tts_provider":"melotts_npu","trigger":"ptt","auto_tts_reply":true}}`))
		case "/api/v1/sessions/s1/messages":
			_, _ = w.Write([]byte(`{"ok":true,"messages":[{"id":"m1","role":"user","content":"截图看下"},{"id":"m2","role":"tool","tool_name":"capture_screen","status":"ok"}]}`))
		case "/api/v1/permissions/perm_99":
			mu.Lock()
			lastPermBody = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/v1/video/snapshot":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("X-Frame-Width", "1280")
			w.Header().Set("X-Frame-Height", "720")
			_, _ = w.Write(jpgBuf.Bytes())
		case "/api/v1/hid/action":
			mu.Lock()
			lastHIDBody = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/v1/video/topology":
			mu.Lock()
			lastTopBody = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/v1/chat/send":
			mu.Lock()
			lastChatBody = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"run_id":"run_x"}`))
		case "/api/v1/accounts":
			_, _ = w.Write([]byte(`{"ok":true,"active_id":"a1","accounts":[{"account_id":"a1","name":"OpenBMB","provider":"openbmb","model":"MiniCPM-V-4.7","active":true,"logged_in":true}]}`))
		case "/api/v1/system/network":
			_, _ = w.Write([]byte(`{"ok":true,"ip":"192.0.2.10"}`))
		case "/api/v1/system/diagnostics":
			_, _ = w.Write([]byte(`{"ok":true,"memory_mb":19.5}`))
		case "/api/v1/chat/events":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(": connected\n\nevent: permission.requested\ndata: {\"perm_id\":\"perm_99\",\"label\":\"点击桌面\",\"risk\":\"high\",\"summary\":\"点击位置 (0.5,0.5)\"}\n\n"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()

	disp := newMemDisplay()
	fc := gfx.NewFontCache("")
	defer fc.Close()
	reader := newStubInputReader()
	cli := client.New(srv.URL)
	vp := voice.NewPipeline(voice.DefaultConfig(), &stubAudioIO{}, nil)
	vp.SetProvidersForTest(&stubASR{}, &stubTTS{})
	defer func() { _ = vp.Close() }()

	application := New(disp, fc, reader, cli, vp, display.DefaultBoardConfig())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- application.Run(ctx) }()

	// Wait until initial frame + SSE permission_requested arrives
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		application.mu.Lock()
		nPerms := len(application.pendingPerms)
		application.mu.Unlock()
		if nPerms == 1 && disp.PresentCount() > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Tap "允许一次" on Permission Modal (first of 3 bottom modal buttons)
	_, hits := application.RenderFrame()
	var allowHit *gfx.HitRegion
	for i := range hits {
		if hits[i].Action == "perm_allow_once" {
			allowHit = &hits[i]
			break
		}
	}
	if allowHit == nil {
		t.Fatal("expected perm_allow_once HitRegion on Permission Modal")
	}
	cx := (allowHit.Rect.Min.X + allowHit.Rect.Max.X) / 2
	cy := (allowHit.Rect.Min.Y + allowHit.Rect.Max.Y) / 2
	reader.InjectTouch(input.TouchEvent{X: cx, Y: cy, Pressed: true, JustPressed: true})

	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	pb := lastPermBody
	mu.Unlock()
	if pb == nil || pb["approved"] != true || pb["scope"] != "once" {
		t.Fatalf("unexpected permission resolution payload: %+v", pb)
	}

	// Switch to Tab 2 (Remote), trigger video snapshot render, click center preview -> HID click
	reader.InjectTouch(input.TouchEvent{X: 240, Y: 455, Pressed: true, JustPressed: true})
	time.Sleep(300 * time.Millisecond)
	reader.InjectTouch(input.TouchEvent{X: 320, Y: 240, Pressed: true, JustPressed: true})
	time.Sleep(120 * time.Millisecond)
	mu.Lock()
	hb := lastHIDBody
	mu.Unlock()
	if hb == nil || hb["action"] != "click" {
		t.Fatalf("expected HID click payload from Tab 2 touch, got %+v", hb)
	}

	// Open screen modal & switch topology to extend
	_, hits2 := application.RenderFrame()
	for _, h := range hits2 {
		if h.Action == "open_remote_screen" {
			reader.InjectTouch(input.TouchEvent{X: h.Rect.Min.X + 5, Y: h.Rect.Min.Y + 5, Pressed: true, JustPressed: true})
			break
		}
	}
	time.Sleep(80 * time.Millisecond)
	_, hits3 := application.RenderFrame()
	for _, h := range hits3 {
		if h.Action == "set_topology" && h.Arg == "extend" {
			reader.InjectTouch(input.TouchEvent{X: h.Rect.Min.X + 5, Y: h.Rect.Min.Y + 5, Pressed: true, JustPressed: true})
			break
		}
	}
	time.Sleep(120 * time.Millisecond)
	mu.Lock()
	tb := lastTopBody
	mu.Unlock()
	if tb == nil || tb["topology"] != "extend" {
		t.Fatalf("expected extend topology payload, got %+v", tb)
	}

	// Switch to Tab 3 (Keyboard), switch to phrases, tap first phrase -> chat send
	reader.InjectTouch(input.TouchEvent{X: 400, Y: 455, Pressed: true, JustPressed: true})
	time.Sleep(80 * time.Millisecond)
	_, hits4 := application.RenderFrame()
	for _, h := range hits4 {
		if h.Action == "kbd_mode" && h.Arg == "phrases" {
			reader.InjectTouch(input.TouchEvent{X: h.Rect.Min.X + 5, Y: h.Rect.Min.Y + 5, Pressed: true, JustPressed: true})
			break
		}
	}
	time.Sleep(80 * time.Millisecond)
	_, hits5 := application.RenderFrame()
	for _, h := range hits5 {
		if h.Action == "kbd_phrase" {
			reader.InjectTouch(input.TouchEvent{X: h.Rect.Min.X + 5, Y: h.Rect.Min.Y + 5, Pressed: true, JustPressed: true})
			break
		}
	}
	time.Sleep(120 * time.Millisecond)
	mu.Lock()
	cb := lastChatBody
	mu.Unlock()
	if cb == nil || cb["text"] == "" {
		t.Fatalf("expected phrase sent to /api/v1/chat/send, got %+v", cb)
	}

	// Switch to Tab 4 (Settings), cycle through network & system & backlight down
	reader.InjectTouch(input.TouchEvent{X: 560, Y: 455, Pressed: true, JustPressed: true})
	time.Sleep(100 * time.Millisecond)
	for _, sub := range []string{"agent", "voice", "network", "system"} {
		_, sh := application.RenderFrame()
		for _, h := range sh {
			if h.Action == "settings_subtab" && h.Arg == sub {
				reader.InjectTouch(input.TouchEvent{X: h.Rect.Min.X + 5, Y: h.Rect.Min.Y + 5, Pressed: true, JustPressed: true})
				break
			}
		}
		time.Sleep(60 * time.Millisecond)
	}

	_, sysh := application.RenderFrame()
	prevBL := disp.Backlight()
	for _, h := range sysh {
		if h.Action == "backlight_down" {
			reader.InjectTouch(input.TouchEvent{X: h.Rect.Min.X + 5, Y: h.Rect.Min.Y + 5, Pressed: true, JustPressed: true})
			break
		}
	}
	time.Sleep(60 * time.Millisecond)
	if disp.Backlight() >= prevBL {
		t.Fatalf("expected backlight decrease from %d, got %d", prevBL, disp.Backlight())
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("app Run exited with err: %v", err)
	}
}

func TestUIControlHTTPStateTouchAndScreenshot(t *testing.T) {
	disp := newMemDisplay()
	fc := gfx.NewFontCache("")
	defer fc.Close()
	reader := newStubInputReader()
	vp := voice.NewPipeline(voice.DefaultConfig(), &stubAudioIO{}, nil)
	vp.SetProvidersForTest(&stubASR{}, &stubTTS{})
	defer func() { _ = vp.Close() }()

	application := New(disp, fc, reader, nil, vp, display.DefaultBoardConfig())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- application.Run(ctx) }()

	time.Sleep(60 * time.Millisecond)

	uiSrv := httptest.NewServer(UIControlHandler(application))
	defer uiSrv.Close()

	// 1. State check
	r1, err := http.Get(uiSrv.URL + "/api/v1/ui/state")
	if err != nil || r1.StatusCode != 200 {
		t.Fatalf("ui state err=%v resp=%v", err, r1)
	}
	var st1 map[string]any
	_ = json.NewDecoder(r1.Body).Decode(&st1)
	_ = r1.Body.Close()
	if int(st1["active_tab"].(float64)) != 0 {
		t.Fatalf("expected active_tab 0, got %v", st1["active_tab"])
	}

	// 2. Tap Tab 4 (x=560, y=455) via HTTP POST /api/v1/ui/touch
	r2, err := http.Post(uiSrv.URL+"/api/v1/ui/touch", "application/json", bytes.NewReader([]byte(`{"x":560,"y":455,"tap":true}`)))
	if err != nil || r2.StatusCode != 200 {
		t.Fatalf("ui touch err=%v", err)
	}
	var st2 map[string]any
	_ = json.NewDecoder(r2.Body).Decode(&st2)
	_ = r2.Body.Close()
	if int(st2["active_tab"].(float64)) != 3 {
		t.Fatalf("expected active_tab 3 after tap, got %v", st2["active_tab"])
	}

	// 3. Screenshot PNG check
	r3, err := http.Get(uiSrv.URL + "/api/v1/ui/screenshot.png")
	if err != nil || r3.StatusCode != 200 {
		t.Fatalf("ui screenshot err=%v", err)
	}
	var pngBuf bytes.Buffer
	_, _ = pngBuf.ReadFrom(r3.Body)
	_ = r3.Body.Close()
	if !bytes.HasPrefix(pngBuf.Bytes(), []byte{0x89, 0x50, 0x4e, 0x47}) {
		t.Fatalf("expected PNG header, got %x", pngBuf.Bytes()[:min(8, pngBuf.Len())])
	}

	cancel()
	<-done
}

func TestDynamicContentBoundsScrollingAndPagination(t *testing.T) {
	disp := newMemDisplay()
	fc := gfx.NewFontCache("")
	defer fc.Close()
	reader := newStubInputReader()
	vp := voice.NewPipeline(voice.DefaultConfig(), &stubAudioIO{}, nil)
	vp.SetProvidersForTest(&stubASR{}, &stubTTS{})
	defer func() { _ = vp.Close() }()

	application := New(disp, fc, reader, nil, vp, display.DefaultBoardConfig())

	// Populate long chat messages, 6 accounts, 7 sessions, and long permission/log text.
	application.mu.Lock()
	application.chatItems = []ChatItem{
		{ID: "c1", Role: "user", Text: "请打开浏览器访问 https://very-long-domain-example.com/path/with/many/segments/1234567890 并帮我截图检查桌面状态。"},
		{ID: "c2", Role: "assistant", Text: "第一行：这是一段超长中文和English混排的多行响应内容，用于测试动态聊天框在640x480屏幕下的严格边界裁剪与像素级滚动条能力。\n第二行：不会超出气泡边框。\n第三行：不会超行看不见。\n第四行：继续输出详细信息 0123456789-ABCDEFGHIJKLMNOPQRSTUVWXYZ。\n第五行：结束总结。"},
		{ID: "c3", Role: "tool", ToolName: "capture_screen", ToolStatus: "ok", ToolDetail: "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\nline9\nline10\nline11\nline12"},
	}
	for i := 0; i < 6; i++ {
		application.accounts = append(application.accounts, AccountItem{
			ID: "acc_" + string(rune('1'+i)), Name: "LongAccountName-" + string(rune('A'+i)),
			Provider: "openai", Model: "gpt-4.1-mini-super-long-model-name",
		})
	}
	for i := 0; i < 7; i++ {
		application.sessions = append(application.sessions, SessionInfo{
			ID: "sess_" + string(rune('1'+i)), Title: "测试会话-" + string(rune('A'+i)),
		})
	}
	application.logLines = []string{
		"Dec 27 18:40:01 maixcam2 pinea-ui: very long systemd log message with parameters key=value another_long_token=1234567890abcdef",
		"Dec 27 18:40:02 maixcam2 pinea-gateway: normal line 2",
	}
	application.mu.Unlock()

	// 1. Render Tab 1 voice chat and confirm zero text pixels leak into side margin (x < 10 or x >= ScreenW-10)
	img, hits := application.RenderFrame()
	for y := gfx.ContentY + 46; y < gfx.ScreenH-gfx.BottomBarH-56; y++ {
		for _, x := range []int{0, 1, 2, 8, gfx.ScreenW - 9, gfx.ScreenW - 2, gfx.ScreenW - 1} {
			c := img.RGBAAt(x, y)
			if c != gfx.BGPrimary {
				t.Fatalf("chat viewport leaked outside border at (%d,%d): %+v", x, y, c)
			}
		}
	}
	// Verify user/assistant bubble is clickable to view full text + scroll up works
	if !application.dispatchVoiceHit(context.Background(), gfx.HitRegion{Action: "chat_scroll_up"}) {
		t.Fatal("chat_scroll_up failed")
	}
	_ = hits

	// 2. Render Tab 4 accounts pagination & logs modal
	application.mu.Lock()
	application.activeTab = TabSettings
	application.settingsSubtab = "accounts"
	application.mu.Unlock()
	_, accHits := application.RenderFrame()
	hasNext := false
	for _, h := range accHits {
		if h.Action == "acc_next_page" {
			hasNext = true
			application.dispatchSettingsHit(context.Background(), h)
			break
		}
	}
	if !hasNext {
		t.Fatal("expected acc_next_page hit region with 6 accounts")
	}

	application.mu.Lock()
	application.activeModal = "logs"
	application.mu.Unlock()
	_, logHits := application.RenderFrame()
	foundClose := false
	for _, h := range logHits {
		if h.Action == "close_modal" {
			foundClose = true
			break
		}
	}
	if !foundClose {
		t.Fatal("expected close_modal in logs modal")
	}

	// 3. Long Toast below TopBar never paints into TopBar E-Stop (y < TopBarH)
	application.ShowToast("识别失败: 超长错误提示信息测试 0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	imgToast, _ := application.RenderFrame()
	// Ensure TopBar E-Stop area at y=24, x=560 is untouched by Toast
	if imgToast.RGBAAt(560, 24) == gfx.BGElevated {
		t.Fatalf("toast overlapped TopBar E-Stop area")
	}
}

func TestASRProviderOrderAndPTTAutoSync(t *testing.T) {
	for _, p := range asrProviderOrder {
		if p == "openbmb" {
			t.Fatalf("openbmb must not be in asrProviderOrder: %v", asrProviderOrder)
		}
	}
	if len(asrProviderOrder) != 2 || asrProviderOrder[0] != "sensevoice_npu" || asrProviderOrder[1] != "openai" {
		t.Fatalf("unexpected asrProviderOrder: %v", asrProviderOrder)
	}

	disp := newMemDisplay()
	fc := gfx.NewFontCache("")
	defer fc.Close()
	reader := newStubInputReader()
	vp := voice.NewPipeline(voice.DefaultConfig(), &stubAudioIO{}, nil)
	vp.SetProvidersForTest(&stubASR{}, &stubTTS{})
	defer func() { _ = vp.Close() }()

	application := New(disp, fc, reader, nil, vp, display.DefaultBoardConfig())

	// Simulate pttHeld=true when pipeline has already auto-stopped (!IsListening)
	application.mu.Lock()
	application.activeTab = TabVoice
	application.pttHeld = true
	application.mu.Unlock()

	_, _ = application.RenderFrame()

	application.mu.Lock()
	stillHeld := application.pttHeld
	application.mu.Unlock()
	if stillHeld {
		t.Fatal("expected RenderFrame to auto-sync pttHeld=false when pipeline is not listening")
	}
}

func TestSSEToolProgressAndTouchCoalescing(t *testing.T) {
	disp := newMemDisplay()
	fc := gfx.NewFontCache("")
	defer fc.Close()
	reader := newStubInputReader()
	vp := voice.NewPipeline(voice.DefaultConfig(), &stubAudioIO{}, nil)
	vp.SetProvidersForTest(&stubASR{}, &stubTTS{})
	defer func() { _ = vp.Close() }()

	application := New(disp, fc, reader, nil, vp, display.DefaultBoardConfig())

	// 1. Verify SSE tool.start -> tool.end -> message.delta update chatItems
	application.handleSSE(context.Background(), client.SSEEvent{
		Event: "tool.start",
		Data: map[string]any{
			"call_id": "call_1",
			"data": map[string]any{
				"label":   "截屏",
				"summary": "截取当前电脑屏幕",
			},
		},
	})
	application.handleSSE(context.Background(), client.SSEEvent{
		Event: "tool.end",
		Data: map[string]any{
			"call_id": "call_1",
			"data": map[string]any{
				"label":       "截屏",
				"summary":     "截取当前电脑屏幕",
				"duration_ms": 21.0,
				"ok":          true,
				"output":      "Captured 1280x720",
			},
		},
	})
	application.handleSSE(context.Background(), client.SSEEvent{
		Event: "message.delta",
		Data: map[string]any{
			"run_id": "run_1",
			"data":   map[string]any{"delta": "已看到"},
		},
	})
	application.handleSSE(context.Background(), client.SSEEvent{
		Event: "message.delta",
		Data: map[string]any{
			"run_id": "run_1",
			"data":   map[string]any{"delta": "桌面窗口"},
		},
	})

	application.mu.Lock()
	items := append([]ChatItem(nil), application.chatItems...)
	application.mu.Unlock()
	if len(items) != 2 {
		t.Fatalf("expected 2 chatItems (tool + streaming assistant), got %d: %+v", len(items), items)
	}
	if items[0].Role != "tool" || items[0].ToolName != "截屏" || items[0].ToolStatus != "完成 21ms" {
		t.Fatalf("unexpected tool ChatItem: %+v", items[0])
	}
	if items[1].Role != "assistant" || items[1].Text != "已看到桌面窗口" {
		t.Fatalf("unexpected streaming assistant ChatItem: %+v", items[1])
	}

	// 2. Verify touch coalescing preserves JustReleased even with buffered drag moves ahead of it
	application.mu.Lock()
	application.pttHeld = true
	application.mu.Unlock()
	ch := make(chan input.TouchEvent, 8)
	ch <- input.TouchEvent{X: 120, Y: 400, Pressed: true}
	ch <- input.TouchEvent{X: 130, Y: 400, Pressed: true}
	ch <- input.TouchEvent{X: 135, Y: 400, Pressed: false, JustReleased: true}
	immediate := application.drainAndHandleTouch(context.Background(), input.TouchEvent{X: 110, Y: 400, Pressed: true}, ch)
	if !immediate {
		t.Fatal("expected immediate=true when JustReleased was drained")
	}
	application.mu.Lock()
	heldAfter := application.pttHeld
	application.mu.Unlock()
	if heldAfter {
		t.Fatal("expected pttHeld=false immediately after coalesced JustReleased")
	}

	// 3. Tool cards preserve readable summary on 2-line render and survive applyMessagesPayload on same session.
	application.handleSSE(context.Background(), client.SSEEvent{
		Event: "tool.start",
		Data: map[string]any{
			"call_id": "call_seq_1",
			"data": map[string]any{
				"label":   "连贯键鼠操作",
				"summary": `连贯执行 3 步: Ctrl+L -> 输入"https://cn.bing.com/search?q=老年人的生活方式" -> 回车`,
			},
		},
	})
	application.mu.Lock()
	application.activeSessID = "sess_keep"
	application.toolSessionID = "sess_keep"
	application.mu.Unlock()
	application.applyMessagesPayload(map[string]any{
		"messages": []any{
			map[string]any{"message_id": "u1", "role": "user", "content": "搜索"},
			map[string]any{"message_id": "a1", "role": "assistant", "content": "已完成搜索"},
		},
	})
	application.mu.Lock()
	kept := append([]ChatItem(nil), application.chatItems...)
	application.mu.Unlock()
	hasToolKept := false
	for _, it := range kept {
		if it.Role == "tool" && strings.Contains(it.ToolDetail, "老年人的生活方式") {
			hasToolKept = true
		}
	}
	if !hasToolKept {
		t.Fatalf("expected tool card preserved across applyMessagesPayload, got %+v", kept)
	}
}
