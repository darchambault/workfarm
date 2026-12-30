//go:build windows

package procguard

import (
	"os"
	"os/exec"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Guard puts a job's workgate process in a Job Object with
// KILL_ON_JOB_CLOSE, so that if the daemon dies, even by a hard kill, the
// OS ends workgate, which in turn ends the command, and workgate's stale
// cleanup frees the resources.
type Guard struct {
	handle windows.Handle
	pid    uint32
	once   sync.Once
}

func Setup(cmd *exec.Cmd) {
	// No console window for workgate when the daemon runs without one.
	cmd.SysProcAttr = &windows.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

func New(proc *os.Process) (*Guard, error) {
	pid := proc.Pid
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
	return &Guard{handle: h, pid: uint32(pid)}, nil
}

// Kill ends workgate and every process under it, the command included:
// they all belong to the Job Object.
func (g *Guard) Kill() error { return windows.TerminateJobObject(g.handle, 1) }

// Close releases the handle once workgate has exited.
func (g *Guard) Close() { g.once.Do(func() { windows.CloseHandle(g.handle) }) }

// KillChildren ends the processes under the first one, which is left to end
// by itself. It returns false if there were none, or it could not tell.
func (g *Guard) KillChildren() bool {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(snap)
	killed := false
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		// The console host serves the first process too.
		if e.ProcessID == g.pid || strings.EqualFold(windows.UTF16ToString(e.ExeFile[:]), "conhost.exe") {
			continue
		}
		killed = g.killMember(e.ProcessID) || killed
	}
	return killed
}

// killMember ends a process if it belongs to the Job Object.
func (g *Guard) killMember(pid uint32) bool {
	p, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(p)
	var in int32
	if ok, _, _ := isProcessInJob.Call(uintptr(p), uintptr(g.handle), uintptr(unsafe.Pointer(&in))); ok == 0 || in == 0 {
		return false
	}
	return windows.TerminateProcess(p, 1) == nil
}

var isProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// FixBatch makes a command that is a batch file start correctly whatever its
// path and arguments hold. Call it after Setup.
func FixBatch(cmd *exec.Cmd) {
	if !isBatch(cmd.Path) {
		return
	}
	comspec, err := exec.LookPath("cmd.exe")
	if err != nil {
		return
	}
	cmd.SysProcAttr.CmdLine = batchLine(comspec, cmd.Path, cmd.Args[1:])
	cmd.Path = comspec
}
