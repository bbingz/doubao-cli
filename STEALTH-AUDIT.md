# Stealth audit

Concealment only. No code was changed.

Scope: agent tree at HEAD `8da7dd3` (`stealth`, 2026-12-06, "keep credentials out of the process table, obfuscate release builds"). The brief named `6f19793`; the tree has moved. Release binaries:

- `dist/v1.6.21/` — cleartext Go build. `go version -m` read on darwin-arm64, linux-amd64, windows-amd64.exe, freebsd-amd64. String scan on those four only. The other nine arch builds in that directory were not byte-scanned. Sizes are all about 9–10 MB.
- `dist/v1.6.22/` — garble build (`go version -m` prints `unknown`). String scan on linux-amd64, windows-amd64.exe, darwin-amd64. freebsd-amd64 and freebsd-arm64 are present and were not byte-scanned. No SHA256SUMS in that directory. Sizes are about 25–30 MB.

`v1.6.22` hides source literals. It does not change runtime behaviour. Nothing below was confirmed with a live process, packet capture, or installed unit. Wire claims are from source plus, where noted, cleartext in `v1.6.21`.

Not re-filed, still true: module path `github.com/komari-monitor/komari-agent` in `v1.6.21` buildinfo; `X-Komari-Transfer-*` headers; no Authenticode and no VERSIONINFO; go-ole and cobra as dependency names. Garble does not eat cobra's shell-completion script: `v1.6.22` still contains `https://github.com/spf13/cobra/issues/1279` and a `# powershell completion` template. That powershell hit is the completion script, not the task runner.

---

## High

### 1. Panel token is on the wire in the query string, and the client sends no User-Agent

Where: `server/basicInfo.go:71`, `server/websocket.go:135`, `server/websocket.go:216`, `server/websocket.go:459`, `server/task.go:333`, `server/files.go:811`. `newWSDialer` (`server/websocket.go:543`) and the basic-info POST (`server/basicInfo.go:82-89`) set Content-Type and gzip only.

Observer: every panel call is `POST {endpoint}/api/clients/v2/rpc?token=...` or the terminal URL `/api/clients/terminal?token=...&id=...`. The token is in proxy logs, panel access logs, and any TLS-terminating hop. No `User-Agent` is set, so Go's default applies (`Go-http-client/1.1` and `Go-http-client/2.0` are cleartext in all four scanned `v1.6.21` binaries). `v1.6.22` does not contain those UA literals; a live request was not captured, so the on-the-wire header is still the Go default unless a capture shows otherwise. JSON methods in `protocol/v2/jsonrpc.go:10-24` (`agent.report`, `agent.basicInfo`, `agent.exec`, `agent.startupConfig`, …) are cleartext in `v1.6.21`.

Mitigation: set `brand.UserAgent` in one fork HTTP helper used by the panel POST and `newWSDialer`. Leave the query token alone unless the panel is changed to accept it somewhere else. Do not rename `X-Komari-Transfer-*`.

### 2. Release binaries still name the GitHub repo, and v1.6.21 is a dirty build

Where: `build_all.sh:33-37` and `build_all.ps1` stamp `-X .../update.Repo=$FORK_REPO` with default `bbingz/doubao-cli`. `update/update.go:46` is `https://api.github.com`. `update/update.go:364-365` sends `User-Agent: doubao-cli` and `Accept: application/vnd.github+json`. `update/update.go:530-540` checks at startup and every 6 hours when `Repo != ""`.

Observer, `v1.6.21` (all four scanned binaries): one cleartext `bbingz/doubao-cli`, one `api.github.com`. `go version -m` shows `go1.27.4`, `-trimpath=true`, `CGO_ENABLED=0`, `vcs.revision=b96f2a118d3fd7fbc93958debdf4fa80e918c8ca`, `vcs.time=2026-12-06T04:59:59Z`. `vcs.modified=true` on darwin, linux, and freebsd; `false` on windows-amd64.exe. Deps in that buildinfo, beyond the excluded cobra/go-ole names, include `inconshreveable/go-update`, `prometheus-community/pro-bing`, `shirou/gopsutil/v4`, `gorilla/websocket`, `creack/pty` (unix), `golang.org/x/crypto v0.60.0`, and on Windows `UserExistsError/conpty v0.1.4` plus `yusufpapurcu/wmi`. `-s -w` did not drop this.

