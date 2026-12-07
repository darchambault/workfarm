//go:build windows

package daemon

import (
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// childGuard puts a job's workgate process in a Job Object with
// KILL_ON_JOB_CLOSE, so that if the daemon dies, even by a hard kill, the
// OS ends workgate, which in turn ends the command, and workgate's stale
// cleanup frees the resources.
type childGuard struct{ handle windows.Handle }

func setupChild(cmd *exec.Cmd) {
	// No console window for workgate when the daemon runs without one.
	cmd.SysProcAttr = &windows.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

func newChildGuard(pid int) (*childGuard, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	p, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	defer windows.CloseHandle(p)
	if err := windows.AssignProcessToJobObject(h, p); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return &childGuard{handle: h}, nil
}

// close releases the handle once workgate has exited on its own.
func (g *childGuard) close() { windows.CloseHandle(g.handle) }
