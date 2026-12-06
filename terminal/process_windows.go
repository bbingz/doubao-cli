//go:build windows

package terminal

import (
	"os"
	"os/exec"
	"strconv"
)

// configureChildProcess has nothing to set up: the process tree is torn down by
// taskkill /T below.
func configureChildProcess(*exec.Cmd) {}

// killTree stops the wrapper and every descendant. `cmd.exe /c` and
// `powershell -File` both spawn the real command as a child, so killing only
// the wrapper would leave the command running.
func killTree(p *os.Process) error {
	if p == nil {
		return os.ErrProcessDone
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid)).Run()
	return p.Kill()
}

func signalProcessGroup(p *os.Process, _ string) error { return killTree(p) }

func killProcessGroup(p *os.Process) error { return killTree(p) }