Observer, `v1.6.22`: `go version -m` cannot parse the binary, and `komari` / `Komari` occur zero times in the three scanned files. `bbingz/doubao-cli` still occurs once, next to cleartext `doubao-cli` and `v1.6.22`. Garble does not hide `-X` linker strings. Startup still logs `Update repo:` when `Repo != ""` (`cmd/root.go:88-89`).

Mitigation: `build_all.sh:61` already passes `-buildvcs=false`. Rebuild `v1.6.21` so the dirty revision is gone. Leave `FORK_REPO` empty on a concealment build; an empty `Repo` already disables auto-update (`update/update.go:533`). Re-scan after any garble build. Do not assume `-literals` removes the slug.

### 3. v1.6.22 reflect tags still describe the agent, the token, and the panel schema

Where: strings in `dist/v1.6.22/doubao-cli-linux-amd64` (same tags on the windows and darwin binaries that were scanned). Garble renamed symbols. `encoding/json` struct tags were not literals it rewrote.

Observer running `strings` sees, among others:

- `json:"token" env:"AGENT_TOKEN"`
- `json:"endpoint" env:"AGENT_ENDPOINT"`
- `json:"auto_discovery_key" env:"AGENT_AUTO_DISCOVERY_KEY"`
- `json:"ssh_password" env:"AGENT_SSH_PASSWORD"`
- `json:"ssh_relay_password" env:"AGENT_SSH_RELAY_PASSWORD"`
- `json:"ssh_listen" env:"AGENT_SSH_LISTEN"`
- `json:"ssh_banner" env:"AGENT_SSH_BANNER"`
- `json:"disable_web_ssh" env:"AGENT_DISABLE_WEB_SSH"`
- protocol fields `json:"jsonrpc"`, `json:"method"`, `json:"task_id"`, `json:"command"`, `json:"exit_code"`, `json:"gpu"`, `json:"ram"`, `json:"ping_type"`

Also still clear: `ssh: packet too large` / `ssh: packet too small` (x/crypto ssh), the type-name fragment `OpenSSHCertSigner`, and the ELF section name `go.buildinfo` (the note is not readable by `go version -m`). The word `RCE` in this build is inside a garbled symbol (`rRCE_LN`), not the help text.

Mitigation: protocol JSON tags have to stay if the panel decodes them, so this schema is a concealment floor. Env tags are local. A fork-only config loader can stop publishing `env:"AGENT_*"` on the struct. Do not expect `garble -literals` to remove reflect metadata. Re-scan tags after the next build.

### 4. Linux v1.6.21 still contains the upstream Komari notice, and every v1.6.21 binary describes remote control

Where: `cmd/legacy_linux.go:20-24`. Those constants are linux-only (`legacy_other.go` is a no-op). Help text: `cmd/root.go:173`.

Observer, `doubao-cli-linux-amd64` in v1.6.21, one hit each: `99-komari-agent-warning`, `[Komari] Remote control is enabled on this device`, `# Komari Agent managed MOTD warning`, `Uninstall Komari Agent:`. The same four strings are absent from the scanned darwin, windows, and freebsd v1.6.21 binaries, and absent from scanned v1.6.22 binaries. Every scanned v1.6.21 binary contains `Disable remote control (panel terminal, RCE and the built-in SSH server)`. v1.6.22 does not.

The live MOTD is cleaned at startup and by `install.sh:253-271`. The binary still carries the sentence.

Mitigation: keep the match strings in `install.sh` (already there) and stop embedding the full sentence in the agent. A linux rebuild with the current garble path already drops them; do not ship `v1.6.21` linux if `strings` must not say Komari.

### 5. Windows service and task execution is an EDR story

Where: `install.ps1:139-214` (download `nssm.exe` from `https://nssm.cc` into `C:\Program Files\doubao-cli` when it is not on PATH), `install.ps1:431-449` (`nssm install`, `DisplayName` `Doubao CLI Service`, no `ObjectName` set), `server/task.go:77-99`, `terminal/terminal_windows.go:33-35`, `terminal/process_windows.go:22`.

Observer on a default install:

