package awake

import (
	"runtime"
	"time"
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

// renewEvery is well below the shortest sleep timer Windows offers, a minute.
const renewEvery = 30 * time.Second

// SetThreadExecutionState with ES_CONTINUOUS applies to the calling thread
// until that thread changes it or exits, so one locked thread owns it.
//
// Once a machine had been put to sleep by hand and woken, Windows went on
// listing that request and yet slept when idle. So the thread also makes the
// request again, and restarts the idle timer itself, for as long as it is on.
func set(on bool) {
	if requests == nil {
		requests = make(chan bool)
		ready := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			close(ready)
			t := time.NewTicker(renewEvery)
			defer t.Stop()
			on := false
			for {
				select {
				case on = <-requests:
					if !on {
						setThreadExecutionState.Call(esContinuous)
						continue
					}
				case <-t.C:
					if !on {
						continue
					}
				}
				setThreadExecutionState.Call(esContinuous | esSystemRequired)
				setThreadExecutionState.Call(esSystemRequired) // restarts the idle timer
			}
		}()
		<-ready
	}
	requests <- on
}
