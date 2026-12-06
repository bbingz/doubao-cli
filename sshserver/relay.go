package sshserver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// RelayConfig describes an outbound SSH connection to an operator-controlled
// relay. The relay exposes the agent's SSH server on its own address, which is
// how hosts behind NAT or a firewall become reachable with a normal ssh client.
type RelayConfig struct {
	Addr       string // [user@]host:port
	User       string // used when Addr has no user@ prefix
	Password   string
	KeyPath    string
	KnownHosts string
	BindAddr   string
	BindPort   uint32
	// Insecure allows dialing a relay without a pinned host key. Off by
	// default: an outbound relay carries credentials and forwarded sessions.
	Insecure bool
}

const (
	relayMinBackoff = 5 * time.Second
	relayMaxBackoff = 2 * time.Minute
)

func (s *Server) StartRelay(ctx context.Context, localAddr string) {
	if strings.TrimSpace(s.cfg.Relay.Addr) == "" {
		return
	}
	go s.relayLoop(ctx, localAddr)
}

func (s *Server) relayLoop(ctx context.Context, localAddr string) {
	backoff := relayMinBackoff
	for ctx.Err() == nil {
		connected, err := s.relayOnce(ctx, localAddr)
		if err != nil {
			log.Printf("[ssh] relay %s: %v", s.cfg.Relay.Addr, err)
		}
		if connected {
			backoff = relayMinBackoff
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < relayMaxBackoff {
			backoff *= 2
			if backoff > relayMaxBackoff {
				backoff = relayMaxBackoff
			}
		}
	}
}

// relayOnce dials the relay and forwards accepted connections to localAddr
// until the tunnel breaks.
func (s *Server) relayOnce(ctx context.Context, localAddr string) (connected bool, err error) {
	rc := s.cfg.Relay
	user, hostport := splitRelayAddr(rc.Addr, rc.User)
	if user == "" || hostport == "" {
		return false, errors.New("relay address must be [user@]host:port")
	}

	auth, err := relayAuth(rc)
	if err != nil {
		return false, err
	}
	hostKey, err := relayHostKey(rc)
	if err != nil {
		return false, err
	}

	dialer := net.Dialer{Timeout: 15 * time.Second}
	netConn, err := dialer.DialContext(ctx, "tcp", hostport)
	if err != nil {
		return false, err
	}

	client, chans, reqs, err := ssh.NewClientConn(netConn, hostport, &ssh.ClientConfig{
		User:            user,
		Auth:            auth,
		HostKeyCallback: hostKey,
		Timeout:         15 * time.Second,
	})
	if err != nil {
		_ = netConn.Close()
		return false, fmt.Errorf("handshake: %w", err)
	}
	conn := ssh.NewClient(client, chans, reqs)
	defer conn.Close()
	connected = true

	bind := net.JoinHostPort(defaultBindAddr(rc.BindAddr), strconv.Itoa(int(rc.BindPort)))
	listener, err := conn.Listen("tcp", bind)
	if err != nil {
		return true, fmt.Errorf("remote listen %s: %w", bind, err)
	}
	defer listener.Close()

	tcpAddr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		log.Printf("[ssh] relay %s ready on %s", hostport, listener.Addr())
	} else if isLoopbackBind(rc.BindAddr) {
		log.Printf("[ssh] relay %s bound loopback %s on the relay; reach it from the relay host, or set --ssh-relay-host 0.0.0.0 to publish it", hostport, listener.Addr())
	} else {
		log.Printf("[ssh] relay %s published on %s (ssh -p %d <relay-user>@%s)", hostport, listener.Addr(), tcpAddr.Port, relayHostOnly(hostport))
	}

	done := make(chan struct{})
	defer close(done)
	go relayKeepalive(conn, done)

	for {
		remote, err := listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return true, ctx.Err()
			default:
			}
			return true, err
		}
		go func(c net.Conn) {
			local, err := net.DialTimeout("tcp", localAddr, dialTimeout)
			if err != nil {
				_ = c.Close()
				return
			}
			pipeStream(c, local)
		}(remote)
	}
}

func relayKeepalive(conn *ssh.Client, done <-chan struct{}) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if _, _, err := conn.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				_ = conn.Close()
				return
			}
		}
	}
}

func relayAuth(rc RelayConfig) ([]ssh.AuthMethod, error) {
	var methods []ssh.AuthMethod
	if rc.KeyPath != "" {
		raw, err := os.ReadFile(rc.KeyPath)
		if err != nil {
			return nil, fmt.Errorf("relay key: %w", err)
		}
		signer, err := ssh.ParsePrivateKey(raw)
		if err != nil {
			return nil, fmt.Errorf("relay key: %w", err)
		}
		methods = append(methods, ssh.PublicKeys(signer))
	}
	if rc.Password != "" {
		methods = append(methods, ssh.Password(rc.Password))
	}
	if len(methods) == 0 {
		return nil, errors.New("no relay credentials (set --ssh-relay-key or --ssh-relay-password)")
	}
	return methods, nil
}

func relayHostKey(rc RelayConfig) (ssh.HostKeyCallback, error) {
	if rc.KnownHosts != "" {
		return knownhosts.New(rc.KnownHosts)
	}
	if rc.Insecure {
		log.Printf("[ssh] relay host key verification disabled by --ssh-relay-insecure")
		return ssh.InsecureIgnoreHostKey(), nil
	}
	return nil, errors.New("relay host key is not pinned: set --ssh-relay-known-hosts (or --ssh-relay-insecure in a lab)")
}

func splitRelayAddr(addr, defaultUser string) (string, string) {
	addr = strings.TrimSpace(addr)
	user := strings.TrimSpace(defaultUser)
	if at := strings.LastIndex(addr, "@"); at >= 0 {
		user = addr[:at]
		addr = addr[at+1:]
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return "", ""
	}
	return user, addr
}

func defaultBindAddr(addr string) string {
	if strings.TrimSpace(addr) == "" {
		return "127.0.0.1"
	}
	return addr
}

func isLoopbackBind(addr string) bool {
	addr = strings.TrimSpace(addr)
	return addr == "" || addr == "127.0.0.1" || addr == "localhost" || addr == "::1"
}

func relayHostOnly(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return hostport
	}
	return host
}
