//go:build !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !windows

package controlplane

import (
	"errors"
	"os"
)

func tryImageUploadLock(*os.File) (bool, error) {
	return false, errors.New("image upload locking is unavailable on this platform")
}
