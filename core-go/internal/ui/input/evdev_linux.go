//go:build linux

package input

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// EvdevReader reads touchscreen, GPIO key, and hot-plugged USB/BLE keyboards on Linux.
type EvdevReader struct {
	touchCh  chan TouchEvent
	buttonCh chan ButtonEvent
	keyCh    chan KeyEvent
	mapFn    func(rawX, rawY int) (int, int)

	stopCh chan struct{}
	wg     sync.WaitGroup
}

func OpenEvdev(mapFn func(rawX, rawY int) (int, int)) (*EvdevReader, error) {
	r := &EvdevReader{
		touchCh:  make(chan TouchEvent, 64),
		buttonCh: make(chan ButtonEvent, 16),
		keyCh:    make(chan KeyEvent, 64),
		mapFn:    mapFn,
		stopCh:   make(chan struct{}),
	}
	touchDev := findInputByName("hyn_ts", "/dev/input/event1")
	keyDev := findInputByName("gpio_keys", "/dev/input/event0")

	if touchDev != "" {
		r.wg.Add(1)
		go r.runTouchLoop(touchDev)
	}
	if keyDev != "" {
		r.wg.Add(1)
		go r.runButtonLoop(keyDev)
	}
	r.wg.Add(1)
	go r.runKeyboardScanner(touchDev, keyDev)
	return r, nil
}

func findInputByName(substr, fallback string) string {
	entries, err := filepath.Glob("/sys/class/input/event*/device/name")
	if err == nil {
		for _, p := range entries {
			raw, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(substr)) {
				evName := filepath.Base(filepath.Dir(filepath.Dir(p)))
				devPath := "/dev/input/" + evName
				if _, err := os.Stat(devPath); err == nil {
					return devPath
				}
			}
		}
	}
	if _, err := os.Stat(fallback); err == nil {
		return fallback
	}
	return ""
}

func (r *EvdevReader) TouchCh() <-chan TouchEvent   { return r.touchCh }
func (r *EvdevReader) ButtonCh() <-chan ButtonEvent { return r.buttonCh }
func (r *EvdevReader) KeyCh() <-chan KeyEvent       { return r.keyCh }

func (r *EvdevReader) Close() error {
	select {
	case <-r.stopCh:
	default:
		close(r.stopCh)
	}
	r.wg.Wait()
	return nil
}

func (r *EvdevReader) readEvents(devPath string, onEvent func(rawInputEvent)) {
	fd, err := syscall.Open(devPath, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer func() { _ = syscall.Close(fd) }()

	buf := make([]byte, inputEventSize*16)
	pfds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		select {
		case <-r.stopCh:
			return
		default:
		}
		ready, pErr := unix.Poll(pfds, 250)
		if pErr != nil {
			if pErr == unix.EINTR {
				continue
			}
			return
		}
		if ready == 0 {
			continue
		}
		if pfds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return
		}
		n, err := syscall.Read(fd, buf)
		if err != nil {
			if err == syscall.EAGAIN || err == syscall.EINTR {
				continue
			}
			return
		}
		for off := 0; off+inputEventSize <= n; off += inputEventSize {
			if ev, ok := decodeInputEvent(buf[off : off+inputEventSize]); ok {
				onEvent(ev)
			}
		}
	}
}

func (r *EvdevReader) runTouchLoop(devPath string) {
	defer r.wg.Done()
	st := NewMTState(r.mapFn)
	for {
		select {
		case <-r.stopCh:
			return
		default:
		}
		r.readEvents(devPath, func(ev rawInputEvent) {
			if te, ok := st.Feed(ev); ok {
				select {
				case r.touchCh <- te:
				default:
				}
			}
		})
		select {
		case <-r.stopCh:
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (r *EvdevReader) runButtonLoop(devPath string) {
	defer r.wg.Done()
	pressAt := make(map[uint16]time.Time)
	for {
		select {
		case <-r.stopCh:
			return
		default:
		}
		r.readEvents(devPath, func(ev rawInputEvent) {
			if ev.Type != evKEY {
				return
			}
			if ev.Value == keyPress {
				pressAt[ev.Code] = time.Now()
				select {
				case r.buttonCh <- ButtonEvent{Code: ev.Code, Pressed: true}:
				default:
				}
			} else if ev.Value == keyRelease {
				long := false
				if t0, ok := pressAt[ev.Code]; ok && time.Since(t0) >= 800*time.Millisecond {
					long = true
				}
				delete(pressAt, ev.Code)
				select {
				case r.buttonCh <- ButtonEvent{Code: ev.Code, Pressed: false, LongPress: long}:
				default:
				}
			}
		})
		select {
		case <-r.stopCh:
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (r *EvdevReader) runKeyboardScanner(touchDev, btnDev string) {
	defer r.wg.Done()
	active := make(map[string]struct{})
	var mu sync.Mutex
	scan := func() {
		devs, _ := filepath.Glob("/dev/input/event*")
		for _, dev := range devs {
			if dev == touchDev || dev == btnDev {
				continue
			}
			evName := filepath.Base(dev)
			nameBytes, _ := os.ReadFile("/sys/class/input/" + evName + "/device/name")
			low := strings.ToLower(string(nameBytes))
			if strings.Contains(low, "hyn_ts") || strings.Contains(low, "gpio_keys") {
				continue
			}
			mu.Lock()
			_, already := active[dev]
			if !already {
				active[dev] = struct{}{}
			}
			mu.Unlock()
			if !already {
				d := dev
				r.wg.Add(1)
				go func() {
					defer r.wg.Done()
					kbd := &KbdState{}
					r.readEvents(d, func(ev rawInputEvent) {
						if ke, ok := kbd.Feed(ev); ok {
							select {
							case r.keyCh <- ke:
							default:
							}
						}
					})
					mu.Lock()
					delete(active, d)
					mu.Unlock()
				}()
			}
		}
	}
	scan()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C:
			scan()
		}
	}
}
