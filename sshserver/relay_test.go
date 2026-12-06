package sshserver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/ssh"
)

// startFakeRelay runs a minimal SSH server that implements tcpip-forward the
// way an operator's relay does: it binds a port and pipes every accepted
// connection back to the agent over a forwarded-tcpip channel.
func startFakeRelay(t *testing.T) (string, <-chan string) {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			if string(password) == "relaypw" {
				return nil, nil
			}
			return nil, errors.New("bad relay password")
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("relay listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	ports := make(chan string, 1)

	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			go func(raw net.Conn) {
				conn, chans, reqs, err := ssh.NewServerConn(raw, cfg)
				if err != nil {
					_ = raw.Close()
					return
				}
				defer conn.Close()

				go func() {
					for req := range reqs {
						if req.Type != "tcpip-forward" {
							if req.WantReply {
								_ = req.Reply(false, nil)
							}
							continue
						}
						var p tcpipForwardPayload
						if err := ssh.Unmarshal(req.Payload, &p); err != nil {
							_ = req.Reply(false, nil)
							continue
						}
						fwdLn, err := net.Listen("tcp", "127.0.0.1:0")
						if err != nil {
							_ = req.Reply(false, nil)
							continue
						}
						port := uint32(fwdLn.Addr().(*net.TCPAddr).Port)
						_ = req.Reply(true, ssh.Marshal(&tcpipForwardReply{Port: port}))
						ports <- fwdLn.Addr().String()

						go forwardToClient(conn, fwdLn, port)
					}
				}()

				for nc := range chans {
					_ = nc.Reject(ssh.UnknownChannelType, "relay only forwards")
				}
			}(raw)
		}
	}()

	return ln.Addr().String(), ports
}

func forwardToClient(conn *ssh.ServerConn, ln net.Listener, port uint32) {
	for {
		remote, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			origin := c.RemoteAddr().(*net.TCPAddr)
			payload := ssh.Marshal(&forwardedTCPIPPayload{
				Addr:       "127.0.0.1",
				Port:       port,
				OriginAddr: origin.IP.String(),
				OriginPort: uint32(origin.Port),
			})
			ch, reqs, err := conn.OpenChannel("forwarded-tcpip", payload)
			if err != nil {
				return
			}
			go ssh.DiscardRequests(reqs)
			pipeStream(c, ch)
		}(remote)
	}
}

// TestRelayEndToEnd proves that an agent behind NAT becomes reachable through
// the relay: relay -> forwarded-tcpip -> local SSH server -> exec.
func TestRelayEndToEnd(t *testing.T) {
	dir := t.TempDir()
	srv, err := New(Config{
		Listen:      "127.0.0.1:0",
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		Password:    "agentpw",
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}

	sshLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("agent listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Serve(ctx, sshLn)

	relayAddr, ports := startFakeRelay(t)
	srv.cfg.Relay = RelayConfig{
		Addr:     "relay@" + relayAddr,
		Password: "relaypw",
		BindAddr: "127.0.0.1",
		Insecure: true,
	}
	go srv.relayLoop(ctx, sshLn.Addr().String())

	var exposed string
	select {
	case exposed = <-ports:
	case <-time.After(10 * time.Second):
		t.Fatal("relay never requested a remote forward")
	}

	client, err := ssh.Dial("tcp", exposed, &ssh.ClientConfig{
		User:            "operator",
		Auth:            []ssh.AuthMethod{ssh.Password("agentpw")},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial through relay: %v", err)
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	defer session.Close()
	out, err := session.CombinedOutput("echo relay-ok")
	if err != nil {
		t.Fatalf("exec through relay: %v", err)
	}
	if string(out) != "relay-ok\n" {
		t.Fatalf("unexpected output %q", out)
	}
}

// TestPasswordAndBcryptAuth checks both the plaintext and the bcrypt paths.
func TestPasswordAndBcryptAuth(t *testing.T) {
	hash, err := bcryptHash("hunter2")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	cases := []struct {
		stored   string
		supplied string
		want     bool
	}{
		{"hunter2", "hunter2", true},
		{"hunter2", "hunter3", false},
		{hash, "hunter2", true},
		{hash, "nope", false},
	}
	for _, tc := range cases {
		if got := checkPassword(tc.stored, []byte(tc.supplied)); got != tc.want {
			t.Fatalf("checkPassword(%q,%q) = %v, want %v", tc.stored, tc.supplied, got, tc.want)
		}
	}
}

// TestGeneratedPasswordIsRestricted makes sure the fallback credential file is
// not group/world readable.
func TestGeneratedPasswordIsRestricted(t *testing.T) {
	password, path, err := generatePassword()
	if err != nil {
		t.Fatalf("generatePassword: %v", err)
	}
	if len(password) != 24 {
		t.Fatalf("unexpected password length %d", len(password))
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("password file is too permissive: %v", fi.Mode())
	}
}

func bcryptHash(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(b), err
}
