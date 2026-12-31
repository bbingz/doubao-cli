//go:build windows

package terminal

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/UserExistsError/conpty"
	"golang.org/x/sys/windows"
)

// windowsBuildNumber returns the real OS build number. RtlGetVersion is used
// instead of GetVersionEx because the latter lies (it reports 6.2) unless the
// binary carries a compatibility manifest.
func windowsBuildNumber() uint32 {
	if version := windows.RtlGetVersion(); version != nil {
		return version.BuildNumber
	}
	return 0
}

// windowsShell returns the interactive shell: PowerShell when it is installed,
// otherwise cmd.exe.
func windowsShell() (string, error) {
	if shell, err := exec.LookPath("powershell.exe"); err == nil && shell != "" {
		return shell, nil
	}
	if shell, err := exec.LookPath("cmd.exe"); err == nil && shell != "" {
		return shell, nil
	}
	return "", fmt.Errorf("no supported shell found")
}

func newTerminalImpl(opts StartOptions) (*terminalImpl, error) {
	shell, err := windowsShell()
	if err != nil {
		return nil, err
	}

	// 获取工作目录
	workingDir := "."
	if executable, err := os.Executable(); err == nil {
		workingDir = filepath.Dir(executable)
	}
	workingDir = resolveStartWorkingDir(opts.Cwd, workingDir)

	// ConPTY only exists on build 17763+ (Windows 10 1809 / Server 2019).
	// Decide up front on old systems instead of calling conpty.Start, which
	// can only fail there: the failed attempt wastes a process and gives the
	// operator no hint about why the session is degraded.
	build := windowsBuildNumber()
	if !conptySupported(build) {
		log.Printf("terminal: pipe (build=%d, no ConPTY)", build)
		return newPipeTerminalImpl(shell, workingDir)
	}

	launch := prepareShellIntegration(shell, os.Environ(), opts.ShellIntegration)
	commandLine := launch.cmdline
	cmdline := launch.cmdline
	shellIntegration := launch.enabled

	// 启动 ConPTY；若注入参数启动失败则回退到普通 Shell
	tty, err := conpty.Start(commandLine, conpty.ConPtyWorkDir(workingDir))
	if err != nil && shellIntegration {
		cmdline = shell
		shellIntegration = false
		tty, err = conpty.Start(shell, conpty.ConPtyWorkDir(workingDir))
	}
	if err != nil {
		// New enough build but ConPTY still unavailable (stripped server
		// image, missing conhost, broken console host). Same fallback.
		log.Printf("terminal: pipe (build=%d, conpty start failed: %v)", build, err)
		return newPipeTerminalImpl(shell, workingDir)
	}
	log.Printf("terminal: conpty")

	// 设置初始终端大小
	tty.Resize(80, 24)

	return &terminalImpl{
		shell:            shell,
		cmdline:          cmdline,
		workingDir:       workingDir,
		shellIntegration: shellIntegration,
		term: &windowsTerminal{
			tty:              tty,
			shell:            shell,
			cmdline:          cmdline,
			workingDir:       workingDir,
			shellIntegration: shellIntegration,
		},
	}, nil
}

// newPipeTerminalImpl wraps the pipe shell into the shared terminalImpl shape.
func newPipeTerminalImpl(shell, workingDir string) (*terminalImpl, error) {
	term, err := newPipeShell(shell, workingDir)
	if err != nil {
		return nil, err
	}
	return &terminalImpl{shell: shell, workingDir: workingDir, term: term}, nil
}

// newPipeShell starts shell on plain stdio pipes: the degraded terminal used
// when ConPTY is not available. No resize support and no console control
// events, but it is enough for an interactive prompt on the panel.
func newPipeShell(shell, workingDir string) (*pipeTerminal, error) {
	// Pipe mode has no console, so PowerShell projects its output in the OEM
	// code page (936 on zh-CN) while the panel decodes UTF-8 -> mojibake.
	// Force the managed encodings and the console code page before the prompt.
	name := strings.ToLower(filepath.Base(shell))
	var args []string
	switch name {
	case "powershell.exe", "pwsh.exe":
		args = []string{"-NoLogo", "-NoProfile", "-NoExit", "-Command",
			"[Console]::OutputEncoding=[System.Text.Encoding]::UTF8; $OutputEncoding=[System.Text.Encoding]::UTF8; chcp 65001 > $null"}
	case "cmd.exe":
		args = []string{"/k", "chcp 65001>nul"}
	}
	cmd := exec.Command(shell, args...)
	cmd.Dir = workingDir
	// configureChildProcess + attachChildProcess put the shell into the
	// agent's job object, so it dies with the agent even on a hard kill.
	configureChildProcess(cmd)
	return startPipeProcess(cmd)
}

type windowsTerminal struct {
	tty              *conpty.ConPty
	shell            string
	cmdline          string
	workingDir       string
	shellIntegration bool
	closed           bool

	waitOnce sync.Once
	waitErr  error
}

func (t *windowsTerminal) Close() error {
	if t.closed {
		return nil
	}
	if err := t.tty.Close(); err != nil {
		return err
	}
	t.closed = true
	return nil
}

func (t *windowsTerminal) Read(p []byte) (int, error) {
	return t.tty.Read(p)
}

func (t *windowsTerminal) Write(p []byte) (int, error) {
	return t.tty.Write(p)
}

func (t *windowsTerminal) Resize(cols, rows int) error {
	return t.tty.Resize(cols, rows)
}

func (t *windowsTerminal) Wait() error {
	t.waitOnce.Do(func() {
		_, t.waitErr = t.tty.Wait(context.Background())
	})
	return t.waitErr
}

// CloseWrite 对 ConPTY 是空操作。
func (t *windowsTerminal) CloseWrite() error { return nil }

// Signal 往 ConPTY 里写 Ctrl-C；其余信号直接结束会话。
func (t *windowsTerminal) Signal(name string) error {
	if name == "INT" {
		_, err := t.tty.Write([]byte{0x03})
		return err
	}
	return t.Close()
}
