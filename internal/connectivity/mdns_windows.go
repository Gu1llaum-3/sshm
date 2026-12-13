//go:build windows

package connectivity

import (
	"net"
	"syscall"
)

func setIPv4MulticastIF(conn *net.UDPConn, ip4 net.IP) error {
	ip4 = ip4.To4()
	if ip4 == nil {
		return nil
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		sockErr = syscall.SetsockoptInet4Addr(syscall.Handle(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, [4]byte(ip4))
	}); err != nil {
		return err
	}
	return sockErr
}
