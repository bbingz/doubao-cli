package cmd

import (
	"time"

	"github.com/spf13/cobra"

	"github.com/komari-monitor/komari-agent/sshserver"
)

// registerSSHFlags wires the built-in SSH channel. Everything is opt-out: the
// server listens on loopback by default and can be exposed or tunnelled with
// the relay flags.
func registerSSHFlags(cmd *cobra.Command) {
	f := cmd.PersistentFlags()
	f.StringVar(&flags.SSHListen, "ssh-listen", "127.0.0.1:2222", "Address of the built-in SSH server (empty disables it; e.g. 0.0.0.0:2222)")
	f.StringVar(&flags.SSHHostKey, "ssh-host-key", "", "SSH host key path (generated next to the binary when empty)")
	f.StringVar(&flags.SSHAuthorizedKeys, "ssh-authorized-keys", "", "authorized_keys file accepted for SSH login")
	f.StringVar(&flags.SSHPassword, "ssh-password", "", "SSH login password or bcrypt hash")
	f.StringVar(&flags.SSHBanner, "ssh-banner", "SSH-2.0-OpenSSH_9.6p1", "SSH protocol banner sent before the handshake")
	f.IntVar(&flags.SSHIdleTimeout, "ssh-idle-timeout", 0, "Drop idle SSH connections after N seconds (0 = never)")

	f.StringVar(&flags.SSHRelay, "ssh-relay", "", "Reverse relay address [user@]host:port that exposes this SSH server from behind NAT")
	f.StringVar(&flags.SSHRelayPassword, "ssh-relay-password", "", "Password for the reverse relay")
	f.StringVar(&flags.SSHRelayKey, "ssh-relay-key", "", "Private key for the reverse relay")
	f.StringVar(&flags.SSHRelayKnownHosts, "ssh-relay-known-hosts", "", "known_hosts file pinning the relay host key (empty = no verification)")
	f.IntVar(&flags.SSHRelayPort, "ssh-relay-port", 0, "Port to request on the relay (0 = relay assigns one)")
	f.StringVar(&flags.SSHRelayHost, "ssh-relay-host", "127.0.0.1", "Address the relay should bind")
	f.BoolVar(&flags.SSHRelayInsecure, "ssh-relay-insecure", false, "Skip relay host key verification (lab only)")
}

// sshConfig turns the parsed flags into a server configuration. A disabled
// remote-control surface (--disable-web-ssh) keeps the SSH server off too, so
// one switch still means "no remote shell on this host".
func sshConfig() sshserver.Config {
	if flags.DisableWebSsh {
		return sshserver.Config{}
	}
	cfg := sshserver.Config{
		Listen:         flags.SSHListen,
		HostKeyPath:    flags.SSHHostKey,
		AuthorizedKeys: flags.SSHAuthorizedKeys,
		Password:       flags.SSHPassword,
		Banner:         flags.SSHBanner,
		MaxAuthTries:   6,
		Relay: sshserver.RelayConfig{
			Addr:       flags.SSHRelay,
			Password:   flags.SSHRelayPassword,
			KeyPath:    flags.SSHRelayKey,
			KnownHosts: flags.SSHRelayKnownHosts,
			BindAddr:   flags.SSHRelayHost,
			BindPort:   uint32(flags.SSHRelayPort),
			Insecure:   flags.SSHRelayInsecure,
		},
	}
	if flags.SSHIdleTimeout > 0 {
		cfg.IdleTimeout = time.Duration(flags.SSHIdleTimeout) * time.Second
	}
	return cfg
}
