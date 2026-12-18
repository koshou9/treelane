//go:build !windows

package main

import (
	"errors"
	"os"
	"syscall"
)

func signalExitCode(ps *os.ProcessState) int {
	if ps == nil {
		return 1
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return 1
}

func laneHasLivePIDs(pids []int) bool {
	for _, pid := range pids {
		if pid <= 0 {
			continue
		}
		err := syscall.Kill(pid, 0)
		if err == nil || errors.Is(err, syscall.EPERM) {
			return true
		}
	}
	return false
}
