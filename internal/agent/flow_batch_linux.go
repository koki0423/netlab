//go:build linux

package agent

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

const flowBatchSize = 64
const flowHeaderSize = 256

// flowBatch retains only short headers and is owned by the capture goroutine.
// All pointers passed to recvmmsg refer to fields of this live Go object.
type flowBatch struct {
	messages  [flowBatchSize]unix.Mmsghdr
	vectors   [flowBatchSize]unix.Iovec
	addresses [flowBatchSize]unix.RawSockaddrLinklayer
	buffers   [flowBatchSize][flowHeaderSize]byte
	fallback  bool
	call      func(int, []unix.Mmsghdr) (int, error)
}

func newFlowBatch() *flowBatch {
	b := &flowBatch{call: recvmmsgFlow}
	for i := range b.messages {
		b.vectors[i].Base = &b.buffers[i][0]
		b.vectors[i].SetLen(flowHeaderSize)
		b.messages[i].Hdr.Name = (*byte)(unsafe.Pointer(&b.addresses[i]))
		b.messages[i].Hdr.Iov = &b.vectors[i]
		b.messages[i].Hdr.SetIovlen(1)
	}
	return b
}

func recvmmsgFlow(fd int, messages []unix.Mmsghdr) (int, error) {
	count, _, errno := unix.Syscall6(unix.SYS_RECVMMSG, uintptr(fd), uintptr(unsafe.Pointer(&messages[0])), uintptr(len(messages)), uintptr(unix.MSG_DONTWAIT|unix.MSG_TRUNC), 0, 0)
	runtime.KeepAlive(messages)
	if errno != 0 {
		return 0, errno
	}
	return int(count), nil
}

func (b *flowBatch) receive(fd int) (int, error) {
	for i := range b.messages {
		b.messages[i].Hdr.Namelen = uint32(unsafe.Sizeof(unix.RawSockaddrLinklayer{}))
		b.messages[i].Hdr.Flags = 0
		b.messages[i].Len = 0
		b.addresses[i] = unix.RawSockaddrLinklayer{}
	}
	if !b.fallback {
		n, err := b.call(fd, b.messages[:])
		runtime.KeepAlive(b)
		if err != unix.ENOSYS {
			return n, err
		}
		b.fallback = true
	}
	for i := range b.messages {
		n, _, _, from, err := unix.Recvmsg(fd, b.buffers[i][:], nil, unix.MSG_DONTWAIT|unix.MSG_TRUNC)
		if err == unix.EAGAIN || err == unix.EINTR {
			return i, nil
		}
		if err != nil {
			return i, err
		}
		b.messages[i].Len = uint32(n)
		if addr, ok := from.(*unix.SockaddrLinklayer); ok {
			b.addresses[i].Family = unix.AF_PACKET
			b.addresses[i].Ifindex = int32(addr.Ifindex)
			b.addresses[i].Pkttype = addr.Pkttype
		} else {
			// The capture loop rejects unexpected address types.
			b.messages[i].Hdr.Namelen = 0
		}
	}
	return len(b.messages), nil
}

func (b *flowBatch) clear() {
	for i := range b.buffers {
		clear(b.buffers[i][:])
	}
}
