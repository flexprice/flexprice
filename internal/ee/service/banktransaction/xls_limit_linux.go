package banktransaction

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// limitXLSChild caps the child's CPU time and its address space at what it has mapped now plus twice maxHeap, so a
// single huge allocation fails at once instead of growing past the heap watchdog.
func limitXLSChild(maxHeap int64, cpuSeconds uint64) {
	if cpuSeconds > 0 {
		if err := syscall.Setrlimit(syscall.RLIMIT_CPU, &syscall.Rlimit{Cur: cpuSeconds, Max: cpuSeconds}); err != nil {
			reportToParent("cpu limit not set: " + err.Error())
		}
	}
	mapped, err := mappedBytes()
	if err != nil {
		reportToParent("address space limit not set: " + err.Error())
		return
	}
	limit := mapped + 2*uint64(maxHeap)
	if err := syscall.Setrlimit(syscall.RLIMIT_AS, &syscall.Rlimit{Cur: limit, Max: limit}); err != nil {
		reportToParent("address space limit not set: " + err.Error())
	}
}

// mappedBytes is the process's current virtual size, from /proc/self/statm (in pages).
func mappedBytes() (uint64, error) {
	raw, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return 0, errors.New("empty statm")
	}
	pages, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("statm: %w", err)
	}
	return pages * uint64(os.Getpagesize()), nil
}
