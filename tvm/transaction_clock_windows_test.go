package tvm

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Short first-call samples on Windows can be smaller than the tick used by
// time.Now. Use the high-resolution monotonic clock for this one-shot test.
func init() {
	kernel := windows.NewLazySystemDLL("kernel32.dll")
	clock := kernel.NewProc("QueryPerformanceCounter")
	freq := kernel.NewProc("QueryPerformanceFrequency")
	startFirstCallTimer = func() func() time.Duration {
		var hz, start, end int64
		if ok, _, err := freq.Call(uintptr(unsafe.Pointer(&hz))); ok == 0 {
			panic(err)
		}
		stop := func() time.Duration {
			if ok, _, err := clock.Call(uintptr(unsafe.Pointer(&end))); ok == 0 {
				panic(err)
			}
			return time.Duration(float64(end-start) * float64(time.Second) / float64(hz))
		}
		if ok, _, err := clock.Call(uintptr(unsafe.Pointer(&start))); ok == 0 {
			panic(err)
		}
		return stop
	}
}
