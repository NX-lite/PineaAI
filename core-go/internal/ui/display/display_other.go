//go:build !linux

package display

import "fmt"

// Open returns an explicit error on non-Linux hosts since framebuffer/AX_VO requires Linux.
func Open(opts Options) (Display, BoardConfig, int, error) {
	cfg := LoadBoardConfig(opts.BoardPath)
	rot := ResolveRotation(opts.RotateDeg, cfg)
	mode := opts.Mode
	if mode == "" {
		mode = "auto"
	}
	return nil, cfg, rot, fmt.Errorf("hardware display mode %q requires linux", mode)
}