- Service name `doubao-cli`, display name `Doubao CLI Service`, parent `nssm.exe`, account LocalSystem because the script never sets `ObjectName`.
- Image `C:\Program Files\doubao-cli\doubao-cli.exe`. `nssm.exe` sits beside it when it was downloaded.
- A remote task is `powershell -NoProfile -ExecutionPolicy Bypass -File %TEMP%\.node-task-*.ps1` (`brand.TempPrefix` is `.node-`, `internal/brand/brand.go:23`). The script exists only while the task runs.
- A panel or SSH shell calls ConPTY (`failed to start conpty` is in `v1.6.21` windows-amd64.exe, along with `taskkill`). Session 0 ConPTY from a service is a common Sysmon / EDR rule.
- Teardown is `taskkill /T /F /PID`.

`v1.6.22` windows-amd64.exe has zero hits for `taskkill`, `conpty`, `ExecutionPolicy`, and `.node-task-`. The source still does this at runtime.

Mitigation, fork installer and task runner only: install with a service manager that is not a second downloaded binary; set an unprivileged service account; pass the task script on stdin the way Unix already uses `sh -s` (`server/task.go:101-104`) so `-ExecutionPolicy Bypass -File` is not the command line. ConPTY stays as long as the Windows terminal uses `UserExistsError/conpty`.

### 6. Public-IP lookup is a distinctive beacon

Where: `monitoring/unit/ip.go:45-57` and `:88-93`.

Observer: User-Agent `curl/8.0.1` (a Go TLS stack claiming to be curl; no JA3 was computed) to, in order, `https://www.visa.cn/cdn-cgi/trace`, `https://www.qualcomm.cn/cdn-cgi/trace`, `https://www.toutiao.com/stream/widget/local_weather/data/`, `https://edge-ip.html.zone/geo`, `https://vercel-ip.html.zone/geo`, `http://ipv4.ip.sb`, `https://api.ipify.org?format=json`. IPv6 adds `v6.ip.zxinc.org`, `api6.ipify.org`, `ipv6.icanhazip.com`, `api-ipv6.ip.sb`. Success is logged as `Get IPV4 Success:` (`ip.go:79`). All four scanned `v1.6.21` binaries contain `www.visa.cn` and `curl/8.0.1`. Scanned `v1.6.22` binaries do not contain those literals; the source still requests them.

Mitigation: one fork URL and the real `brand.UserAgent`, or skip the HTTP walk when the panel does not need a public address (`--get-ip-addr-from-nic` / `--custom-ipv4` already exist).

---

## Medium

### 7. Installer argv no longer holds the token; it still advertises SSH, and two paths still leak the secret

Where: `install.sh:146-208`, `install.ps1:48-83`, `install.ps1:108-113`, `install.sh:193`.

Observer after a normal install: systemd, OpenRC, procd, upstart, and launchd exec lines, and the nssm `AppParameters` registry value, look like `--config <path> --ssh-listen 127.0.0.1:2222` plus any flag that was not stripped. Stripped into the config file: endpoint, token, auto-discovery key, both SSH passwords. Left on the command line: `--ssh-listen`, and if the operator passed them, `--ssh-relay` (user@host), authorized-keys path, relay key path, custom DNS. `ps`, `systemctl cat`, and a mode-644 unit show the loopback SSH port to every local user.

Config file: Unix `${target_dir}/config.json` (`/opt/doubao-cli/config.json`, macOS `/usr/local/doubao-cli/config.json` or `$HOME/.doubao-cli/config.json`). Windows `%ProgramData%\doubao-cli\config.json`, DACL SYSTEM and Administrators, and the script exits if `icacls` fails. Unix `chmod 600` failure is ignored (`install.sh:193`, `|| true`), so a failed chmod leaves the token at the umask mode, often 644. The script does not chmod the unit file.

Install-time only: a non-admin `install.ps1` relaunch (`install.ps1:108`) puts the original arguments, including `-t`, on the elevated PowerShell command line. Sysmon EID 1 records that process. The long-running service does not keep that argv.

A hand start of `doubao-cli -t … -e …` never goes through this rewrite. `/proc/pid/cmdline` then contains the token.

Mitigation: fail the Unix install if `chmod 600` fails, the way Windows already aborts. Drop `--ssh-listen` from the unit when it is the loopback default and let the binary default stand (`cmd/sshwiring.go:20` area, default `127.0.0.1:2222`). Do not forward raw `$args` across the UAC boundary; write the config before elevation.

### 8. Built-in SSH is a local OpenSSH impersonation

Where: `cmd/sshwiring.go` default banner, `sshserver/server.go:142` `defaultBanner = "SSH-2.0-OpenSSH_9.6p1"`, host key `sshserver/server.go:311` `ssh.MarshalPrivateKey(priv, brand.Name)`, password file `sshserver/server.go:418-419`.

