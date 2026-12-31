package terminal

import (
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"
)

// NewShell starts the platform default shell on a pseudo terminal and resizes
// it to the requested geometry. It is used by the embedded SSH server, which
// needs the same shell experience as the panel's WebSocket terminal.
func NewShell(cols, rows int) (Terminal, error) {
	impl, err := newTerminalImpl(StartOptions{})
	if err != nil {
		return nil, err
	}
	if cols > 0 && rows > 0 {
		if err := impl.term.Resize(cols, rows); err != nil {
			_ = impl.term.Close()
			return nil, err
		}
	}
	return impl.term, nil
}

// NewExec runs a single command and exposes its merged stdout/stderr as a
// byte stream. No pseudo terminal is allocated, which is what `ssh host cmd`
// expects: binary-safe output and a real exit status.
func NewExec(command string) (Terminal, error) {
	cmd := exec.Command(shellPath(), shellExecuteFlag(), command)
	configureChildProcess(cmd)
	return startPipeProcess(cmd)
}

// startPipeProcess starts cmd with its stdio wired to a pipeTerminal. The
// caller configures the command (see configureChildProcess) before calling.
func startPipeProcess(cmd *exec.Cmd) (*pipeTerminal, error) {
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = in.Close()
		_ = pw.Close()
		_ = pr.Close()
		return nil, err
	}
	attachChildProcess(cmd)

	t := &pipeTerminal{cmd: cmd, in: in, out: pr, done: make(chan struct{})}
	go func() {
		werr := cmd.Wait()
		t.mu.Lock()
		t.werr = werr
		t.mu.Unlock()
		_ = pw.Close() // delivers EOF to the SSH channel
		close(t.done)
	}()
	return t, nil
}

// InteractiveShellCommand is the command used for a shell session that must
// run without a pseudo terminal (authorized_keys option `no-pty`).
func InteractiveShellCommand() string {
	if runtime.GOOS == "windows" {
		if _, err := exec.LookPath("powershell.exe"); err == nil {
			return "powershell.exe -NoLogo"
		}
		return "cmd.exe"
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	return shell + " -i"
}

func shellPath() string {
	if runtime.GOOS == "windows" {
		return "cmd.exe"
	}
	return "/bin/sh"
}

func shellExecuteFlag() string {
	if runtime.GOOS == "windows" {
		return "/c"
	}
	return "-c"
}

// pipeTerminal adapts a plain exec.Cmd to the Terminal interface.
type pipeTerminal struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  *io.PipeReader
	done chan struct{}
	mu   sync.Mutex
	werr error
}

func (t *pipeTerminal) Read(p []byte) (int, error)  { return t.out.Read(p) }
func (t *pipeTerminal) Write(p []byte) (int, error) { return t.in.Write(p) }
func (t *pipeTerminal) Resize(int, int) error       { return nil }

func (t *pipeTerminal) Wait() error {
	<-t.done
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.werr
}

// CloseWrite closes the child's stdin, which is what an SSH client's EOF on
// the channel means (`echo hi | ssh host cat` must see EOF, not hang).
func (t *pipeTerminal) CloseWrite() error {
	return t.in.Close()
}

func (t *pipeTerminal) Signal(name string) error {
	// Pipe mode has no console to deliver Ctrl-C to; writing 0x03 into stdin
	// would only inject a literal byte into the shell's input stream, so every
	// signal ends the process tree (taskkill /T on Windows, process group kill
	// elsewhere).
	return signalProcessGroup(t.cmd.Process, name)
}

func (t *pipeTerminal) Close() error {
	_ = t.in.Close()
	// Closing the reader first unblocks any os/exec copy goroutine blocked on
	// pw.Write. cmd.Wait (and therefore t.done) waits for that goroutine, so
	// waiting for t.done before closing t.out would deadlock when output is
	// not being drained.
	outErr := t.out.Close()
	select {
	case <-t.done:
	default:
		_ = killProcessGroup(t.cmd.Process)
		<-t.done
	}
	return outErr
}
