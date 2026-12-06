//go:build !windows

package terminal

import (
	"strings"
	"syscall"
)

// signalByName maps the RFC 4254 signal names onto Unix signals.
func signalByName(name string) syscall.Signal {
	switch strings.ToUpper(name) {
	case "HUP":
		return syscall.SIGHUP
	case "INT":
		return syscall.SIGINT
	case "QUIT":
		return syscall.SIGQUIT
	case "KILL":
		return syscall.SIGKILL
	case "USR1":
		return syscall.SIGUSR1
	case "USR2":
		return syscall.SIGUSR2
	default:
		return syscall.SIGTERM
	}
}
