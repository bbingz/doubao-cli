# ISSUE 2026-12-12 — panel terminal dies on Windows without ConPTY (Server 2016 / 2012 R2)

**Status: FIXED (2026-12-12)** — fix, verification and build hash below. Not yet
exercised on a real Windows host (see Remaining risk).

## Symptom

Panel web terminal shows `连接已断开` immediately after opening. The agent itself is
healthy: `POST /api/admin/task/exec` still runs commands and returns output
(`hostname; whoami` → `WIN-<redacted>` / `nt authority\system`).

## Affected hosts (observed)

| Host | OS | Build | ConPTY |
|---|---|---|---|
| WIN-SERVER2016-A (192.0.2.16) | Windows Server 2016 Standard | 10.0.14393 | absent |
| WIN-SERVER2012R2-B (192.0.2.17) | Windows Server 2012 R2 Standard | 6.3.9600 | absent |

ConPTY (`CreatePseudoConsole`) exists only on Windows 10 1809+ / Server 2019+
(build >= 17763). Server 2016 (14393) and 2012 R2 (9600) have no such API.

## Root cause

`agent/terminal/terminal_windows.go` had exactly one path:

```go
tty, err := conpty.Start(shell, conpty.ConPtyWorkDir(workingDir))
if err != nil {
    return nil, fmt.Errorf("failed to start conpty: %v", err)
}
```

`conpty.Start` fails on those builds, `startTerminal` returns false, and the
WebSocket is closed — the panel renders `连接已断开`. There was no fallback.

## Resolution

Files:

* `agent/terminal/conpty_build.go` (new) — `conptyMinBuild = 17763` and the pure
  predicate `conptySupported(build uint32) bool`, unit-testable on every
  platform.
* `agent/terminal/terminal_windows.go` — `windowsBuildNumber()` reads
  `windows.RtlGetVersion().BuildNumber` (not `GetVersionEx`, which reports 6.2
  without a manifest). `newTerminalImpl` branches before touching ConPTY:
  `build < 17763` → pipe terminal directly, `conpty.Start` error on a new build
  → same fallback. One log line per session start:
  `terminal: conpty` or `terminal: pipe (build=14393, no ConPTY)`.
* `agent/terminal/process_windows.go` — agent-wide job object
  (`CreateJobObject` + `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`), created by
  `configureChildProcess` and joined by `attachChildProcess` right after
  `Start`; the shell therefore dies with the agent even on a hard kill, not
  only on the orderly `taskkill /T` path.
