package awake

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	setThreadExecutionState = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadExecutionState")
	getSystemPowerStatus    = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemPowerStatus")
	requests                chan bool
)

// onAC reports whether the machine runs on mains power. A desktop with no
// battery reports AC; an unknown status counts as AC too.
func onAC() bool {
	var st struct {
		ACLineStatus, BatteryFlag, BatteryLifePercent, SystemStatusFlag byte
		BatteryLifeTime, BatteryFullLifeTime                            uint32
	}
	if r, _, _ := getSystemPowerStatus.Call(uintptr(unsafe.Pointer(&st))); r == 0 {
		return true
	}
	return st.ACLineStatus != 0
}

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
