//go:build !linux

package transport

import "net"

// unacked is Linux-only (SIOCOUTQ). Elsewhere the drain is skipped and a write
// that returned counts as delivered, which is the behaviour before it existed.
func unacked(net.Conn) (int, bool) { return 0, false }

// sockErr is only needed beside unacked; elsewhere a blocked write reports a
// reset itself.
func sockErr(net.Conn) error { return nil }