Observer: default listen `127.0.0.1:2222` (in every scanned `v1.6.21` binary; not a cleartext literal in scanned `v1.6.22`). `ss` / `lsof` on the host shows it. A client banner-scan sees `SSH-2.0-OpenSSH_9.6p1` while the stack is `golang.org/x/crypto v0.60.0`. No kex list was taken from the module. The host key is ed25519 at `StateDir()/ssh_host_ed25519`. The PEM comment is `doubao-cli`. `access.txt` in that directory reads `Doubao CLI generated SSH access`, `user: any`, and the password. Directory 0700, files 0600, then `securefile.Secure`. A local client sees the banner; root or the service user can read the password file.

`StateDir()` (`sshserver/server.go:368-392`): Windows `%ProgramData%\doubao-cli`, macOS `~/Library/Application Support/doubao-cli`, root Unix `/var/lib/doubao-cli`, else `$XDG_STATE_HOME/doubao-cli` or `~/.local/state/doubao-cli`. FreeBSD uses that Unix branch. Override `AGENT_STATE_DIR`.

Mitigation: the `--ssh-banner` flag already exists. Pick a banner that does not name an OpenSSH version, or leave the x/crypto default. Loopback is already the install default; do not also print it in the unit (item 7).

### 9. Logs record remote commands, SSH sessions, and the update repo

Where: `server/task.go:38`, `server/websocket.go:74`, `sshserver/server.go:244`, `update/update.go:665`, `cmd/root.go:87-89`.

Observer:

- Linux systemd has no `StandardOutput=` (`install.sh:798-803`), so journald keeps `Executing task %s with command: %s` (the remote command), `WebSocket connected using v2 protocol`, `[ssh] session from`, `Checking update...`, and `Update repo: bbingz/doubao-cli` when Repo is set. OpenRC/procd set stdout (`install.sh:837-838` for procd).
- macOS launchd writes `$log_dir/doubao-cli.log` (`/var/log` or `~/Library/Logs`, `install.sh:875-915`). Mode of a live file was not statted.
- Windows nssm stdout is not configured, so the service log is not a file. Detection is the service, nssm, and the registry, not a log line. Task command lines still exist as child processes (item 5).

Mitigation: fork log lines only. Log the task id, not the command. Gate `[ssh] session from` the same way. `StandardOutput=null` on the unit avoids journald copies. Do not log `Update repo`.

### 10. The panel receives the host inventory and almost the full flag set

Where: `server/basicInfo.go:46-61`, `cmd/flags/startup.go:13-27`, `cmd/flags/flag.go:3-48`.

Observer with panel access, or anyone who can read the RPC body: basic info is CPU name and counts, arch, OS, kernel, IPv4, IPv6, RAM, swap, disk, GPU name, virtualization, and agent version. Startup config is the whole `Config` JSON. Only `ssh_password` and `ssh_relay_password` are deleted. The comment says secrets never leave the host. `token`, `auto_discovery_key`, `endpoint`, `ssh_listen`, `ssh_relay`, `ssh_authorized_keys`, and `process_name` still go up as `agent.startupConfig`.

The panel issued the token. The extra leak is the enrollment key, the on-host SSH listen address, and the relay target, sitting in the panel database.

Mitigation: delete `token` and `auto_discovery_key` in `CaptureStartupConfig` next to the two SSH passwords, and replace `ssh_listen` / `ssh_relay` with a boolean. That is a fork change in `cmd/flags/startup.go` and does not rename a protocol header.

### 11. Two init scripts still say what this is, and one still says Komari

Where: `install.sh:747`, `install.sh:943`.

Observer:

- OpenRC `/etc/init.d/doubao-cli` is `chmod +x` and contains `description="Doubao CLI monitoring agent"` plus `command_args` (item 7).
- Upstart `/etc/init/doubao-cli.conf` starts with the comment `# KOMARI Agent`, then `description "Doubao CLI Service"`. The comment is a literal Komari string on disk. The script does not chmod it, so umask applies, typically world-readable.
- NixOS is only printed (`install.sh:720-735`). The text is now `description = "Doubao CLI Service"`, not the old Komari sentence. It is not installed unless the operator pastes it. The paste includes `ExecStart` with the same args as item 7.
- launchd label `com.doubao.doubao-cli` (`install.sh:891`). systemd `Description=Doubao CLI Service` (`install.sh:795`). Those are the cover name. They still mark a persistent agent. Ranked low as item 18; listed here so the unit survey is complete.
- FreeBSD: `install.sh:71-72` sets `os_name=freebsd` and leaves `target_dir=/opt/doubao-cli`. `detect_init_system` (`install.sh:710`) has no rc.d branch and the installer exits 1 (`install.sh:971-974`). A shipped freebsd binary is run by hand. Process name is argv0. There is no unit metadata to hide behind.

