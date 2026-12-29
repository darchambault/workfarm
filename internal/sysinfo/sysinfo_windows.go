package sysinfo

import (
	"os/exec"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32                         = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalMemoryStatusEx         = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetPhysicallyInstalledMemory = kernel32.NewProc("GetPhysicallyInstalledSystemMemory")
	procGetSystemTimes               = kernel32.NewProc("GetSystemTimes")
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func readMemory() (totalMB, freeMB uint64) {
	var m memoryStatusEx
	m.Length = uint32(unsafe.Sizeof(m))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); r != 0 {
		totalMB, freeMB = m.TotalPhys>>20, m.AvailPhys>>20
	}
	// Installed memory, not what is left after the firmware's share: a
	// 16 GB machine reports 16384, so min_ram_gb = 16 fits it.
	var kb uint64
	if r, _, _ := procGetPhysicallyInstalledMemory.Call(uintptr(unsafe.Pointer(&kb))); r != 0 && kb > 0 {
		totalMB = kb >> 10
	}
	return totalMB, freeMB
}

func readDiskFree(dir string) uint64 {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0
	}
	var free, total, totalFree uint64
	if windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree) != nil {
		return 0
	}
	return free >> 20
}

func filetime(ft windows.Filetime) float64 {
	return float64(uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime))
}

func readCPUTimes() (idle, total float64, ok bool) {
	var i, k, u windows.Filetime
	if r, _, _ := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&i)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u))); r == 0 {
		return 0, 0, false
	}
	// Kernel time includes idle time.
	return filetime(i), filetime(k) + filetime(u), true
}

// readGPUs asks WMI once, through PowerShell, for the display adapters.
func readGPUs() []string {
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command",
		"(Get-CimInstance Win32_VideoController).Name")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var gs []string
	for _, l := range strings.Split(string(out), "\n") {
		l = strings.TrimSpace(l)
		// Remote and virtual adapters are not GPUs a job can use.
		if l == "" || strings.Contains(l, "Remote Display") || strings.Contains(l, "Basic Display") || strings.Contains(l, "Virtual") {
			continue
		}
		gs = append(gs, l)
	}
	return gs
}
