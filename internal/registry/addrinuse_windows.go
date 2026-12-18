//go:build windows

package registry

import (
	"errors"
	"syscall"
)

const wsaEAddrInUse = syscall.Errno(10048)

func isAddrInUse(err error) bool {
	return errors.Is(err, wsaEAddrInUse)
}
