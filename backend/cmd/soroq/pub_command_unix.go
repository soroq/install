//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// killProcessTreeOnCancel gives cmd its own process group and kills the whole group on cancellation.
func killProcessTreeOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
