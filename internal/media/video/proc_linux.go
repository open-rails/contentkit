//go:build linux

package video

import "syscall"

func toolProcAttr() *syscall.SysProcAttr {
	// Kill the tool if the worker dies, including by SIGKILL.
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
