//go:build !windows && !linux && !darwin

package srun

import "errors"

func bindSocket(fd uintptr, b binding) error {
	return errors.New("interface binding unsupported on this platform")
}
