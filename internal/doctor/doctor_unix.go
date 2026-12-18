//go:build !windows

package doctor

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

const probeSupported = true

func defaultProbePID(pid int) bool {
	if pid <= 1 || pid == os.Getpid() || pid == os.Getppid() {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func terminatePID(pid int) error {
	if pid <= 1 || pid == os.Getpid() || pid == os.Getppid() {
		return fmt.Errorf("refusing to signal protected pid %d", pid)
	}
	err := syscall.Kill(pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
