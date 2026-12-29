package transport

import (
	"encoding/binary"
	"net"
	"syscall"
	"time"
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

// sockErr reports a pending error on the socket (SO_ERROR), such as the
// printer's reset. A send that waits on unacked instead of sitting in a
// blocked write would otherwise not see a reset until its stall limit. Reading
// SO_ERROR clears it, so it is returned once; nil when there is none or the
// kernel cannot say.
func sockErr(conn net.Conn) error {
	sc, isSys := conn.(syscall.Conn)
	if !isSys {
		return nil
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return nil
	}
	var (
		v    int
		gerr error
	)
	if err := raw.Control(func(fd uintptr) {
		v, gerr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_ERROR)
	}); err != nil || gerr != nil || v == 0 {
		return nil
	}
	return syscall.Errno(v)
}

// tcpInfoSampler keeps the TCP_INFO counters a send logs. It only reads the
// kernel's counters; it never sets anything on the socket.
type tcpInfoSampler struct {
	seen       bool
	info       TCPInfo
	peerWndMin int
}

// TCP_INFO offsets (struct tcp_info, include/uapi/linux/tcp.h). A kernel
// that returns fewer bytes predates the field, which is then reported as -1.
const (
	tiRetransmits = 2   // u8 tcpi_retransmits (RTOs in a row)
	tiProbes      = 3   // u8 tcpi_probes (unanswered probes)
	tiBackoff     = 4   // u8 tcpi_backoff
	tiLastAckRecv = 56  // u32 tcpi_last_ack_recv (ms since the last ACK)
	tiSndMSS      = 16  // u32 tcpi_snd_mss
	tiTotRetrans  = 100 // u32 tcpi_total_retrans
	tiBusy        = 168 // u64 tcpi_busy_time (us), Linux 4.10
	tiRwndLimited = 176 // u64 tcpi_rwnd_limited (us), Linux 4.10
	tiSndWnd      = 228 // u32 tcpi_snd_wnd, Linux 5.4
)

func (s *tcpInfoSampler) sample(conn net.Conn) {
	sc, isSys := conn.(syscall.Conn)
	if !isSys {
		return
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return
	}
	var (
		buf   [256]byte
		l     = uint32(len(buf))
		errno syscall.Errno
	)
	if err := raw.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.IPPROTO_TCP, syscall.TCP_INFO,
			uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&l)), 0)
	}); err != nil || errno != 0 || l < tiTotRetrans+4 {
		return
	}
	u32 := func(off int) int {
		if int(l) < off+4 {
			return -1
		}
		return int(binary.NativeEndian.Uint32(buf[off:]))
	}
	us := func(off int) time.Duration {
		if int(l) < off+8 {
			return -1
		}
		return time.Duration(binary.NativeEndian.Uint64(buf[off:])) * time.Microsecond
	}
	if !s.seen {
		s.seen, s.peerWndMin, s.info.MaxBackoff = true, -1, 0
	}
	s.info.MaxBackoff = max(s.info.MaxBackoff, int(buf[tiBackoff]))
	s.info.MaxProbes = max(s.info.MaxProbes, int(buf[tiProbes]))
	s.info.MaxRTOInARow = max(s.info.MaxRTOInARow, int(buf[tiRetransmits]))
	if q := time.Duration(u32(tiLastAckRecv)) * time.Millisecond; q > s.info.SilenceFromPrinter {
		s.info.SilenceFromPrinter = q
	}
	if w := u32(tiSndWnd); w >= 0 && (s.peerWndMin < 0 || w < s.peerWndMin) {
		s.peerWndMin = w
	}
	s.info.OK = true
	s.info.MSS = u32(tiSndMSS)
	s.info.Retrans = u32(tiTotRetrans)
	s.info.Busy = us(tiBusy)
	s.info.RwndLimited = us(tiRwndLimited)
}

func (s *tcpInfoSampler) result() TCPInfo {
	out := s.info
	out.PeerWndMin = s.peerWndMin
	return out
}
