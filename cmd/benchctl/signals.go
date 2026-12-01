package main

import (
	"os"
	"os/signal"
	"syscall"
)

// runSignals returns the signals that cancel a run.
//
// SIGHUP is included so that a closed terminal stops the workload tools too:
// the k6 adapter starts k6 in its own process group, so the hangup does not
// reach k6 directly. SIGHUP is not included when it is ignored at start, as
// under nohup on a remote load driver. signal.Notify would remove the ignore,
// and a closed SSH session would then stop the run.
func runSignals() []os.Signal {
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	return sigs
}
