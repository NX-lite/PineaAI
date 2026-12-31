//go:build linux && (arm64 || amd64)

package gud

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const (
	aioIOCBCmdPread uint16 = 0
	aioRingSlots           = 6
	aioSlotBufSize         = 16 * 1024 // 16 KiB = 32 x 512B (order-2 kmalloc; 96 KiB total depth)
)

// Matches Linux <linux/aio_abi.h> struct iocb on 64-bit little-endian (arm64/amd64).
type linuxIOCB struct {
	data     uint64
	key      uint32
	rwFlags  uint32
	opcode   uint16
	reqPrio  int16
	fildes   uint32
	buf      uint64
	nbytes   uint64
	offset   int64
	resv2    uint64
	flags    uint32
	resfd    uint32
}

// Matches Linux <linux/aio_abi.h> struct io_event.
type linuxIOEvent struct {
	data uint64
	obj  uint64
	res  int64
	res2 int64
}

type aioSlot struct {
	buf      []byte
	seq      uint64
	inFlight bool
}

func ioSetup(nrEvents uint32) (uintptr, error) {
	var ctxID uintptr
	_, _, errno := syscall.Syscall(syscall.SYS_IO_SETUP, uintptr(nrEvents), uintptr(unsafe.Pointer(&ctxID)), 0)
	if errno != 0 {
		return 0, errno
	}
	return ctxID, nil
}

func ioDestroy(ctxID uintptr) {
	_, _, _ = syscall.Syscall(syscall.SYS_IO_DESTROY, ctxID, 0, 0)
}

func ioSubmit(ctxID uintptr, nr int, iocbs **linuxIOCB) (int, error) {
	n, _, errno := syscall.Syscall(syscall.SYS_IO_SUBMIT, ctxID, uintptr(nr), uintptr(unsafe.Pointer(iocbs)))
	if errno != 0 {
		return int(n), errno
	}
	return int(n), nil
}

func ioGetEvents(ctxID uintptr, minNR, nr int, events *linuxIOEvent, timeout *syscall.Timespec) (int, error) {
	n, _, errno := syscall.Syscall6(
		syscall.SYS_IO_GETEVENTS,
		ctxID,
		uintptr(minNR),
		uintptr(nr),
		uintptr(unsafe.Pointer(events)),
		uintptr(unsafe.Pointer(timeout)),
		0,
	)
	if errno != 0 {
		return int(n), errno
	}
	return int(n), nil
}

