package sshserver

import (
	"errors"
	"io"
	"log"
	"os/exec"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/komari-monitor/komari-agent/terminal"
)

type ptyRequest struct {
	Term    string
	Columns uint32
	Rows    uint32
	Width   uint32
	Height  uint32
	Modes   string
}

type windowChange struct {
	Columns uint32
	Rows    uint32
	Width   uint32
	Height  uint32
}

type execRequest struct {
	Command string
}

type exitStatus struct {
	Status uint32
}

// session is one SSH "session" channel: a shell, a command, or nothing but
// port forwarding requests.
type session struct {
	ch   ssh.Channel
	opts keyOptions

	mu     sync.Mutex
	cols   int
	rows   int
	term   terminal.Terminal
	began  bool
	closed bool
}

func (s *Server) handleSession(_ *ssh.ServerConn, newChan ssh.NewChannel, opts keyOptions) {
	ch, reqs, err := newChan.Accept()
	if err != nil {
		return
	}
	sess := &session{ch: ch, opts: opts, cols: 80, rows: 24}
	sess.serve(reqs)
}

func (s *session) serve(reqs <-chan *ssh.Request) {
	// The request stream ends when the client closes the channel or the
	// connection dies. Close the terminal so a shell blocked in Read (or a
	// command waiting for output) is released instead of being orphaned.
	defer s.closeTerm()
	for req := range reqs {
		switch req.Type {
		case "pty-req":
			if s.opts.noPTY {
				// authorized_keys option `no-pty`: allow commands, no terminal.
				_ = req.Reply(false, nil)
				continue
			}
			var reqPTY ptyRequest
			if err := ssh.Unmarshal(req.Payload, &reqPTY); err == nil {
				s.setSize(int(reqPTY.Columns), int(reqPTY.Rows))
				_ = req.Reply(true, nil)
				continue
			}
			_ = req.Reply(false, nil)
		case "window-change":
			var wc windowChange
			if err := ssh.Unmarshal(req.Payload, &wc); err == nil {
				s.setSize(int(wc.Columns), int(wc.Rows))
			}
			// window-change carries no reply.
		case "env":
			// Environment injection into a service-account shell is not
			// supported; accept-and-ignore keeps modern clients happy.
			_ = req.Reply(false, nil)
		case "shell":
			if !s.begin() {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			if s.opts.command != "" {
				go s.runExec(s.opts.command)
				continue
			}
			go s.runShell()
		case "exec":
			var e execRequest
			if err := ssh.Unmarshal(req.Payload, &e); err != nil || e.Command == "" {
				_ = req.Reply(false, nil)
				continue
			}
			if !s.begin() {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			command := e.Command
			if s.opts.command != "" {
				// authorized_keys option `command=`: the client's command is
				// replaced, exactly like OpenSSH's forced command.
				command = s.opts.command
			}
			go s.runExec(command)
		case "signal":
			// Without a PTY the client cannot send ^C as a byte, so OpenSSH
			// delivers an RFC 4254 signal request instead.
			var sig struct{ Signal string }
			if err := ssh.Unmarshal(req.Payload, &sig); err == nil {
				s.signal(sig.Signal)
			}
			_ = req.Reply(true, nil)
		case "subsystem":
			// No sftp: the panel already ships a file browser.
			_ = req.Reply(false, nil)
		default:
			_ = req.Reply(false, nil)
		}
	}
}

// begin marks the channel as taken; only the first shell/exec request wins.
func (s *session) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.began || s.closed {
		return false
	}
	s.began = true
	return true
}

func (s *session) setSize(cols, rows int) {
	if cols <= 0 || rows <= 0 {
		return
	}
	s.mu.Lock()
	s.cols, s.rows = cols, rows
	term := s.term
	s.mu.Unlock()
	if term != nil {
		_ = term.Resize(cols, rows)
	}
}

func (s *session) runShell() {
	s.mu.Lock()
	cols, rows := s.cols, s.rows
	s.mu.Unlock()

	// `no-pty` (and `restrict`) forbid a terminal even when the client sends a
	// shell request without a pty-req: run the shell on pipes instead.
	if s.opts.noPTY {
		term, err := terminal.NewExec(terminal.InteractiveShellCommand())
		if err != nil {
			log.Printf("[ssh] shell without pty: %v", err)
			s.finish(1)
			return
		}
		s.bridge(term)
		return
	}

	term, err := terminal.NewShell(cols, rows)
	if err != nil {
		log.Printf("[ssh] shell: %v", err)
		s.finish(1)
		return
	}
	s.bridge(term)
}

func (s *session) runExec(command string) {
	term, err := terminal.NewExec(command)
	if err != nil {
		log.Printf("[ssh] exec: %v", err)
		s.finish(127)
		return
	}
	s.bridge(term)
}

// bridge wires the SSH channel to the terminal until either side goes away.
func (s *session) bridge(term terminal.Terminal) {
	s.mu.Lock()
	s.term = term
	s.mu.Unlock()

	go func() {
		// Client -> process. EOF means the client half-closed its stdin
		// (`echo hi | ssh host cat`), so close the write side instead of
		// leaving the child waiting for input forever.
		_, _ = io.Copy(term, s.ch)
		_ = term.CloseWrite()
	}()

	_, _ = io.Copy(s.ch, term)

	// The output side ended: either the process exited, or the SSH channel
	// died and the write failed. Wait briefly for a clean exit; if the process
	// is still alive the client is gone, so terminate it rather than orphaning
	// a shell inside the service.
	waited := make(chan error, 1)
	go func() { waited <- term.Wait() }()

	var waitErr error
	select {
	case waitErr = <-waited:
	case <-time.After(2 * time.Second):
		_ = term.Close()
		waitErr = <-waited
	}
	_ = term.Close()
	s.finish(exitCodeOf(waitErr))
}

// closeTerm terminates the terminal exactly once, unblocking bridge.
func (s *session) closeTerm() {
	s.mu.Lock()
	term := s.term
	s.mu.Unlock()
	if term != nil {
		_ = term.Close()
	}
}

func (s *session) signal(name string) {
	s.mu.Lock()
	term := s.term
	s.mu.Unlock()
	if term == nil {
		return
	}
	if err := term.Signal(name); err != nil {
		log.Printf("[ssh] signal %s: %v", name, err)
	}
}

// exitCodeOf converts a process result into the uint32 carried by the SSH
// exit-status request. A signal death reports -1 from ExitCode, which must not
// be truncated to 4294967295.
func exitCodeOf(err error) uint32 {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return uint32(code)
		}
	}
	return 255
}

func (s *session) finish(status uint32) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	_, _ = s.ch.SendRequest("exit-status", false, ssh.Marshal(&exitStatus{Status: status}))
	_ = s.ch.Close()
}
