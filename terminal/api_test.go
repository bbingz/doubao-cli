package terminal

import (
	"os/exec"
	"runtime"
	"testing"
	"time"
)

// TestPipeTerminalCloseWithoutDraining is a regression test for the io.Pipe
// deadlock: cmd.Wait waits for os/exec's copy goroutine to finish writing to
// pw, which blocks until pr (t.out) is closed. Close must close the reader
// before waiting for t.done.
func TestPipeTerminalCloseWithoutDraining(t *testing.T) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd.exe", "/c", "echo hello & ping -n 2 127.0.0.1 >nul")
	} else {
		cmd = exec.Command("sh", "-c", "echo hello; sleep 5")
	}
	configureChildProcess(cmd)
	term, err := startPipeProcess(cmd)
	if err != nil {
		t.Fatalf("startPipeProcess: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- term.Close() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("pipeTerminal.Close deadlocked while output was not drained")
	}
}
