//go:build linux && !arm64 && !amd64

package gud

import (
	"context"
	"os"
)

func (d *FFSDevice) runEP1AIOPump(
	_ context.Context,
	_ *os.File,
	_ chan<- ep1Chunk,
	_ chan []byte,
	_ bool,
) (bool, error) {
	return false, nil
}
