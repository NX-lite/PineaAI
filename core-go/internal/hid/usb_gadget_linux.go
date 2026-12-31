//go:build linux

package hid

import (
	"errors"
	"fmt"
	"syscall"
	"time"
)

type rawHIDDevice struct {
	path string
	fd   int
}

func openRawHIDDevice(path string) (hidWriter, error) {
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return &rawHIDDevice{path: path, fd: fd}, nil
}

func (d *rawHIDDevice) Write(report []byte) error {
	if d.fd < 0 {
		return fmt.Errorf("HID device %s is closed", d.path)
	}
	buf := report
	retries := 0
	for len(buf) > 0 {
		n, err := syscall.Write(d.fd, buf)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				retries++
				if retries > 5 {
					return err
				}
				time.Sleep(2 * time.Millisecond)
				continue
			}
			return err
		}
		if n <= 0 {
			retries++
			if retries > 5 {
				return fmt.Errorf("short write to %s", d.path)
			}
			time.Sleep(2 * time.Millisecond)
			continue
		}
		buf = buf[n:]
	}
	return nil
}

func (d *rawHIDDevice) Close() error {
	if d.fd < 0 {
		return nil
	}
	fd := d.fd
	d.fd = -1
	return syscall.Close(fd)
}
