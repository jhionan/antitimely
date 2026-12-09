//go:build unix

package syncclient_test

import (
	"syscall"
	"time"
)

const cpuMeasurable = true

// processCPU is the user plus system CPU time this process has used so far.
func processCPU() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
