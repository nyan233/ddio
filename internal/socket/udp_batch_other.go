//go:build !linux && (!darwin || ios || ddio_no_recvmsg_x)

package socket

type PacketReader = singlePacketReader
