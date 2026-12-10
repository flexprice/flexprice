//go:build unix && !linux

package banktransaction

import "syscall"

// limitXLSChild caps the child's CPU time. macOS does not enforce an address-space limit, so memory is capped only by
// the heap watchdog and the parent's timeout here.
func limitXLSChild(_ int64, cpuSeconds uint64) {
	if cpuSeconds == 0 {
		return
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_CPU, &syscall.Rlimit{Cur: cpuSeconds, Max: cpuSeconds}); err != nil {
		reportToParent("cpu limit not set: " + err.Error())
	}
}
