//go:build !windows

package isolate

import (
	"errors"
	"syscall"
)

func isHardlinkUnsupported(err error) bool {
	return errors.Is(err, errors.ErrUnsupported) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EXDEV)
}
