package main

import (
	"context"
	"flag"
	"fmt"
	"image"
	"image/color"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"pinea-core/internal/ui/app"
	"pinea-core/internal/ui/client"
	"pinea-core/internal/ui/display"
	"pinea-core/internal/ui/gfx"
	"pinea-core/internal/ui/input"
	"pinea-core/internal/voice"
)

func parseRotate(s string) int {
	switch s {
	case "0":
		return 0
	case "90":
		return 90
	case "180":
		return 180
	case "270":
		return 270
	default:
		return -1
	}
}

func loadVoiceYAMLConfig(path string) voice.Config {
	cfg := voice.DefaultConfig()
	if strings.TrimSpace(path) == "" {
		path = "/root/.pinea/pinea-agent.yaml"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	var doc struct {
		LLM struct {
			BaseURL string `yaml:"base_url"`
			APIKey  string `yaml:"api_key"`
		} `yaml:"llm"`
		Voice struct {
			ASRProvider string  `yaml:"asr_provider"`
			ASRBaseURL  string  `yaml:"asr_base_url"`
			ASRAPIKey   string  `yaml:"asr_api_key"`
			ASRModel    string  `yaml:"asr_model"`
			TTSProvider string  `yaml:"tts_provider"`
			TTSBaseURL  string  `yaml:"tts_base_url"`
			TTSAPIKey   string  `yaml:"tts_api_key"`
			TTSModel    string  `yaml:"tts_model"`
			TTSVoice    string  `yaml:"tts_voice"`
			Trigger     string  `yaml:"trigger"`
			EchoTailMs  int     `yaml:"echo_tail_ms"`
			Volume      float64 `yaml:"volume"`
		} `yaml:"voice"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return cfg
	}
	if doc.Voice.ASRProvider != "" {
		cfg.ASRProvider = doc.Voice.ASRProvider
	}
	if doc.Voice.ASRBaseURL != "" {
		cfg.ASRBaseURL = os.ExpandEnv(doc.Voice.ASRBaseURL)
	} else if doc.LLM.BaseURL != "" {
		cfg.ASRBaseURL = os.ExpandEnv(doc.LLM.BaseURL)
	}
	if doc.Voice.ASRAPIKey != "" {
		cfg.ASRAPIKey = os.ExpandEnv(doc.Voice.ASRAPIKey)
	} else if doc.LLM.APIKey != "" {
		cfg.ASRAPIKey = os.ExpandEnv(doc.LLM.APIKey)
	}
	if doc.Voice.ASRModel != "" {
		cfg.ASRModel = doc.Voice.ASRModel
	}
	if doc.Voice.TTSProvider != "" {
		cfg.TTSProvider = doc.Voice.TTSProvider
	}
	if doc.Voice.TTSBaseURL != "" {
		cfg.TTSBaseURL = os.ExpandEnv(doc.Voice.TTSBaseURL)
	} else if doc.LLM.BaseURL != "" {
		cfg.TTSBaseURL = os.ExpandEnv(doc.LLM.BaseURL)
	}
	if doc.Voice.TTSAPIKey != "" {
		cfg.TTSAPIKey = os.ExpandEnv(doc.Voice.TTSAPIKey)
	} else if doc.LLM.APIKey != "" {
		cfg.TTSAPIKey = os.ExpandEnv(doc.LLM.APIKey)
	}
	if doc.Voice.TTSModel != "" {
		cfg.TTSModel = doc.Voice.TTSModel
	}
	if doc.Voice.TTSVoice != "" {
		cfg.TTSVoice = doc.Voice.TTSVoice
	}
	if doc.Voice.Trigger != "" {
		cfg.Trigger = doc.Voice.Trigger
	}
	if doc.Voice.EchoTailMs > 0 {
		cfg.EchoTailMs = doc.Voice.EchoTailMs
	}
	if doc.Voice.Volume > 0 {
		cfg.Volume = doc.Voice.Volume
	}
	return cfg
}

func drawProbeFrame(fc *gfx.FontCache, x, y int, pressed bool) *image.RGBA {
	img := gfx.NewCanvas()
	bars := []color.RGBA{
		gfx.BGPrimary,
		gfx.AccentTeal,
		gfx.AccentBlue,
		gfx.AccentAmber,
		gfx.DangerRed,
		gfx.AccentGreen,
	}
	barW := display.LogicalW / len(bars)
	for i, c := range bars {
		gfx.FillRect(img, image.Rect(i*barW, 0, (i+1)*barW, 70), c)
	}
	gfx.FillRoundedRect(img, image.Rect(40, 90, 600, 390), 14, gfx.BGSurface, &gfx.AccentTeal, 2)
	fc.DrawCenteredText(img, image.Rect(40, 120, 600, 190), "松果AI Go 原生显示驱动测试 (AX_VO+FB0)", 24, gfx.TextPrimary)
	fc.DrawCenteredText(img, image.Rect(40, 200, 600, 260), fmt.Sprintf("分辨率: 640×480  字体: %s", fc.FontPath()), 16, gfx.AccentCyan)
	fc.DrawCenteredText(img, image.Rect(40, 270, 600, 330), fmt.Sprintf("触控坐标: (%d, %d) 按下=%v", x, y, pressed), 18, gfx.AccentAmber)

	gfx.FillRect(img, image.Rect(8, 8, 44, 44), gfx.AccentGreen)
	gfx.FillRect(img, image.Rect(display.LogicalW-44, 8, display.LogicalW-8, 44), gfx.DangerRed)
	gfx.FillRect(img, image.Rect(8, display.LogicalH-44, 44, display.LogicalH-8), gfx.AccentBlue)
	gfx.FillRect(img, image.Rect(display.LogicalW-44, display.LogicalH-44, display.LogicalW-8, display.LogicalH-8), gfx.AccentAmber)

	if pressed {
		gfx.FillCircle(img, x, y, 16, gfx.White)
		gfx.FillCircle(img, x, y, 10, gfx.DangerRed)
	}
	return img
}

func main() {
	debug.SetMemoryLimit(24 << 20)
	debug.SetGCPercent(60)

	var (
		gatewayURL  = flag.String("gateway-url", "http://127.0.0.1:8080", "pinea-gateway base HTTP URL")
		voiceListen = flag.String("voice-listen", "127.0.0.1:8085", "Local Voice HTTP server listen address")
		cfgPath     = flag.String("config", "/root/.pinea/pinea-agent.yaml", "Path to pinea-agent.yaml")
		dataDir     = flag.String("data-dir", "/root/.pinea/data", "Pinea V2 data directory")
		displayMode = flag.String("display", "auto", "Display mode: auto, axvo, drm, fb0")
		rotateStr   = flag.String("rotate", "auto", "Rotation: auto, 0, 90, 180, 270")
		fontPath    = flag.String("font", "", "Path to TTF/OTF font file")
		probe       = flag.Bool("probe", false, "Run hardware display/touch Stage-0 probe")
		probeSec    = flag.Int("probe-sec", 5, "Duration in seconds for --probe")
	)
	flag.Parse()
	_ = dataDir

	disp, cfg, rot, err := display.Open(display.Options{
		Mode:      *displayMode,
		RotateDeg: parseRotate(*rotateStr),
	})
	if err != nil {
		log.Fatalf("display open failed: %v", err)
	}
	defer func() { _ = disp.Close() }()

	fc := gfx.NewFontCache(*fontPath)
	defer fc.Close()

	log.Printf("pinea-ui initialized: backend=%s rot=%d disp_flip=%v disp_mirror=%v touch_mirror=%v max_bl=%d font=%s",
		disp.BackendName(), rot, cfg.DispFlip, display.ResolveDisplayMirror(false, cfg), cfg.DispMirror, cfg.MaxBacklightPct, fc.FontPath())

	// TouchScreen_MaixCam2::_read uses rot=90, mirror=cfg.DispMirror (without disp_flip).
	reader, rErr := input.OpenEvdev(func(rx, ry int) (int, int) {
		return display.PhysicalToLogical(rx, ry, rot, cfg.DispMirror)
	})
	if rErr != nil {
		log.Printf("evdev input warning (touch/keys disabled until device available): %v", rErr)
	}
	if reader != nil {
		defer func() { _ = reader.Close() }()
	}

	if *probe {
		if err := disp.Present(drawProbeFrame(fc, 320, 240, false)); err != nil {
			log.Fatalf("probe present failed: %v", err)
		}
		sigCh := make(chan os.Signal, 2)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		timer := time.NewTimer(time.Duration(*probeSec) * time.Second)
		defer timer.Stop()
		var touchCh <-chan input.TouchEvent
		if reader != nil {
			touchCh = reader.TouchCh()
		}
		for {
			select {
			case <-timer.C:
				fmt.Println("PROBE_OK")
				return
			case <-sigCh:
				return
			case te := <-touchCh:
				log.Printf("touch raw=(%d,%d) -> logical=(%d,%d) pressed=%v", te.RawX, te.RawY, te.X, te.Y, te.Pressed)
				_ = disp.Present(drawProbeFrame(fc, te.X, te.Y, te.Pressed))
			}
		}
	}

	gwCli := client.New(*gatewayURL)
	vCfg := loadVoiceYAMLConfig(*cfgPath)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	var application *app.App
	vp := voice.NewPipeline(vCfg, nil, func(transcript string) {
		if application != nil {
			application.SubmitVoiceTranscript(ctx, transcript)
			return
		}
		if strings.TrimSpace(transcript) == "" || gwCli == nil {
			return
		}
		c, cCancel := context.WithTimeout(ctx, 12*time.Second)
		defer cCancel()
		_, _ = gwCli.SendChat(c, "", transcript)
	})
	vp.SetErrorCallback(func(err error) {
		if application != nil && err != nil {
			application.ShowToast("语音错误: " + err.Error())
		}
	})
	defer func() { _ = vp.Close() }()

	application = app.New(disp, fc, reader, gwCli, vp, cfg)

	var voiceSrv *http.Server
	if strings.TrimSpace(*voiceListen) != "" {
		mux := http.NewServeMux()
		mux.Handle("/api/v1/voice/", voice.Handler(vp))
		application.RegisterHTTPHandlers(mux)
		voiceSrv = &http.Server{
			Addr:              *voiceListen,
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			log.Printf("pinea-ui local voice/ui server listening on %s", *voiceListen)
			if err := voiceSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Printf("voice server error: %v", err)
			}
		}()
		defer func() {
			shCtx, shCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer shCancel()
			_ = voiceSrv.Shutdown(shCtx)
		}()
	}

	if err := application.Run(ctx); err != nil {
		log.Fatalf("pinea-ui runtime error: %v", err)
	}
}
