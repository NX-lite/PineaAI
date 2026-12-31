package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"pinea-core/internal/windisplay"
)

func main() {
	var (
		host         = flag.String("host", "", "Optional PineaCAM host IP/hostname (added ahead of 10.139.37.1, 10.139.38.1)")
		port         = flag.Int("port", windisplay.DefaultTCPPort, "PNVD TCP port")
		httpPort     = flag.Int("http-port", windisplay.DefaultHTTPPort, "PineaCAM HTTP API port")
		monitor      = flag.String("monitor", "auto-virtual", "Monitor selector: auto-virtual or numeric index (0, 1, ...)")
		listMonitors = flag.Bool("list-monitors", false, "List detected Windows monitors and exit")
		fps          = flag.Float64("fps", windisplay.DefaultFPS, "Target capture frame rate")
		quality      = flag.Int("quality", windisplay.DefaultQuality, "JPEG quality (1-100)")
		maxWidth     = flag.Int("max-width", windisplay.DefaultMaxWidth, "Maximum output width (clamped <= 4096)")
		maxHeight    = flag.Int("max-height", windisplay.DefaultMaxHeight, "Maximum output height (clamped <= 4096)")
		watch        = flag.Bool("watch", true, "Poll for PineaCAM USB-C reconnects")
		once         = flag.Bool("once", false, "Exit after first disconnect")
		noViewport   = flag.Bool("no-viewport", false, "Do not POST /api/v1/hid/viewport on connect")
		noAutoSwitch = flag.Bool("no-auto-switch", false, "Do not POST /api/v1/mode usb_display on connect")
	)
	flag.Parse()

	if err := windisplay.EnableDPIAwareness(); err != nil {
		log.Printf("pinea-win-display: dpi awareness setup warning: %v", err)
	}

	capturer, err := windisplay.NewCapturer()
	if err != nil {
		log.Fatalf("pinea-win-display: initialize capturer: %v", err)
	}
	defer func() {
		_ = capturer.Close()
	}()

	if *listMonitors {
		if err := printMonitors(capturer, *monitor); err != nil {
			log.Fatalf("pinea-win-display: %v", err)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg := windisplay.SenderConfig{
		Hosts:        windisplay.CandidateHosts(*host),
		TCPPort:      *port,
		HTTPPort:     *httpPort,
		MonitorMode:  *monitor,
		FPS:          *fps,
		Quality:      *quality,
		MaxWidth:     *maxWidth,
		MaxHeight:    *maxHeight,
		Watch:        *watch,
		Once:         *once,
		NoViewport:   *noViewport,
		NoAutoSwitch: *noAutoSwitch,
	}

	sender := windisplay.NewSender(cfg, capturer)
	if err := sender.Run(ctx); err != nil {
		log.Fatalf("pinea-win-display: %v", err)
	}
}

func printMonitors(capturer windisplay.Capturer, mode string) error {
	monitors, desktop, err := capturer.EnumMonitors()
	if err != nil {
		return fmt.Errorf("enumerate monitors: %w", err)
	}

	selected, selErr := windisplay.SelectMonitor(monitors, mode)
	fmt.Printf("Virtual Desktop: %dx%d at (%d, %d)\n", desktop.Width, desktop.Height, desktop.X, desktop.Y)
	for _, m := range monitors {
		x, y, w, h, active := windisplay.ComputeViewport(m, desktop)
		mark := " "
		if selErr == nil && m.Index == selected.Index && m.Name == selected.Name {
			mark = "*"
		}
		fmt.Printf(
			"%s [%d] %s | adapter=%q | rect=%dx%d+%d+%d | primary=%v | virtual=%v | viewport=(%.4f,%.4f,%.4f,%.4f active=%v)\n",
			mark, m.Index, m.Name, m.AdapterName, m.Width, m.Height, m.X, m.Y, m.IsPrimary, m.IsVirtual, x, y, w, h, active,
		)
	}
	return selErr
}
