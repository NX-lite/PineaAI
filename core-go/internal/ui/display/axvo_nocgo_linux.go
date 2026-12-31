//go:build linux && !cgo

package display

import "fmt"

func axvoPrepare() error                           { return nil }
func axvoBindGraphicLayer() error                  { return nil }
func axvoClose()                                   {}
func axvoVideoInit() error                         { return fmt.Errorf("axvo video requires cgo") }
func axvoVideoBufferSlices(int) ([]byte, []byte, error) { return nil, nil, fmt.Errorf("axvo video requires cgo") }
func axvoVideoSend(int, uint64) error              { return fmt.Errorf("axvo video requires cgo") }
func axvoVideoClose()                              {}
