package srun

import (
	"math/bits"

	"golang.org/x/sys/windows"
)

func bindSocket(fd uintptr, b binding) error {
	// Winsock IP_UNICAST_IF takes the IPv4 interface index in network byte order.
	const ipUnicastIf = 31
	return windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, ipUnicastIf, int(bits.ReverseBytes32(uint32(b.index))))
}