* `agent/terminal/api.go` — `newPipeShell` moved to the Windows file and reuses
  the new `startPipeProcess` helper (also used by `NewExec`, no behavior change
  on Linux/macOS). Pipe mode: `Resize` documented no-op, `CloseWrite` closes
  stdin, `Signal` ends the process tree (no console to deliver Ctrl-C to;
  writing `0x03` would only inject a literal byte into the shell's stdin).
* `agent/terminal/conpty_build_test.go` — build-number table (7601, 9600,
  14393, 16299, 17763, 19045, 20348, 22631) and the cutoff guard, runs on every
  platform.
* `agent/terminal/terminal_windows_test.go` (build tag `windows`) — real build
  number sanity, wiring check (`windowsTerminal` vs `pipeTerminal`),
  `newPipeShell` runs `cmd.exe` and executes `echo <marker>`, and the shell is a
  member of the agent job object.

Upstream security sync applied in the same window (see table below):
`7c70c9e475` (terminal TOCTOU / unbounded writes / blank `request_id` DoS) and
`523f6b3b39` (install.ps1 native arch under 32-bit PowerShell).

## Verification

| Check | Result |
|---|---|
| `go test ./terminal/` (host) | ok |
| `go test ./server/ -run Terminal` | ok |
| `GOOS=windows GOARCH=amd64 go test -c ./terminal/` | compiles (test binary not executed — no Windows host) |
| `GOOS=windows\|linux GOARCH=amd64 go build ./cmd` | ok |
| `go vet ./terminal/...` (host + windows/amd64), `go vet ./...` | ok |
| `go test ./...` | only the pre-existing public-network ping tests (`TestICMPPing`, `TestHTTPPing`) fail |
| `bash agent/build_all.sh` | 14/14 targets built and debranded |

Artifact: `agent/build/doubao-cli-windows-amd64.exe`
(`PE32+ executable (console) x86-64`, ldflags version `v1.6.21`)

* size: **10,274,816 bytes**
* sha256: **20b6bfc167cf36ed13ed567a3fdc635257495789b35c8d939d88d9a377e38d4e**
* `strings` confirms `terminal: pipe (build=%d, no ConPTY)` is embedded and the
  upstream module path has 0 occurrences (debranded).

Expected on the affected hosts after rollout: log line
`terminal: pipe (build=14393, no ConPTY)` (and `build=9600` on 2012 R2), prompt
appears in the panel, `echo %OS%` / `whoami` work; on Server 2019/2022 the log
still says `terminal: conpty`.

## Upstream sync (komari-monitor/komari-agent, `commits?per_page=50`)

Local base is `7c6684d` (2026-12-05); upstream latest release is `1.6.20`
(2026-11-20, confirmed via `releases/latest`), fork is ahead (tag `v1.6.21`,
`dist/` up to `v1.6.23`). Commits after the local base, security filter
(security / auth / path traversal / injection / TLS / permission):

| commit | subject | present locally? | action |
|---|---|---|---|
| `7c70c9e475` | fix(terminal): close timer TOCTOU race, bound writes, and harden websocket entry | no (pre-patch code) | **applied** — `terminal/terminal.go`, `terminal/control.go`, `server/websocket.go` + tests: timer generation checked inside `closeSessionWithGen` (lock order `sessionsMu → session.mu`), write deadlines on `writeMessage`/`writeJSON`/`notifyTerminate`/ping failure closes conn, blank `request_id` rejected (it bypassed the dial dedup map and allowed unbounded goroutines), `url.QueryEscape(id)`, one-shot dial when `DisableWebSsh` |
| `772bb20536` | Merge pull request #144 (same change) | no | same patch, no separate action |
| `523f6b3b39` | fix(install): detect native 64-bit Windows arch and Program Files under 32-bit PowerShell | no | **applied** — `install.ps1` uses `PROCESSOR_ARCHITEW6432` / `ProgramW6432`; fork naming (`doubao-cli`) kept |
| `495f1fb946` | perf: optimize memory footprint, collection hot paths, binary size | no | **not applied** — no security fix; `update.go` refactor streams to a temp file but the fork already validates `maxReleaseAssetSize` and the SHA-256 digest before `goupdate.Apply`, so the security property is present. Memory/CPU refactor out of scope |
| `44b9eaa587` | fix(ping): upgrade pro-bing to v0.8.0 | no | **not applied** — dependency bump (policy: no version upgrades unless required for a security fix) |
| `1f9bc7759a` | fix(disk): count each APFS container once on macOS | no | **not applied** — macOS disk accounting, not security |
| `1f7eedd8ca`, `5f67d5f07b` | feat: ZFS pools, manual update subcommand | no | **not applied** — new features, out of scope |
| `b00f0aaede`, `1c90ca360a`, `67964f20c8` | docs | partly | **not applied** — docs only |
| `0be05ea368`, `0b2b18dbeb`, `a4e7142e4b` | terminal keepalive / control protocol | yes (local base) | already present |
| `7c6684ddf5` | net counter anti-rollback + gopsutil bump | yes (local base) | already present |
| `e69081a05a`, `d990cce056`, `8fdab5b336` | netstatic writable warning, LXC uptime, v2-only | yes (local base) | already present |
| `79d8d45abe`, `9e532e0429`, `c7bafb79b1` | boot security notice / motd cleanup | yes (local base) | already present (fork also removed the notice entirely) |

Nothing is left marked "awaiting manual confirmation": every non-applied commit
is a feature, docs, dependency bump, or a platform-specific metric change with
no security content.

## Remaining risk

* No Windows host was touched, so the pipe path and the `cmd.exe` echo test have
  not been executed for real; the Windows test binary only compiles.
* Pipe mode is degraded by design: no resize (panel resize frames are dropped),
  no ANSI console semantics, `Signal("INT")` kills the tree instead of
  delivering Ctrl-C, and line-oriented programs may buffer without a TTY.
* Job assignment happens right after `Start` (no post-start hook in
  `exec.Cmd`, and `CREATE_SUSPENDED` would need the thread handle); the shell
  cannot have spawned descendants before it receives input, and a failure is
  logged and non-fatal.
* `agent/server/websocket.go` was changed as part of the upstream hardening
  patch; the top-level panel `server/` directory was not touched.
