# Fork notes — `doubao-cli`

This branch (`stealth`) is an internal fork of
[komari-agent](https://github.com/komari-monitor/komari-agent). It keeps the
upstream module path and file layout so upstream commits still merge, and only
changes the operational surface we care about:

1. **No boot-time notice.** Upstream shows a "remote control is enabled" toast
   to every interactive Windows session at login/boot (and appends a matching
   MOTD block on Linux). Both were removed — `cmd/warn_*.go`,
   `cmd/warning.go` and the `--show-warning` helper process are gone.
2. **The name `komari` no longer appears in the process/service surface.**
   Binary, Windows service, install path, systemd unit and log banner all use
   `doubao-cli`; on Linux the process is renamed with `prctl(PR_SET_NAME)`
   (`--process-name`).
3. **A real SSH channel.** Upstream only offers the panel's WebSocket terminal.
   The agent now embeds an SSH server (shell, `exec`, `-L`/`-D`, `-R`) and can
   publish it through an operator-controlled relay for hosts behind NAT.

The panel (`komari-monitor/komari`) is unchanged and needs no patch: the agent
keeps speaking the same protocol.

## Build

```sh
FORK_REPO=<owner>/komari-agent ./build_all.sh      # or build_all.ps1 on Windows
```

* `ASSET_PREFIX` (default `doubao-cli`) is the release asset name prefix.
* `FORK_REPO` is baked into `update.Repo`, so auto-update pulls from your fork.
  When it is unset the field stays empty and auto-update refuses to run — a
  plain `go build` can never silently replace this fork with the upstream
  binary.
* `update.AssetPrefix` is baked in too; the updater looks for
  `doubao-cli-<os>-<arch>[.exe]` in that repo's releases.

Ad-hoc build with the same identity:

```sh
go build -trimpath -ldflags "-s -w \
  -X github.com/komari-monitor/komari-agent/update.CurrentVersion=$(git describe --tags --abbrev=0) \
  -X github.com/komari-monitor/komari-agent/update.AssetPrefix=doubao-cli \
  -X github.com/komari-monitor/komari-agent/update.Repo=<owner>/komari-agent" .
```

## Install

Both installers now require the fork repository (the placeholder
`OWNER/komari-agent` aborts the install):

```powershell
.\install.ps1 --install-repo <owner>/komari-agent -e https://panel.example -t TOKEN
```

```sh
sh install.sh --install-repo <owner>/komari-agent -e https://panel.example -t TOKEN
```

Defaults on this branch:

| item | value |
| --- | --- |
| Windows install dir | `C:\Program Files\doubao-cli` |
| Windows service | `doubao-cli` (display name `Doubao CLI Service`) |
| Linux/macOS install dir | `/opt/doubao-cli`, `/usr/local/doubao-cli` |
| systemd/launchd unit | `doubao-cli.service` |
| binary | `doubao-cli[.exe]` |
| SSH listen | `127.0.0.1:2222` (loopback; publish explicitly, see below) |
| state dir | `%ProgramData%\doubao-cli`, `/var/lib/doubao-cli` (root) or `~/.local/state/doubao-cli`, `~/Library/Application Support/doubao-cli` |

The Windows installer also removes the leftover `komari-agent` service and the
old binary. `--install-no-ssh` turns the SSH channel off entirely.

The SSH port stays on loopback by default. To publish it, pass
`--install-ssh-listen 0.0.0.0:2222` (the Windows installer then adds the inbound
firewall rule automatically; `--install-no-firewall-rule` skips it), or use the
relay below and keep the socket private.

## SSH channel

Enabled unless `--disable-web-ssh` is set. The listen address is
`--ssh-listen` (env `AGENT_SSH_LISTEN`); empty disables it.

Authentication, first match wins:

1. `--ssh-authorized-keys <file>` — real OpenSSH `authorized_keys` format,
   including options: `from=`, `command=`, `no-pty`, `no-port-forwarding` and
   `restrict` (applied left to right, so a later `pty` re-enables a terminal).
   A key restricted with `no-pty` still gets a shell request, but it runs on
   pipes instead of a PTY. A configured but unreadable file aborts startup
   instead of silently falling back to a password.
2. `--ssh-password <plaintext-or-bcrypt-hash>` (prefer env
   `AGENT_SSH_PASSWORD` so it stays out of the service command line).
3. Nothing configured — a 24-character password is generated once into
   `<state dir>/access.txt`. On Windows the file DACL is rewritten to
   SYSTEM + Administrators only; on Unix it is `0600`.

Every login runs as the agent's account (LocalSystem on Windows, root under
systemd), so treat the credentials like a root password.

```sh
ssh -p 2222 -i ~/.ssh/ops_ed25519 operator@host        # interactive shell
ssh -p 2222 operator@host 'systeminfo | head'        # one-shot command
ssh -p 2222 -D 1080 operator@host                    # SOCKS5 pivot
ssh -p 2222 -L 13389:10.0.0.12:3389 operator@host    # local forward
ssh -p 2222 -R 8080:127.0.0.1:80 operator@host       # remote forward
```

Host keys live in `<state dir>/ssh_host_ed25519` (a stable per-machine path, so
reinstalling keeps the identity); deleting the file rotates it. `--ssh-banner` changes the pre-handshake banner (default
`SSH-2.0-OpenSSH_9.6p1`).

### Reverse relay (NAT / egress-only hosts)

```sh
doubao-cli ... --ssh-relay ops@relay.example:22 \
  --ssh-relay-key /etc/doubao-cli/relay_ed25519 \
  --ssh-relay-port 0 --ssh-relay-host 0.0.0.0
```

The agent dials out, requests a remote forward, and logs the assigned port:

```
[ssh] relay relay.example:22 bound loopback 127.0.0.1:41022 on the relay; reach it from the relay host, or set --ssh-relay-host 0.0.0.0 to publish it
[ssh] relay relay.example:22 published on 0.0.0.0:41022 (ssh -p 41022 <relay-user>@relay.example)
```

Requires `AllowTcpForwarding yes` and, for a non-loopback bind,
`GatewayPorts clientspecified` on the relay's sshd. The relay host key must be
pinned with `--ssh-relay-known-hosts`; `--ssh-relay-insecure` exists for a lab
only, because the tunnel carries credentials and the forwarded sessions.

## Known limits

* The Go module path is still `github.com/komari-monitor/komari-agent`, so
  `strings doubao-cli | grep komari` still hits symbol names and the panel's
  `X-Komari-Transfer-*` headers. Renaming the module would turn every upstream
  merge into a full-tree conflict; that was the deliberate trade-off.
* On Linux `prctl` only changes the kernel's comm name (`ps -o comm`, `top`).
  `/proc/<pid>/cmdline` still shows the executable path — ship the binary under
  the new name (the installers do).
* On Windows the process name is the image file name; the installer is what
  makes it `doubao-cli.exe`. A pre-existing `C:\Program Files\Komari` directory
  from an upstream install is left in place (its service is removed).
* No SFTP subsystem (use `scp -O` or the panel's file browser).
* The panel UI still says "Komari"; only the agent side is rebranded.
