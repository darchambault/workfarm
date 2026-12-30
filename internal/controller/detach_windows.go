package controller

import (
	"os/exec"

	"golang.org/x/sys/windows"
)

// Detach lets a background process outlive the console that started it.
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &windows.SysProcAttr{
		CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
		HideWindow:    true,
	}
}
