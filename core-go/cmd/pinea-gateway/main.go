package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"pinea-core/internal/auth"
	"pinea-core/internal/bthid"
	"pinea-core/internal/bus"
	"pinea-core/internal/config"
	"pinea-core/internal/gateway"
	"pinea-core/internal/hid"
)

func main() {
	// Keep Go runtime RSS compact under <=25 MiB on embedded ARM64 boards.
	debug.SetMemoryLimit(20 << 20)
	debug.SetGCPercent(35)

	defDataDir := strings.TrimSpace(os.Getenv("PINEA_DATA_DIR"))
	if defDataDir == "" {
		defDataDir = "/root/.pinea/data"
	}

	var (
		listenAddr  = flag.String("listen", ":8080", "HTTP listen address")
		dataDir     = flag.String("data-dir", defDataDir, "Pinea V2 data directory")
		wsDir       = flag.String("workspace", "", "Model workspace directory (defaults to <data-dir>/workspace)")
		ffsDir      = flag.String("ffs-dir", "/dev/usb-ffs/gud", "USB FunctionFS mount directory for GUD")
		gudMode     = flag.String("gud-mode", "auto", "Video GUD mode: auto, ffs, or remote")
		gudURL      = flag.String("gud-url", "http://127.0.0.1:4097", "Remote pinea-gud HTTP fallback URL")
		freehandBin = flag.String("freehand-bin", "", "Path to freehand binary (overrides PINEA_FREEHAND_BIN)")
		voiceURL    = flag.String("voice-url", strings.TrimSpace(os.Getenv("PINEA_VOICE_SIDECAR_URL")), "Optional Option-A voice sidecar base URL")
		lanMCP      = flag.Bool("lan-mcp", false, "Allow LAN access to /mcp endpoint")
		enableBT    = flag.Bool("bt-hid", false, "Enable BlueZ BLE HoGP HID backend alongside USB Gadget")
	)
	flag.Parse()

	resolvedDataDir := strings.TrimSpace(*dataDir)
	if resolvedDataDir == "" {
		resolvedDataDir = "/root/.pinea/data"
	}
	if err := os.MkdirAll(resolvedDataDir, 0o700); err != nil {
		log.Fatalf("create data-dir %s: %v", resolvedDataDir, err)
	}
	resolvedWS := strings.TrimSpace(*wsDir)
	if resolvedWS == "" {
		resolvedWS = filepath.Join(resolvedDataDir, "workspace")
	}

	rootCtx, rootCancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer rootCancel()

	var btMgr *bthid.Manager
	if *enableBT {
		btMgr = bthid.NewManager()
		btMgr.Start(rootCtx)
		defer btMgr.Close()
	}

	hidMgr := hid.NewManager(hid.Options{BTHIDManager: btMgr})

	vMode := *gudMode
	vidSvc := gateway.NewVideoService(gateway.VideoOptions{
		Mode:      vMode,
		FFSDir:    *ffsDir,
		RemoteURL: *gudURL,
		Config:    gateway.DefaultVideoConfig(),
		OnDisconn: func() { _ = hidMgr.ResetViewport() },
	})

	eventBus := bus.New()
	authMgr, err := auth.NewManager(resolvedDataDir, eventBus, func(config.LLMConfig) {})
	if err != nil {
		log.Printf("auth manager init warning: %v", err)
	} else {
		defer authMgr.Close()
	}

	deviceMCPURL := fmt.Sprintf("http://127.0.0.1%s/mcp", normalizeListenPort(*listenAddr))
	gw := gateway.NewGatewayServer(gateway.GatewayOptions{
		DataDir:       resolvedDataDir,
		WorkspaceDir:  resolvedWS,
		FreeHandBin:   *freehandBin,
		DeviceMCPURL:  deviceMCPURL,
		Video:         vidSvc,
		HID:           hidMgr,
		BTHID:         btMgr,
		AuthMgr:       authMgr,
		VoiceSidecar:  *voiceURL,
		LanMCPEnabled: *lanMCP,
	})
	defer gw.Close()

	srv := &http.Server{
		Addr:              *listenAddr,
		Handler:           gw.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("pinea-gateway listening on %s (data=%s, video=%s, hid=%s)",
			*listenAddr, resolvedDataDir, vidSvc.CurrentSource(), hidMgr.CurrentBackend())
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http serve failed: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

func normalizeListenPort(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return addr
	}
	if idx := strings.LastIndex(addr, ":"); idx >= 0 {
		return addr[idx:]
	}
	return ":8080"
}