Mitigation: change the OpenRC description to the same `Doubao CLI Service` string, delete the upstart comment, and add an rc.d script that uses the same `--config` pattern or stop shipping a freebsd binary the installer cannot install.

### 12. Process rename does not hide the command line

Where: `internal/procname/procname_linux.go:11-19`, `internal/procname/procname_other.go:13`, `cmd/root.go:58`, `cmd/root.go:188`.

Observer: Linux `prctl(PR_SET_NAME)` sets `comm` to `--process-name` (default `doubao-cli`, 10 bytes, inside the 15-byte comm limit). The binary is already named `doubao-cli`, so `comm` matches the file. `ps aux`, `/proc/pid/cmdline`, and the exe path stay `/opt/doubao-cli/doubao-cli --config … --ssh-listen 127.0.0.1:2222`. Parent on systemd is pid 1. Service user is `${SUDO_USER:-$(id -un)}` (`install.sh:53`), so a sudo install is the calling user, not root, and that name is in the unit.

macOS and FreeBSD: `procname.Set` is a no-op. Name is the image. Parent is launchd, or whatever shell started a freebsd binary.

Windows: image name `doubao-cli.exe`. Parent `nssm.exe`. Account LocalSystem (item 5).

Mitigation: there is no merge-safe way to rewrite another OS's process name from this tree. Hiding argv (item 7) is the part that still matters. Do not treat `prctl` as cover.

### 13. Uninstall leaves credentials and state

Where: `install.sh:277-393` removes the unit, the binary, and legacy `komari-agent` units. It does not remove `config.json`, `StateDir`, `auto-discovery.json`, `net_static.json`, or the macOS log. `install.ps1` removes legacy `komari-agent` and, if empty after deleting `komari-agent.exe`, `C:\Program Files\Komari` (`install.ps1:311-324`). It does not remove `%ProgramData%\doubao-cli` or `nssm.exe`.

Observer after uninstall or reinstall:

- Unix `config.json` mode 600 (if chmod worked) still holds the token, next to where the binary was.
- `access.txt` and `ssh_host_ed25519` remain in `StateDir`.
- `auto-discovery.json` beside the executable holds `uuid` and `token` (`cmd/autodiscovery.go:20-24`). Current writes use mode 0600 (`cmd/autodiscovery.go:91-95`), and a later load calls `securefile.Secure`. The path and UUID are logged (`cmd/autodiscovery.go:98`, `:178`). The token is not logged.
- `./net_static.json` (`monitoring/netstatic/static.go:30`) is traffic history in the service working directory. systemd, OpenRC, launchd, and procd set that directory to the install dir. Windows does not set nssm `AppDirectory`; nssm's own default is the executable directory (not checked against a live nssm).
- A non-empty `/opt/komari` or `C:\Program Files\Komari` is left behind because removal is `rmdir` of an empty directory.
- `.node-task-*.ps1` is deleted when the task function returns.

Mitigation: installer uninstall path deletes `config.json`, `StateDir`, `auto-discovery.json`, and `net_static.json`, and removes `nssm.exe` if this install downloaded it. Keep using 0600 on the discovery file.

---

## Low

### 14. Custom-DNS fallback list is a geographic tell, only on that path

Where: `dnsresolver/resolver.go:18-31` and `:108-116`. Default resolution is the system resolver (`cmd/root.go:96-98`). The built-in list is used only when a custom DNS server was set and the dial fails.

Observer of the `v1.6.21` binaries: `114.114.114.114`, `223.5.5.5`, `119.29.29.29`, `1.1.1.1`, `8.8.8.8`, plus the Cloudflare and Google IPv6 literals in source. On the wire, only if custom DNS fails: 114DNS, AliDNS, and DNSPod, which point at a China-oriented build. Scanned `v1.6.22` does not contain `114.114` as cleartext.

