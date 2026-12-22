//go:build linux || (darwin && !ios && !ddio_no_recvmsg_x)

package socket

import (
	"encoding/binary"
	"io"
	"net/netip"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Limit work per readiness event. LT will signal again if packets remain.
const maxPackets = 32

// PacketReader belongs to one reactor or worker. Size the batch for observed bursts,
// keeping all payload buffers and syscall arguments off the per-socket path.
type PacketReader struct {
	single   singlePacketReader
	batch    *packetBatch
	disabled bool
}

type packetBatch struct {
	msgs  [maxPackets]batchMessage
	slots [maxPackets]struct {
		iov  unix.Iovec
		addr unix.RawSockaddrInet6 // enough space for either IP family
		buf  []byte
	}
	packets [maxPackets]Packet
	size    int
	grow    bool
}

func (b *packetBatch) expand(first []byte) {
	size := b.size * 2
	if size == 0 {
		size = 2
	}
	for i := b.size; i < size; i++ {
		s := &b.slots[i]
		if i == 0 {
			s.buf = first
		} else {
			s.buf = make([]byte, len(first))
		}
		s.iov.Base = &s.buf[0]
		s.iov.SetLen(len(s.buf))
		h := &b.msgs[i].hdr
		h.Iov = &s.iov
		h.SetIovlen(1)
		h.Name = (*byte)(unsafe.Pointer(&s.addr))
		h.Namelen = unix.SizeofSockaddrInet6
	}
	b.size = size
	b.grow = false
}

// Read receives only the packets already queued. The caller lends the same
// 64 KiB buffer for slot zero on every call, including after a fallback.
func (r *PacketReader) Read(fd int, first []byte) ([]Packet, error) {
	if r.disabled {
		return r.single.Read(fd, first)
	}
	if r.batch == nil {
		r.batch = &packetBatch{grow: true}
	}
	b := r.batch
	if b.grow {
		b.expand(first)
	}

	n, errno := receivePackets(fd, &b.msgs[0], b.size)
	runtime.KeepAlive(b)
	if errno != 0 {
		if !batchUnavailable(errno) {
			return nil, errno
		}
		// Retry the unread datagram immediately and avoid repeated probes.
		r.batch = nil
		r.disabled = true
		return r.single.Read(fd, first)
	}
	b.grow = n == b.size && b.size < maxPackets
	for i := range b.packets[:n] {
		m, s := &b.msgs[i], &b.slots[i]
		p := Packet{From: packetAddr(&s.addr, m.hdr.Namelen)}
		if m.hdr.Flags&unix.MSG_TRUNC != 0 || uint64(m.length) > uint64(len(s.buf)) {
			p.Err = io.ErrShortBuffer
		} else {
			p.Data = s.buf[:m.length:m.length]
		}
		b.packets[i] = p
		// Restore input fields overwritten by the kernel. Darwin requires
		// zero flags on entry, even when reusing a slot across sockets.
		m.hdr.Namelen = unix.SizeofSockaddrInet6
		m.hdr.Flags = 0
		m.length = 0
	}
	return b.packets[:n], nil
}

func packetAddr(a *unix.RawSockaddrInet6, size uint32) netip.AddrPort {
	port := binary.BigEndian.Uint16((*[2]byte)(unsafe.Pointer(&a.Port))[:])
	if a.Family == unix.AF_INET && size >= unix.SizeofSockaddrInet4 {
		v4 := (*unix.RawSockaddrInet4)(unsafe.Pointer(a))
		return netip.AddrPortFrom(netip.AddrFrom4(v4.Addr), port)
	}
	if a.Family == unix.AF_INET6 && size >= unix.SizeofSockaddrInet6 {
		return AddrPort(&inet6{Addr: a.Addr, ZoneId: a.Scope_id, Port: int(port)})
	}
	return netip.AddrPort{}
}
