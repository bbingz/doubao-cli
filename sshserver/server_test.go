package sshserver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func newTestServer(t *testing.T, cfg Config) (*Server, string) {
	t.Helper()
	t.Setenv("AGENT_STATE_DIR", t.TempDir())

	if cfg.HostKeyPath == "" {
		cfg.HostKeyPath = filepath.Join(t.TempDir(), "host_ed25519")
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Serve(ctx, ln)
	return srv, ln.Addr().String()
}

func dialPassword(t *testing.T, addr, password string) *ssh.Client {
	t.Helper()
	client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            "test",
		Auth:            []ssh.AuthMethod{ssh.Password(password)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// TestTCPIPForwardReplyShape pins the RFC 4254 §7.1 rule that OpenSSH enforces:
// the assigned port is only present when the client asked for port 0. A stray
// uint32 for an explicit port makes `ssh -R 2222:...` fatal the whole session.
func TestTCPIPForwardReplyShape(t *testing.T) {
	_, addr := newTestServer(t, Config{Listen: "127.0.0.1:0", Password: "pw"})
	client := dialPassword(t, addr, "pw")

	free := freePort(t)
	ok, payload, err := client.SendRequest("tcpip-forward", true,
		ssh.Marshal(&tcpipForwardPayload{BindAddr: "127.0.0.1", BindPort: uint32(free)}))
	if err != nil || !ok {
		t.Fatalf("tcpip-forward explicit port failed: ok=%v err=%v", ok, err)
	}
	if len(payload) != 0 {
		t.Fatalf("reply to an explicit port must be empty, got %d bytes", len(payload))
	}

	ok, payload, err = client.SendRequest("tcpip-forward", true,
		ssh.Marshal(&tcpipForwardPayload{BindAddr: "127.0.0.1", BindPort: 0}))
	if err != nil || !ok {
		t.Fatalf("tcpip-forward port 0 failed: ok=%v err=%v", ok, err)
	}
	var reply tcpipForwardReply
	if err := ssh.Unmarshal(payload, &reply); err != nil {
		t.Fatalf("port-0 reply must carry the assigned port: %v", err)
	}
	if reply.Port == 0 {
		t.Fatal("port-0 reply carried port 0")
	}
}

// TestAuthorizedKeysFailClosed: a configured but unreadable key file must stop
// the server instead of silently falling back to a generated password.
func TestAuthorizedKeysFailClosed(t *testing.T) {
	t.Setenv("AGENT_STATE_DIR", t.TempDir())
	_, err := New(Config{
		HostKeyPath:    filepath.Join(t.TempDir(), "host_ed25519"),
		AuthorizedKeys: filepath.Join(t.TempDir(), "missing_authorized_keys"),
	})
	if err == nil {
		t.Fatal("expected an error for a missing authorized_keys file")
	}
}

// TestExecStdinEOF: `echo hi | ssh host cat` must terminate. The client's EOF
// has to close the child's stdin, otherwise cat waits forever.
func TestExecStdinEOF(t *testing.T) {
	_, addr := newTestServer(t, Config{Listen: "127.0.0.1:0", Password: "pw"})
	client := dialPassword(t, addr, "pw")

	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	defer session.Close()

	stdin, err := session.StdinPipe()
	if err != nil {
		t.Fatalf("stdin: %v", err)
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout: %v", err)
	}
	if err := session.Start("cat"); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := stdin.Write([]byte("hello-eof\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := stdin.Close(); err != nil { // sends EOF on the channel
		t.Fatalf("close stdin: %v", err)
	}

	done := make(chan string, 1)
	go func() {
		out, _ := io.ReadAll(stdout)
		done <- string(out)
	}()
	select {
	case out := <-done:
		if out != "hello-eof\n" {
			t.Fatalf("unexpected output %q", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cat did not exit after stdin EOF")
	}

	if err := session.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
}

// TestExecExitStatus checks that the child's exit code reaches the client.
func TestExecExitStatus(t *testing.T) {
	_, addr := newTestServer(t, Config{Listen: "127.0.0.1:0", Password: "pw"})
	client := dialPassword(t, addr, "pw")

	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	defer session.Close()

	err = session.Run("exit 7")
	var exitErr *ssh.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected an exit error, got %v", err)
	}
	if exitErr.ExitStatus() != 7 {
		t.Fatalf("exit status = %d, want 7", exitErr.ExitStatus())
	}
}

// TestSignalRequestTerminatesExec: without a PTY the client sends RFC 4254
// signal requests instead of ^C bytes, so a long command must die on SIGINT.
func TestSignalRequestTerminatesExec(t *testing.T) {
	_, addr := newTestServer(t, Config{Listen: "127.0.0.1:0", Password: "pw"})
	client := dialPassword(t, addr, "pw")

	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	defer session.Close()

	if err := session.Start("sleep 30"); err != nil {
		t.Fatalf("start: %v", err)
	}
	time.Sleep(300 * time.Millisecond)

	done := make(chan error, 1)
	go func() { done <- session.Wait() }()

	if err := session.Signal(ssh.SIGINT); err != nil {
		t.Fatalf("signal: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("SIGINT request did not terminate the command")
	}
}

// TestKeyOptionsEnforced proves that authorized_keys restrictions survive: a
// forced command replaces the client's command, no-pty rejects a PTY request,
// and a from= restriction rejects the wrong source address.
func TestKeyOptionsEnforced(t *testing.T) {
	dir := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("public key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}

	keys := filepath.Join(dir, "authorized_keys")
	line := `command="echo forced",no-pty,no-port-forwarding,from="127.0.0.1/32" ` +
		string(ssh.MarshalAuthorizedKey(sshPub))
	if err := os.WriteFile(keys, []byte(line), 0o600); err != nil {
		t.Fatalf("write keys: %v", err)
	}

	_, addr := newTestServer(t, Config{
		Listen:         "127.0.0.1:0",
		AuthorizedKeys: keys,
	})

	client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            "test",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	defer session.Close()

	out, err := session.Output("echo from-client")
	if err != nil {
		t.Fatalf("output: %v", err)
	}
	if string(out) != "forced\n" {
		t.Fatalf("forced command not applied, got %q", out)
	}

	if err := session.RequestPty("xterm", 80, 24, ssh.TerminalModes{}); err == nil {
		t.Fatal("no-pty was not enforced")
	}

	ok, _, err := client.SendRequest("tcpip-forward", true,
		ssh.Marshal(&tcpipForwardPayload{BindAddr: "127.0.0.1", BindPort: 0}))
	if err != nil {
		t.Fatalf("tcpip-forward request: %v", err)
	}
	if ok {
		t.Fatal("no-port-forwarding was not enforced")
	}
}

// TestNoPTYKeyGetsNoTerminal: with `no-pty` (directly or via `restrict`) a
// shell request must run on pipes. A client that skips pty-req must still see
// "not a tty", otherwise the option is cosmetic.
func TestNoPTYKeyGetsNoTerminal(t *testing.T) {
	for _, options := range []string{"no-pty", "restrict"} {
		t.Run(options, func(t *testing.T) {
			dir := t.TempDir()
			pub, priv, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatalf("keygen: %v", err)
			}
			sshPub, _ := ssh.NewPublicKey(pub)
			signer, _ := ssh.NewSignerFromKey(priv)

			keys := filepath.Join(dir, "authorized_keys")
			line := options + " " + string(ssh.MarshalAuthorizedKey(sshPub))
			if err := os.WriteFile(keys, []byte(line), 0o600); err != nil {
				t.Fatalf("write keys: %v", err)
			}

			_, addr := newTestServer(t, Config{Listen: "127.0.0.1:0", AuthorizedKeys: keys})
			client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
				User:            "test",
				Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(),
				Timeout:         5 * time.Second,
			})
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer client.Close()

			session, err := client.NewSession()
			if err != nil {
				t.Fatalf("session: %v", err)
			}
			defer session.Close()

			if err := session.RequestPty("xterm", 80, 24, ssh.TerminalModes{}); err == nil {
				t.Fatalf("%s: pty was granted", options)
			}

			stdin, err := session.StdinPipe()
			if err != nil {
				t.Fatalf("stdin: %v", err)
			}
			out, err := session.StdoutPipe()
			if err != nil {
				t.Fatalf("stdout: %v", err)
			}
			if err := session.Shell(); err != nil {
				t.Fatalf("shell: %v", err)
			}
			if _, err := stdin.Write([]byte("tty; exit\n")); err != nil {
				t.Fatalf("write: %v", err)
			}
			_ = stdin.Close()

			result := make(chan string, 1)
			go func() {
				b, _ := io.ReadAll(out)
				result <- string(b)
			}()
			select {
			case got := <-result:
				if !strings.Contains(got, "not a tty") {
					t.Fatalf("%s: shell got a terminal, output %q", options, got)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: shell did not exit", options)
			}
		})
	}
}

// TestFromRestrictionRejectsOtherSources uses a /32 that excludes loopback.
func TestFromRestrictionRejectsOtherSources(t *testing.T) {
	dir := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)

	keys := filepath.Join(dir, "authorized_keys")
	line := `from="10.0.0.0/8" ` + string(ssh.MarshalAuthorizedKey(sshPub))
	if err := os.WriteFile(keys, []byte(line), 0o600); err != nil {
		t.Fatalf("write keys: %v", err)
	}

	_, addr := newTestServer(t, Config{Listen: "127.0.0.1:0", AuthorizedKeys: keys})

	client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            "test",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err == nil {
		_ = client.Close()
		t.Fatal("from= restriction did not reject 127.0.0.1")
	}
}

// TestIdleTimeoutClosesConnection is a smoke test for the deadline plumbing.
func TestIdleTimeoutClosesConnection(t *testing.T) {
	_, addr := newTestServer(t, Config{
		Listen:      "127.0.0.1:0",
		Password:    "pw",
		IdleTimeout: 300 * time.Millisecond,
	})
	client := dialPassword(t, addr, "pw")

	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	defer session.Close()

	// No traffic: the server must drop the socket and the client's next call
	// must fail instead of hanging.
	time.Sleep(700 * time.Millisecond)
	if _, err := session.Output("echo alive"); err == nil {
		t.Fatal("expected the idle connection to be closed")
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	p, _ := strconv.Atoi(port)
	return p
}
