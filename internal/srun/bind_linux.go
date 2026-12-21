package srun

import "golang.org/x/sys/unix"

func bindSocket(fd uintptr, b binding) error {
	return unix.BindToDevice(int(fd), b.name)
}
