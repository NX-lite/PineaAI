//go:build !linux

package hid

import "fmt"

func openRawHIDDevice(path string) (hidWriter, error) {
	return nil, fmt.Errorf("raw /dev/hidg* requires linux (%s)", path)
}
