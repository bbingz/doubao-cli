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
		cmd = exec.Command("cmd.exe", "/c", "echo hello")
	} else {
		cmd = exec.Command("sh", "-c", "echo hello")
	}
	configureChildProcess(cmd)
	term, err := startPipeProcess(cmd)
	if err != nil {
		t.Fatalf("startPipeProcess: %v", err)
	}
	// Give the child time to write and os/exec's copy goroutine time to block
	// on pw.Write (nobody reads t.out in this test).
	time.Sleep(100 * time.Millisecond)
	done := make(chan error, 1)
	go func() { done <- term.Close() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("pipeTerminal.Close deadlocked while output was not drained")
	}
}
