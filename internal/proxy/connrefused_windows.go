//go:build windows

package proxy

import (
	"errors"
	"syscall"
)

const wsaeConnRefused = syscall.Errno(10061)

func isConnRefused(err error) bool {
	return errors.Is(err, wsaeConnRefused) || errors.Is(err, syscall.ECONNREFUSED)
}
