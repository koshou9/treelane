//go:build windows

package main

import (
	"os"
	"os/exec"
)

func configureLockChild(_ *exec.Cmd) {}

func forwardLockSignal(proc *os.Process, sig os.Signal) {
	if proc == nil {
		return
	}
	_ = proc.Signal(sig)
}

func signalExitCode(_ *os.ProcessState) int {
	return 1
}

// laneHasLivePIDs conservatively treats any recorded PID as potentially live
// on Windows because pure stdlib lacks a safe PID-0 liveness probe.
func laneHasLivePIDs(pids []int) bool {
	for _, pid := range pids {
		if pid > 0 {
			return true
		}
	}
	return false
}
