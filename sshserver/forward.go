package sshserver

import (
	"io"
	"log"
	"net"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

type directTCPIPPayload struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

type tcpipForwardPayload struct {
	BindAddr string
	BindPort uint32
}

type tcpipForwardReply struct {
	Port uint32
}

type forwardedTCPIPPayload struct {
	Addr       string
	Port       uint32
	OriginAddr string
	OriginPort uint32
}

const dialTimeout = 10 * time.Second

// handleDirectTCPIP implements `ssh -L` / `ssh -D`: the client asks the agent
// to open a TCP connection into the network it can reach.
func handleDirectTCPIP(newChan ssh.NewChannel, opts keyOptions) {
	if opts.noForward {
		_ = newChan.Reject(ssh.Prohibited, "port forwarding disabled for this key")
		return
	}
	var p directTCPIPPayload
	if err := ssh.Unmarshal(newChan.ExtraData(), &p); err != nil {
		_ = newChan.Reject(ssh.ConnectionFailed, "malformed direct-tcpip payload")
		return
	}
	target := net.JoinHostPort(p.DestAddr, strconv.Itoa(int(p.DestPort)))
	conn, err := net.DialTimeout("tcp", target, dialTimeout)
	if err != nil {
		log.Printf("[ssh] direct-tcpip %s: %v", target, err)
		_ = newChan.Reject(ssh.ConnectionFailed, err.Error())
		return
	}

	ch, reqs, err := newChan.Accept()
	if err != nil {
		_ = conn.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	pipeStream(conn, ch)
}

// handleGlobalRequests serves `ssh -R` (tcpip-forward) and keepalives.
func (s *Server) handleGlobalRequests(conn *ssh.ServerConn, reqs <-chan *ssh.Request, opts keyOptions) {
	forwards := map[string]net.Listener{}
	defer func() {
		for _, ln := range forwards {
			_ = ln.Close()
		}
	}()

	for req := range reqs {
		switch req.Type {
		case "tcpip-forward":
			if opts.noForward {
				_ = req.Reply(false, nil)
				continue
			}
			var p tcpipForwardPayload
			if err := ssh.Unmarshal(req.Payload, &p); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			addr := net.JoinHostPort(normalizeBindAddr(p.BindAddr), strconv.Itoa(int(p.BindPort)))
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				log.Printf("[ssh] remote forward %s: %v", addr, err)
				_ = req.Reply(false, nil)
				continue
			}

			actualPort := p.BindPort
			if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
				actualPort = uint32(tcpAddr.Port)
			}
			forwards[forwardKey(p.BindAddr, p.BindPort)] = ln
			if p.BindPort == 0 {
				// Only a port-0 request gets the assigned port back. OpenSSH
				// fatals the session when a reply to an explicit port carries
				// trailing bytes (RFC 4254 §7.1, ssh_confirm_remote_forward).
				forwards[forwardKey(p.BindAddr, actualPort)] = ln
				_ = req.Reply(true, ssh.Marshal(&tcpipForwardReply{Port: actualPort}))
			} else {
				_ = req.Reply(true, nil)
			}
			log.Printf("[ssh] remote forward %s -> client", ln.Addr())
			go acceptRemoteForward(conn, ln, p.BindAddr, actualPort)

		case "cancel-tcpip-forward":
			var p tcpipForwardPayload
			if err := ssh.Unmarshal(req.Payload, &p); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			key := forwardKey(p.BindAddr, p.BindPort)
			if ln, ok := forwards[key]; ok {
				_ = ln.Close()
				// A port-0 forward is indexed under both the requested and the
				// assigned port; drop every alias of this listener.
				for alias, listener := range forwards {
					if listener == ln {
						delete(forwards, alias)
					}
				}
				_ = req.Reply(true, nil)
				continue
			}
			_ = req.Reply(false, nil)

		case "keepalive@openssh.com":
			_ = req.Reply(true, nil)

		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func forwardKey(addr string, port uint32) string {
	return net.JoinHostPort(addr, strconv.Itoa(int(port)))
}

// normalizeBindAddr maps the wildcard spellings clients send ("", "*") onto a
// real listen address; net.Listen rejects "*" but accepts an empty host.
func normalizeBindAddr(addr string) string {
	switch addr {
	case "", "*":
		return ""
	case "0.0.0.0", "::":
		return addr
	default:
		return addr
	}
}

// acceptRemoteForward accepts connections on the agent side and hands them to
// the SSH client over "forwarded-tcpip" channels.
func acceptRemoteForward(conn *ssh.ServerConn, ln net.Listener, bindAddr string, bindPort uint32) {
	for {
		remote, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			payload := ssh.Marshal(&forwardedTCPIPPayload{
				Addr:       bindAddr,
				Port:       bindPort,
				OriginAddr: c.RemoteAddr().(*net.TCPAddr).IP.String(),
				OriginPort: uint32(c.RemoteAddr().(*net.TCPAddr).Port),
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

// pipeStream copies both directions and half-closes each side as soon as the
// opposite direction reaches EOF. Tearing both down on the first EOF truncates
// replies to clients that half-close after sending their request (ssh -W,
// curl over ssh -L, HTTP/1.0, ...).
func pipeStream(a, b io.ReadWriteCloser) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		closeWrite(a)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		closeWrite(b)
	}()
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

// closeWrite shuts down the write half when the type supports it, so the peer
// sees a clean EOF instead of a reset.
func closeWrite(v io.ReadWriteCloser) {
	if cw, ok := v.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}
