package srun

import "golang.org/x/sys/unix"

func bindSocket(fd uintptr, b binding) error {
	return unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF, b.index)
}
