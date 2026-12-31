//go:build windows

package terminal

import (
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// TestWindowsBuildNumber pins the OS probe: RtlGetVersion must return a real
// build number (not the 6.2 lie of GetVersionEx) and it must agree with the
// ConPTY decision used by newTerminalImpl.
func TestWindowsBuildNumber(t *testing.T) {
	build := windowsBuildNumber()
	if build < 6000 {
		t.Fatalf("windowsBuildNumber() = %d, want a real build (>= 6000)", build)
	}
	if got, want := conptySupported(build), build >= conptyMinBuild; got != want {
		t.Fatalf("conptySupported(%d) = %v, want %v", build, got, want)
	}
}

// TestNewTerminalImplUsesConptyDecision checks the wiring, not just the
// predicate: the terminal returned for this machine must be the ConPTY one when
// the build supports it and the pipe one otherwise. That is what the panel
// terminal depends on (Server 2016/2012 R2 hosts used to get no terminal).
func TestNewTerminalImplUsesConptyDecision(t *testing.T) {
	build := windowsBuildNumber()
	impl, err := newTerminalImpl(StartOptions{})
	if err != nil {
		t.Fatalf("newTerminalImpl() error = %v", err)
	}
	defer func() { _ = impl.term.Close() }()

	switch term := impl.term.(type) {
	case *windowsTerminal:
		if !conptySupported(build) {
			t.Fatalf("build %d has no ConPTY but a conpty terminal was returned", build)
		}
		_ = term
	case *pipeTerminal:
		// Supported builds may still fall back when conpty.Start fails on a
		// stripped image, so only the unsupported case is asserted.
	default:
		t.Fatalf("unexpected terminal type %T", impl.term)
	}
}

// TestNewPipeShellRunsCmdExe is the regression test for the fallback: cmd.exe
// on stdio pipes must accept input, execute a command and report its output.
func TestNewPipeShellRunsCmdExe(t *testing.T) {
	shell, err := exec.LookPath("cmd.exe")
	if err != nil {
		t.Fatalf("cmd.exe not found: %v", err)
	}

	term, err := newPipeShell(shell, ".")
	if err != nil {
		t.Fatalf("newPipeShell() error = %v", err)
	}
	defer func() { _ = term.Close() }()

	// Resize must be a silent no-op in pipe mode: the panel sends one on open.
	if err := term.Resize(120, 40); err != nil {
		t.Fatalf("pipe Resize() error = %v, want nil", err)
	}

	const marker = "komari-pipe-echo-ok"
	if _, err := term.Write([]byte("echo " + marker + "\r\n")); err != nil {
		t.Fatalf("Write(echo) error = %v", err)
	}

	if out := readPipeOutput(t, term, marker, 15*time.Second); !strings.Contains(out, marker) {
		t.Fatalf("cmd.exe did not echo %q; output was:\n%s", marker, out)
	}

	// CloseWrite closes stdin; a following exit is a belt-and-braces shutdown.
	if _, err := term.Write([]byte("exit\r\n")); err != nil {
		t.Fatalf("Write(exit) error = %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- term.Wait() }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("pipe shell did not exit after `exit`")
	}
}

// TestPipeShellJoinsAgentJob checks that the fallback shell is a member of the
// agent's job object: KILL_ON_JOB_CLOSE is what keeps the shell from surviving
// an agent crash (taskkill /T only runs on an orderly shutdown).
func TestPipeShellJoinsAgentJob(t *testing.T) {
	job := agentJob()
	if job == 0 {
		t.Skip("job object unavailable on this host")
	}
	shell, err := exec.LookPath("cmd.exe")
	if err != nil {
		t.Fatalf("cmd.exe not found: %v", err)
	}
	term, err := newPipeShell(shell, ".")
	if err != nil {
		t.Fatalf("newPipeShell() error = %v", err)
	}
	defer func() { _ = term.Close() }()

	pids := jobProcessIDs(t, job)
	want := uint32(term.cmd.Process.Pid)
	for _, pid := range pids {
		if pid == want {
			return
		}
	}
	t.Fatalf("pid %d is not in the agent job; job contains %v", want, pids)
}

// jobObjectBasicProcessIDList is JobObjectBasicProcessIdList (3), which is not
// exposed as a typed helper by x/sys.
const jobObjectBasicProcessIDList = 3

type jobProcessIDList struct {
	NumberOfAssignedProcesses uint32
	NumberOfProcessIDsInList  uint32
	ProcessIDList             [256]uintptr
}

func jobProcessIDs(t *testing.T, job windows.Handle) []uint32 {
	t.Helper()
	var list jobProcessIDList
	if err := windows.QueryInformationJobObject(
		job,
		jobObjectBasicProcessIDList,
		uintptr(unsafe.Pointer(&list)),
		uint32(unsafe.Sizeof(list)),
		nil,
	); err != nil {
		t.Fatalf("QueryInformationJobObject: %v", err)
	}
	pids := make([]uint32, 0, list.NumberOfProcessIDsInList)
	for i := uint32(0); i < list.NumberOfProcessIDsInList && i < uint32(len(list.ProcessIDList)); i++ {
		pids = append(pids, uint32(list.ProcessIDList[i]))
	}
	return pids
}

// readPipeOutput accumulates terminal output until want shows up or the timeout
// expires, so the test never blocks on a shell that decided not to answer.
func readPipeOutput(t *testing.T, term Terminal, want string, timeout time.Duration) string {
	t.Helper()
	var (
		mu  sync.Mutex
		buf strings.Builder
	)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		chunk := make([]byte, 4096)
		for {
			n, err := term.Read(chunk)
			if n > 0 {
				mu.Lock()
				buf.Write(chunk[:n])
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()

	deadline := time.Now().Add(timeout)
	for {
		mu.Lock()
		got := buf.String()
		mu.Unlock()
		if strings.Contains(got, want) {
			return got
		}
		if time.Now().After(deadline) {
			return got
		}
		time.Sleep(25 * time.Millisecond)
	}
}
