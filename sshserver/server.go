// Package sshserver embeds a small SSH server into the agent so an operator can
// open a real SSH session (shell, exec, local/remote port forwarding) instead
// of only the panel's WebSocket terminal.
//
// It is intentionally independent from the panel: it listens on its own socket
// and authenticates with an authorized_keys file, a password/bcrypt hash, or a
// generated password stored next to the binary. When --disable-web-ssh is set
// the whole remote-control surface (panel terminal and this server) stays off.
package sshserver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/ssh"

	"github.com/komari-monitor/komari-agent/internal/brand"
	"github.com/komari-monitor/komari-agent/internal/securefile"
)

// Config is the runtime configuration of the embedded SSH server.
type Config struct {
	Listen         string
	HostKeyPath    string
	AuthorizedKeys string
	Password       string
	Banner         string
	IdleTimeout    time.Duration
	MaxAuthTries   int

	Relay RelayConfig
}

// Server owns the listening socket and the SSH host key.
type Server struct {
	cfg      Config
	hostKey  ssh.Signer
	authKeys map[string]authorizedKey
	password string
}

const handshakeTimeout = 30 * time.Second

// Start launches the SSH server (and the optional reverse relay) in the
// background and returns immediately. An empty listen address disables both.
func Start(ctx context.Context, cfg Config) {
	if strings.TrimSpace(cfg.Listen) == "" {
		if cfg.Relay.Addr != "" {
			log.Printf("[ssh] relay configured but --ssh-listen is empty; relay disabled")
		}
		return
	}

	srv, err := New(cfg)
	if err != nil {
		log.Printf("[ssh] disabled: %v", err)
		return
	}

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		log.Printf("[ssh] listen %s failed: %v", cfg.Listen, err)
		return
	}
	log.Printf("[ssh] listening on %s (auth: %s)", ln.Addr(), cfg.authSummary())

	go srv.Serve(ctx, ln)
	go srv.StartRelay(ctx, ln.Addr().String())
}

// authSummary is only used for log messages.
func (c Config) authSummary() string {
	switch {
	case c.AuthorizedKeys != "" && c.Password != "":
		return "authorized_keys+password"
	case c.AuthorizedKeys != "":
		return "authorized_keys"
	default:
		return "password"
	}
}

// New builds a server: it loads or creates the host key and resolves the
// authentication material.
func New(cfg Config) (*Server, error) {
	if cfg.Banner == "" {
		cfg.Banner = defaultBanner
	}
	if cfg.MaxAuthTries <= 0 {
		cfg.MaxAuthTries = 6
	}

	hostKey, err := loadOrCreateHostKey(cfg.HostKeyPath)
	if err != nil {
		return nil, fmt.Errorf("host key: %w", err)
	}

	s := &Server{cfg: cfg, hostKey: hostKey, authKeys: map[string]authorizedKey{}}

	if cfg.AuthorizedKeys != "" {
		keys, err := loadAuthorizedKeys(cfg.AuthorizedKeys)
		if err != nil {
			// Fail closed: a broken key file must not silently downgrade the
			// host to password authentication.
			return nil, fmt.Errorf("authorized_keys %s: %w", cfg.AuthorizedKeys, err)
		}
		s.authKeys = keys
		log.Printf("[ssh] loaded %d authorized key(s) from %s", len(keys), cfg.AuthorizedKeys)
	}

	switch {
	case cfg.Password != "":
		s.password = cfg.Password
	case len(s.authKeys) > 0:
		// Key-only access is the safest default once keys exist.
	default:
		password, path, err := generatePassword()
		if err != nil {
			return nil, fmt.Errorf("generate password: %w", err)
		}
		s.password = password
		log.Printf("[ssh] generated password written to %s", path)
	}
	return s, nil
}

const defaultBanner = "SSH-2.0-OpenSSH_9.6p1"

func (s *Server) serverConfig() *ssh.ServerConfig {
	cfg := &ssh.ServerConfig{
		ServerVersion: s.cfg.Banner,
		MaxAuthTries:  s.cfg.MaxAuthTries,
		PasswordCallback: func(conn ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			if s.password == "" {
				return nil, errors.New("password authentication disabled")
			}
			if checkPassword(s.password, password) {
				return &ssh.Permissions{}, nil
			}
			log.Printf("[ssh] password auth failed for %q from %s", conn.User(), conn.RemoteAddr())
			return nil, errors.New("invalid credentials")
		},
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			entry, ok := s.authKeys[string(key.Marshal())]
			if !ok {
				log.Printf("[ssh] public key rejected for %q from %s", conn.User(), conn.RemoteAddr())
				return nil, errors.New("unknown key")
			}
			if !entry.opts.allowsFrom(conn.RemoteAddr()) {
				log.Printf("[ssh] key from %s rejected by from= restriction", conn.RemoteAddr())
				return nil, errors.New("source address not allowed")
			}
			return entry.opts.permissions(), nil
		},
	}
	cfg.AddHostKey(s.hostKey)
	return cfg
}

func checkPassword(stored string, supplied []byte) bool {
	// bcrypt hashes are self-describing; everything else is compared verbatim
	// in constant time.
	if strings.HasPrefix(stored, "$2a$") || strings.HasPrefix(stored, "$2b$") || strings.HasPrefix(stored, "$2y$") {
		return bcrypt.CompareHashAndPassword([]byte(stored), supplied) == nil
	}
	return subtle.ConstantTimeCompare([]byte(stored), supplied) == 1
}

// Serve accepts connections until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) {
	cfg := s.serverConfig()
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	var wg sync.WaitGroup
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				wg.Wait()
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			log.Printf("[ssh] accept: %v", err)
			return
		}
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			s.handleConn(c, cfg)
		}(conn)
	}
}