// runEP1AIOPump keeps multiple bulk-OUT usb_requests queued simultaneously on
// Linux FunctionFS ep1 via kernel AIO, preventing DWC3 inter-read packet drops
// while preserving strict submission sequence order across SMP completions.
// Returns (true, nil) when AIO handled the stream or (false, err) if AIO
// could not be initialized and synchronous read fallback should be used.
func (d *FFSDevice) runEP1AIOPump(
	ctx context.Context,
	file *os.File,
	out chan<- ep1Chunk,
	pool chan []byte,
	zeroAsReset bool,
) (bool, error) {
	aioCtx, err := ioSetup(aioRingSlots * 2)
	if err != nil {
		return false, fmt.Errorf("io_setup: %w", err)
	}
	defer ioDestroy(aioCtx)

	rawConn, err := file.SyscallConn()
	if err != nil {
		return false, fmt.Errorf("syscall conn: %w", err)
	}
	var fd uintptr
	if cerr := rawConn.Control(func(f uintptr) { fd = f }); cerr != nil {
		return false, fmt.Errorf("raw fd: %w", cerr)
	}

	iocbs := make([]linuxIOCB, aioRingSlots)
	ptrs := make([]*linuxIOCB, aioRingSlots)
	slots := make([]aioSlot, aioRingSlots)
	for i := 0; i < aioRingSlots; i++ {
		slots[i].buf = make([]byte, aioSlotBufSize)
		ptrs[i] = &iocbs[i]
	}

	var completed [aioRingSlots]ep1Chunk
	var ready [aioRingSlots]bool
	var events [aioRingSlots]linuxIOEvent
	ts := syscall.Timespec{Sec: 0, Nsec: 200_000_000}

	var nextSubmitSeq uint64
	var nextDeliverSeq uint64
	inFlight := 0
	chunkLimit := aioSlotBufSize
	disabledNotified := false
	zeroBurst := 0
	isRegular := false
	if st, statErr := file.Stat(); statErr == nil && st.Mode().IsRegular() {
		isRegular = true
	}
	var fileOffset int64

	submitSlot := func(idx int) error {
		clear(slots[idx].buf[:chunkLimit])
		off := int64(0)
		if isRegular {
			off = fileOffset
		}
		iocbs[idx] = linuxIOCB{
			data:   nextSubmitSeq,
			opcode: aioIOCBCmdPread,
			fildes: uint32(fd),
			buf:    uint64(uintptr(unsafe.Pointer(&slots[idx].buf[0]))),
			nbytes: uint64(chunkLimit),
			offset: off,
		}
		slots[idx].seq = nextSubmitSeq
		_, serr := ioSubmit(aioCtx, 1, &ptrs[idx])
		if serr != nil {
			return serr
		}
		if isRegular {
			fileOffset += int64(chunkLimit)
		}
		slots[idx].inFlight = true
		nextSubmitSeq++
		inFlight++
		return nil
	}

	deliverReady := func() bool {
		for {
			ringIdx := int(nextDeliverSeq % aioRingSlots)
			if !ready[ringIdx] {
				return true
			}
			ch := completed[ringIdx]
			completed[ringIdx] = ep1Chunk{}
			ready[ringIdx] = false
			nextDeliverSeq++

			if ch.err != nil {
				if isTransientFFSError(ch.err) {
					if !d.isEnabled() {
						if !disabledNotified {
							disabledNotified = true
							select {
							case out <- ch:
							case <-ctx.Done():
								return false
							}
						}
						continue
					}
				}
				select {
				case out <- ch:
				case <-ctx.Done():
					return false
				}
				if !isTransientFFSError(ch.err) {
					return false
				}
				continue
			}

			disabledNotified = false
			if ch.n > 0 {
				select {
				case out <- ch:
				case <-ctx.Done():
					return false
				}
			}
		}
	}

	log.Printf("pinea-gud: ep1 Linux AIO pump active (slots=%d chunk=%dB)", aioRingSlots, chunkLimit)

	for {
		if ctx.Err() != nil {
			return true, nil
		}

		// When host disconnects/disables EP, drain all flushed in-flight URBs
		// cleanly, then sleep on enableCh until USB reconnects.
		if !d.isEnabled() && inFlight == 0 {
			disabledNotified = false
			zeroBurst = 0
			select {
			case <-ctx.Done():
				return true, nil
			case <-d.enableCh:
				continue
			}
		}

		if d.isEnabled() {
			for i := 0; i < aioRingSlots && (nextSubmitSeq-nextDeliverSeq) < aioRingSlots; i++ {
				if slots[i].inFlight {
					continue
				}
				if ready[int(nextSubmitSeq%aioRingSlots)] {
					break
				}
				if serr := submitSlot(i); serr != nil {
					if nextSubmitSeq == 0 && (errors.Is(serr, syscall.ENOSYS) || errors.Is(serr, syscall.EOPNOTSUPP) || errors.Is(serr, syscall.EINVAL)) {
						return false, fmt.Errorf("io_submit: %w", serr)
					}
					if errors.Is(serr, syscall.ENOMEM) && chunkLimit > ep1MinBufSize {
						chunkLimit /= 2
						if chunkLimit < ep1MinBufSize {
							chunkLimit = ep1MinBufSize
						}
						log.Printf("pinea-gud: ep1 aio io_submit ENOMEM, stepping chunk size down to %d", chunkLimit)
						continue
					}
					if isTransientFFSError(serr) {
						break
					}
					select {
					case out <- ep1Chunk{err: serr}:
					case <-ctx.Done():
					}
					return true, nil
				}
			}
		}

		if inFlight == 0 {
			if !deliverReady() {
				return true, nil
			}
			if !d.waitEnableOrDelay(ctx, 10*time.Millisecond) {
				return true, nil
			}
			continue
		}

		evCount, gerr := ioGetEvents(aioCtx, 1, aioRingSlots, &events[0], &ts)
		if gerr != nil {
			if errors.Is(gerr, syscall.EINTR) {
				continue
			}
			if ctx.Err() != nil {
				return true, nil
			}
			return true, nil
		}

		for e := 0; e < evCount; e++ {
			seq := events[e].data
			ringIdx := int(seq % aioRingSlots)
			slotIdx := -1
			for s := 0; s < aioRingSlots; s++ {
				if slots[s].inFlight && slots[s].seq == seq {
					slotIdx = s
					break
				}
			}
			if slotIdx < 0 {
				continue
			}
			slots[slotIdx].inFlight = false
			inFlight--

			res := events[e].res
			if res < 0 {
				errno := syscall.Errno(-res)
				if errors.Is(errno, syscall.ENOMEM) && chunkLimit > ep1MinBufSize {
					chunkLimit /= 2
					if chunkLimit < ep1MinBufSize {
						chunkLimit = ep1MinBufSize
					}
					log.Printf("pinea-gud: ep1 aio completion ENOMEM, stepping chunk size down to %d", chunkLimit)
				}
				completed[ringIdx] = ep1Chunk{err: errno}
				ready[ringIdx] = true
				continue
			}
			if res == 0 {
				if zeroAsReset {
					zeroBurst++
					completed[ringIdx] = ep1Chunk{err: errFFSZeroPacket}
				} else {
					completed[ringIdx] = ep1Chunk{err: io.EOF}
				}
				ready[ringIdx] = true
				continue
			}

			zeroBurst = 0
			n := int(res)
			if n > len(slots[slotIdx].buf) {
				n = len(slots[slotIdx].buf)
			}
			var copyBuf []byte
			select {
			case copyBuf = <-pool:
			default:
				copyBuf = make([]byte, ep1ReadBufSize)
			}
			copy(copyBuf[:n], slots[slotIdx].buf[:n])
			completed[ringIdx] = ep1Chunk{buf: copyBuf, n: n}
			ready[ringIdx] = true
		}

		if !deliverReady() {
			return true, nil
		}
		if zeroBurst >= 3 {
			zeroBurst = 0
			if !d.waitEnableOrDelay(ctx, 25*time.Millisecond) {
				return true, nil
			}
		}
		runtime.KeepAlive(file)
		runtime.KeepAlive(slots)
		runtime.KeepAlive(iocbs)
		runtime.KeepAlive(ptrs)
	}
}
