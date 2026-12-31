package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"pinea-core/internal/gud"
)

func main() {
	debug.SetMemoryLimit(24 << 20)
	debug.SetGCPercent(50)

	var (
		ffsDir      = flag.String("ffs-dir", "/dev/usb-ffs/gud", "FunctionFS mount directory")
		listenAddr  = flag.String("listen", "127.0.0.1:4097", "HTTP listen address")
		width       = flag.Int("width", 1280, "Initial display width")
		height      = flag.Int("height", 720, "Initial display height")
		jpegQuality = flag.Int("jpeg-quality", 75, "JPEG output quality (1-100)")
		protocolRaw = flag.String("protocol", "auto", "USB display protocol (auto|gud|idd-bulk)")
	)
	flag.Parse()

	proto, err := gud.ParseProtocol(*protocolRaw)
	if err != nil {
		log.Printf("pinea-gud: %v", err)
		os.Exit(2)
	}

	mode := "ffs"
	fb := gud.NewFramebuffer(*width, *height, *jpegQuality, mode)
	fb.SetProtocol(string(proto))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Addr:              *listenAddr,
		Handler:           gud.NewHandler(fb),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		log.Printf("pinea-gud: listening on http://%s (mode=%s, protocol=%s, %dx%d)",
			*listenAddr, mode, fb.Status().Protocol, *width, *height)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	dev := gud.NewFFSDeviceWithProtocol(*ffsDir, fb, proto)
	go func() {
		if err := dev.Run(ctx); err != nil && ctx.Err() == nil {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
	case err := <-errCh:
		log.Printf("pinea-gud: fatal error: %v", err)
		stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