func (s *Server) handleConn(raw net.Conn, cfg *ssh.ServerConfig) {
	defer raw.Close()

	var idle *idleConn
	if s.cfg.IdleTimeout > 0 {
		// The refresh stays off until the handshake completes, so a slow or
		// malicious pre-auth client cannot stretch the 30s handshake bound.
		idle = &idleConn{Conn: raw, timeout: s.cfg.IdleTimeout}
		raw = idle
	}
	// Bound the handshake so a half-open probe cannot pin goroutines forever.
	_ = raw.SetDeadline(time.Now().Add(handshakeTimeout))

	conn, chans, reqs, err := ssh.NewServerConn(raw, cfg)
	if err != nil {
		return
	}
	defer conn.Close()

	// Re-arm the socket deadline after the handshake. Clearing it while the
	// library is already blocked in Read would disable the idle timeout for as
	// long as the connection stays quiet.
	if idle != nil {
		idle.armed.Store(true)
		_ = raw.SetDeadline(time.Now().Add(s.cfg.IdleTimeout))
	} else {
		_ = raw.SetDeadline(time.Time{})
	}

	perms := permissionsOf(conn.Permissions)
	log.Printf("[ssh] session from %s (%s)", conn.RemoteAddr(), conn.User())

	go s.handleGlobalRequests(conn, reqs, perms)

	var wg sync.WaitGroup
	for newChan := range chans {
		switch newChan.ChannelType() {
		case "session":
			wg.Add(1)
			go func(nc ssh.NewChannel) {
				defer wg.Done()
				s.handleSession(conn, nc, perms)
			}(newChan)
		case "direct-tcpip":
			wg.Add(1)
			go func(nc ssh.NewChannel) {
				defer wg.Done()
				handleDirectTCPIP(nc, perms)
			}(newChan)
		default:
			_ = newChan.Reject(ssh.UnknownChannelType, "unsupported channel type")
		}
	}
	wg.Wait()
}

// idleConn refreshes the socket deadline on every successful read/write once
// it is armed, so an active session is never dropped but a silent one is.
type idleConn struct {
	net.Conn
	timeout time.Duration
	armed   atomic.Bool
}

func (c *idleConn) Read(p []byte) (int, error) {
	if c.armed.Load() {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
	}
	return c.Conn.Read(p)
}

func (c *idleConn) Write(p []byte) (int, error) {
	if c.armed.Load() {
		_ = c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
	}
	return c.Conn.Write(p)
}

func loadOrCreateHostKey(path string) (ssh.Signer, error) {
	if path == "" {
		path = filepath.Join(StateDir(), "ssh_host_ed25519")
	}

	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		return ssh.ParsePrivateKey(data)
	case !os.IsNotExist(err):
		// A sharing violation or a permission problem must not mint a new key:
		// that would break every known_hosts entry the operators hold.
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, brand.Name)
	if err != nil {
		return nil, err
	}
	data = pem.EncodeToMemory(block)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	if err := securefile.Secure(path); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("restrict %s: %w", path, err)
	}
	return ssh.ParsePrivateKey(data)
}

func loadAuthorizedKeys(path string) (map[string]authorizedKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	keys := map[string]authorizedKey{}
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		entry, err := parseAuthorizedKeyLine(line)
		if err != nil {
			log.Printf("[ssh] skipping line %d in %s: %v", i+1, path, err)
			continue
		}
		keys[string(entry.pub.Marshal())] = entry
	}
	if len(keys) == 0 {
		return nil, errors.New("no usable public keys")
	}
	return keys, nil
}

// StateDir is where the host key, the generated password and other runtime
// state live. It is a stable per-machine location (not the install directory),
// so reinstalling or moving the binary keeps the SSH identity, and it can be
// redirected with AGENT_STATE_DIR.
func StateDir() string {
	if dir := strings.TrimSpace(os.Getenv("AGENT_STATE_DIR")); dir != "" {
		return dir
	}
	switch runtime.GOOS {
	case "windows":
		if dir := os.Getenv("ProgramData"); dir != "" {
			return filepath.Join(dir, brand.ConfigDir)
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, "Library", "Application Support", brand.ConfigDir)
		}
	default:
		if os.Geteuid() == 0 {
			return filepath.Join("/var/lib", brand.ConfigDir)
		}
		if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
			return filepath.Join(dir, brand.ConfigDir)
		}
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, ".local", "state", brand.ConfigDir)
		}
	}
	return filepath.Join(os.TempDir(), brand.ConfigDir)
}

const passwordAlphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

func generatePassword() (string, string, error) {
	password := make([]byte, 24)
	// Rejection sampling keeps the distribution flat (a plain modulo biases the
	// first characters toward the start of the alphabet).
	buf := make([]byte, 1)
	limit := byte(256 - (256 % len(passwordAlphabet)))
	for i := 0; i < len(password); {
		if _, err := rand.Read(buf); err != nil {
			return "", "", err
		}
		if buf[0] >= limit {
			continue
		}
		password[i] = passwordAlphabet[int(buf[0])%len(passwordAlphabet)]
		i++
	}

	dir := StateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, "access.txt")
	body := fmt.Sprintf("%s generated SSH access\nuser: any\npassword: %s\n", brand.DisplayName, password)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", "", err
	}
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", "", err
	}
	if err := securefile.Secure(path); err != nil {
		// Without a restricted DACL the password would be readable by every
		// local user, which is a SYSTEM shell. Refuse rather than leak it.
		_ = os.Remove(path)
		return "", "", fmt.Errorf("restrict %s: %w", path, err)
	}
	return string(password), path, nil
}
