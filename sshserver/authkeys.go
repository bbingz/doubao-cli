package sshserver

import (
	"fmt"
	"net"
	"path"
	"strings"

	"golang.org/x/crypto/ssh"
)

// authorizedKey is one line of an OpenSSH authorized_keys file, including the
// restrictions that OpenSSH would enforce. golang.org/x/crypto drops the option
// field entirely, so keys marked `no-pty` or `from=` would otherwise get an
// unrestricted shell.
type authorizedKey struct {
	pub  ssh.PublicKey
	opts keyOptions
}

type keyOptions struct {
	from      []string
	command   string
	noPTY     bool
	noForward bool
}

const (
	permFrom      = "doubao/from"
	permCommand   = "doubao/command"
	permNoPTY     = "doubao/no-pty"
	permNoForward = "doubao/no-port-forwarding"
)

// permissions turns the key options into the map carried by ssh.Permissions.
func (o keyOptions) permissions() *ssh.Permissions {
	ext := map[string]string{}
	if len(o.from) > 0 {
		ext[permFrom] = strings.Join(o.from, ",")
	}
	if o.command != "" {
		ext[permCommand] = o.command
	}
	if o.noPTY {
		ext[permNoPTY] = "1"
	}
	if o.noForward {
		ext[permNoForward] = "1"
	}
	return &ssh.Permissions{Extensions: ext}
}

func permissionsOf(perms *ssh.Permissions) keyOptions {
	var o keyOptions
	if perms == nil {
		return o
	}
	ext := perms.Extensions
	if v, ok := ext[permFrom]; ok && v != "" {
		o.from = strings.Split(v, ",")
	}
	o.command = ext[permCommand]
	o.noPTY = ext[permNoPTY] == "1"
	o.noForward = ext[permNoForward] == "1"
	return o
}

// parseAuthorizedKeyLine accepts the full OpenSSH syntax, options included.
// x/crypto's ParseAuthorizedKey rejects any line that starts with an option.
func parseAuthorizedKeyLine(line string) (authorizedKey, error) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return authorizedKey{}, fmt.Errorf("empty line")
	}

	var opts keyOptions
	rest := line
	if idx := indexUnquoted(line, ' ', '\t'); idx >= 0 {
		first := line[:idx]
		if !looksLikeKeyType(first) {
			opts = parseKeyOptions(first)
			rest = strings.TrimSpace(line[idx+1:])
		}
	}

	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(rest))
	if err != nil {
		return authorizedKey{}, err
	}
	return authorizedKey{pub: pub, opts: opts}, nil
}

func looksLikeKeyType(token string) bool {
	switch {
	case strings.HasPrefix(token, "ssh-"),
		strings.HasPrefix(token, "ecdsa-"),
		strings.HasPrefix(token, "sk-"),
		strings.HasPrefix(token, "rsa-sha2-"):
		return true
	}
	return false
}

func indexUnquoted(s string, seps ...byte) int {
	inQuote := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case escaped:
			escaped = false
		case c == '\\' && inQuote:
			escaped = true
		case c == '"':
			inQuote = !inQuote
		default:
			if !inQuote {
				for _, sep := range seps {
					if c == sep {
						return i
					}
				}
			}
		}
	}
	return -1
}

// splitQuoted splits on unquoted commas, the way OpenSSH separates options.
func splitQuoted(s string, sep byte) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case escaped:
			cur.WriteByte(c)
			escaped = false
		case c == '\\' && inQuote:
			escaped = true
		case c == '"':
			inQuote = !inQuote
		case c == sep && !inQuote:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func parseKeyOptions(blob string) keyOptions {
	var opts keyOptions
	for _, raw := range splitQuoted(blob, ',') {
		name, value, hasValue := strings.Cut(raw, "=")
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "from":
			if hasValue {
				for _, pattern := range splitQuoted(value, ',') {
					if pattern = strings.TrimSpace(pattern); pattern != "" {
						opts.from = append(opts.from, pattern)
					}
				}
			}
		case "command":
			opts.command = value
		case "restrict":
			// sshd(8): restrict disables pty, forwarding, agent and X11
			// forwarding. Later options may re-enable pty/forwarding, which is
			// why the parser applies options left to right.
			opts.noPTY = true
			opts.noForward = true
		case "no-pty":
			opts.noPTY = true
		case "pty":
			opts.noPTY = false
		case "no-port-forwarding":
			opts.noForward = true
		case "port-forwarding":
			opts.noForward = false
		}
	}
	return opts
}

// allowsFrom implements the `from=` restriction: comma separated globs and
// CIDR blocks, with `!` negation. Only IP addresses are matched; hostname
// patterns need reverse DNS and are treated as non-matching, which is the
// fail-closed direction.
func (o keyOptions) allowsFrom(addr net.Addr) bool {
	if len(o.from) == 0 {
		return true
	}
	ip := remoteIP(addr)
	if ip == nil {
		return false
	}
	allowed := false
	for _, pattern := range o.from {
		negated := strings.HasPrefix(pattern, "!")
		if negated {
			pattern = strings.TrimPrefix(pattern, "!")
		}
		if matchAddressPattern(pattern, ip) {
			if negated {
				return false
			}
			allowed = true
		}
	}
	return allowed
}

func matchAddressPattern(pattern string, ip net.IP) bool {
	if _, network, err := net.ParseCIDR(pattern); err == nil {
		return network.Contains(ip)
	}
	if strings.Contains(pattern, "*") || strings.Contains(pattern, "?") {
		if ok, err := path.Match(pattern, ip.String()); err == nil && ok {
			return true
		}
		return false
	}
	return pattern == ip.String()
}

func remoteIP(addr net.Addr) net.IP {
	switch v := addr.(type) {
	case *net.TCPAddr:
		return v.IP
	case *net.UDPAddr:
		return v.IP
	case interface{ String() string }:
		host, _, err := net.SplitHostPort(v.String())
		if err != nil {
			return nil
		}
		return net.ParseIP(host)
	}
	return nil
}
