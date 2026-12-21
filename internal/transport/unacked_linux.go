package transport

import (
	"net"
	"syscall"
	"unsafe"
)

// siocOUTQ is SIOCOUTQ (== TIOCOUTQ): for a TCP socket, the bytes sent but not
// yet acknowledged by the peer.
const siocOUTQ = 0x5411

// unacked reports how many bytes this box has sent that the printer's TCP
// stack has not acknowledged. ok is false when the kernel cannot say.
func unacked(conn net.Conn) (int, bool) {
	sc, isSys := conn.(syscall.Conn)
	if !isSys {
		return 0, false
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return 0, false
	}
	var (
		q    int32
		ierr syscall.Errno
	)
	if err := raw.Control(func(fd uintptr) {
		_, _, ierr = syscall.Syscall(syscall.SYS_IOCTL, fd, siocOUTQ, uintptr(unsafe.Pointer(&q)))
	}); err != nil || ierr != 0 {
		return 0, false
	}
	return int(q), true
}