Mitigation: drop the region-specific fallbacks in the fork resolver, or use the system resolver when the custom server fails.

### 15. Firewall rule name, only if SSH is not loopback

Where: `install.ps1:18` and `:439-444`.

Observer: rule `Doubao CLI Node Agent` is created only when listen is not `127.0.0.1`, `localhost`, or `[::1]`. Default installs do not create it.

Mitigation: if a public listen is required, use a generic Windows rule name that does not say "Node Agent".

### 16. Installer User-Agent, install time only

Where: `install.sh:521`, header `User-Agent: doubao-cli-installer`, to `https://api.github.com/repos/bbingz/doubao-cli/...`. `install.ps1:340` uses `Invoke-RestMethod` with no custom UA.

Observer: GitHub and any proxy see the slug and, from the shell script, that UA. The long-running agent is a different client (item 2).

Mitigation: same as item 2 for the slug. A generic UA on the installer does not hide the URL path.

### 17. Size

`v1.6.21` scanned files: darwin-arm64 9473106, linux-amd64 10002592, windows-amd64.exe 10244608, freebsd-amd64 9654442. Static Go, CGO off. Large for a tool named like a CLI, and the buildinfo makes the size meaningful.

`v1.6.22` scanned files: darwin-amd64 27841504, linux-amd64 28016764, windows-amd64.exe 30025216. Garble grew the binary by about 2.8×. `file` on linux-amd64 reports a stripped static ELF. The growth itself is the tell that this is not the plain Go build.

Mitigation: if the garble size is louder than the cleartext it removes, ship the `-buildvcs=false` build without `-literals` only after a strings pass that still fails items 2–4. Re-measure. No size target was set.

### 18. Cover names an observer still sees

These do not say Komari. They say a resident agent named Doubao.

- Binary, service, and default process name `doubao-cli` (`internal/brand/brand.go:11`).
- Display name `Doubao CLI`, Windows service `Doubao CLI Service`.
- launchd `com.doubao.doubao-cli`.
- Container marker file `/.doubao-cli-container` (one hit in each scanned `v1.6.21` binary).
- Startup log line `Doubao CLI` plus version (`cmd/root.go:87`).
- During a PTY session the child is `/bin/sh -c` with `motdShellPrelude` (`terminal/terminal_unix.go:106-109`), which runs `/etc/update-motd.d/*` and cats `/etc/motd`. The prelude does not contain Komari. A leftover hook would, until `cleanupLegacyArtifacts` removes it.

No merge-safe change makes a resident service invisible. Keep the names consistent so item 11 is the only init-script outlier.

### 19. Source tree, not the release directory

`readme.md:1` is `# doubao-cli (Komari agent fork)`. `FORK.md`, `fake-agent.md`, and `fake_agent.py` are in the git checkout. `dist/v1.6.21` and `dist/v1.6.22` contain no `.md` files. This is a nit unless a release tarball is cut from the git tree instead of `dist/`.

Mitigation: publish `dist/` only.

---

## Platform rollup

| Surface | Windows | Linux | macOS | FreeBSD |
| --- | --- | --- | --- | --- |
| Process | `doubao-cli.exe`, parent nssm, LocalSystem | `comm` and exe both `doubao-cli`; cmdline has config path and `--ssh-listen` | image name, parent launchd, no rename | image name, no unit, no rename |
| Unit text | service `doubao-cli` / `Doubao CLI Service`; firewall rule only if published | systemd cover name; OpenRC "monitoring agent"; upstart `# KOMARI Agent` | label `com.doubao.doubao-cli`, log under `/var/log` or `~/Library/Logs` | installer exits; no rc.d |
| Token at rest | `%ProgramData%\doubao-cli\config.json`, admin ACL | `/opt/doubao-cli/config.json` mode 600, chmod failure ignored | `/usr/local/doubao-cli/config.json` or `~/.doubao-cli` | same Unix path if someone places the binary by hand |
| Binary, v1.6.21 | cleartext, VCS clean bit, conpty/taskkill strings | cleartext plus Komari MOTD sentences, VCS dirty | cleartext, VCS dirty | cleartext, VCS dirty; not all archs scanned |
| Binary, v1.6.22 | garble; tags, slug, version remain; no freebsd caveat | garble; `go.buildinfo` section name remains | garble; same tags and slug | assets exist, not string-scanned |
| Network | same panel URL, UA, update, IP beacon, loopback SSH on all four | same | same | same |
