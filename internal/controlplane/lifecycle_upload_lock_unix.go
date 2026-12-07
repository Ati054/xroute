//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package controlplane

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func tryImageUploadLock(file *os.File) (bool, error) {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}
