//go:build !windows

package terminal

import (
	"os"
	"os/exec"
	"syscall"
)

// configureChildProcess puts the command in its own process group, so a signal
// or a kill reaches the real command and not just the /bin/sh wrapper.
func configureChildProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func signalProcessGroup(p *os.Process, name string) error {
	if p == nil {
		return os.ErrProcessDone
	}
	return syscall.Kill(-p.Pid, signalByName(name))
}

func killProcessGroup(p *os.Process) error {
	if p == nil {
		return os.ErrProcessDone
	}
	return syscall.Kill(-p.Pid, syscall.SIGKILL)
}
