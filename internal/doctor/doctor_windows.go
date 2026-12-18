//go:build windows

package doctor

import "errors"

// shortcut: pure-stdlib Windows has no safe PID-0 liveness probe or SIGTERM
// without external golang.org/x/sys/windows, so probing is skipped unless
// Options.ProbePID is supplied.
const probeSupported = false

func defaultProbePID(pid int) bool {
	return false
}

func terminatePID(pid int) error {
	return errors.New("doctor: terminating orphan PIDs is not supported on windows")
}
