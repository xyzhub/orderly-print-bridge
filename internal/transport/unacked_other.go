//go:build !linux

package transport

import "net"

// unacked is Linux-only (SIOCOUTQ). Elsewhere the drain is skipped and a write
// that returned counts as delivered, which is the behaviour before it existed.
func unacked(net.Conn) (int, bool) { return 0, false }

// sockErr is only needed beside unacked; elsewhere a blocked write reports a
// reset itself.
func sockErr(net.Conn) error { return nil }

// tcpInfoSampler is Linux-only (TCP_INFO); elsewhere the log says tcp_info=n/a.
type tcpInfoSampler struct{}

func (*tcpInfoSampler) sample(net.Conn) {}
func (*tcpInfoSampler) result() TCPInfo { return TCPInfo{} }
