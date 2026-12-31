//go:build !linux

package input

import "errors"

// OpenEvdev requires Linux input event devices.
func OpenEvdev(_ func(rawX, rawY int) (int, int)) (Reader, error) {
	return nil, errors.New("evdev input requires linux")
}
