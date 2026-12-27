package awake

import (
	"runtime"

	"golang.org/x/sys/windows"
)

var (
	setThreadExecutionState = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadExecutionState")
	requests                chan bool
)

const (
	esContinuous     = 0x80000000
	esSystemRequired = 0x00000001
)

// SetThreadExecutionState with ES_CONTINUOUS applies to the calling thread
// until that thread changes it or exits, so one locked thread owns it.
func set(on bool) {
	if requests == nil {
		requests = make(chan bool)
		ready := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			close(ready)
			for on := range requests {
				flags := uintptr(esContinuous)
				if on {
					flags |= esSystemRequired
				}
				setThreadExecutionState.Call(flags)
			}
		}()
		<-ready
	}
	requests <- on
}
