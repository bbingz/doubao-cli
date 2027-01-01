# doubao-cli

Internal `doubao-cli` fork of `komari-agent`. See [FORK.md](FORK.md) for fork differences, build flags, and the embedded SSH channel.

[简体中文](readme.md) | English

## Configuration

Parameters can be passed as command-line flags, environment variables, or a JSON configuration file.

Minimal startup example:

```bash
./doubao-cli --endpoint "https://example.com" --token "your-token"
```

Multiple endpoints (domains and IPs can be mixed; comma-separated or repeated `-e`):

```bash
./doubao-cli -e https://panel.example.com -e https://1.2.3.4 -e http://5.6.7.8:80 --token "your-token"
# or:
./doubao-cli -e https://panel.example.com,https://1.2.3.4,http://5.6.7.8:80 --token "your-token"
```

HTTP requests round-robin inside the preferred tier; WebSocket reconnects rotate endpoints within the tier; connect failures, 4xx (WAF/auth/misroute) and 5xx immediately mark an endpoint unhealthy and fail over to the next. A background HTTP `/api/version` probe runs every 15s (redirects not followed; it requires HTTP 200 with panel JSON `status=success` and a non-empty `data.version`, body capped at 64KiB, so a wrong-host/SPA-fallback 200 marks unhealthy; 4xx/5xx marks unhealthy, 3xx counts as reachable for the port-80 relay) and restores recovered endpoints automatically. Basic-info upload uses a 5s per-endpoint timeout so a blackholed primary fails over quickly. The WebSocket pings every 30s with a 75s read deadline refreshed by pongs so half-open connections are detected and reconnected; reconnects use exponential backoff with +/-25% jitter (capped at 5 minutes); the POST fallback pull loop waits at least 1s after a successful pull so it cannot busy-spin. A bare host/IP without a scheme defaults to `https://`.

Latency-based selection: each endpoint keeps the last 5 `/api/version` probe durations and uses their median as its score (real request durations include long-poll waits and file transfers, so they stay diagnostic only). Healthy endpoints within `best + max(best/2, 30ms)` form the preferred tier, and requests round-robin inside it; the remaining healthy endpoints are standby, used lowest-score first only after the whole tier has been tried. A tier member leaves only when its score exceeds `best + max(best, 60ms)` (hysteresis). With no probe data yet, selection is the previous round-robin; a failure leaves the tier immediately and clears its samples. WebSocket dials (including reconnects) use the same selection; an established connection is never closed just because the ranking changes.

### Reaching the panel through layer-4 relays (realm / iptables DNAT)

When nodes cannot reach the panel directly and connect through VPSes that only forward TCP, add `host` / `sni` overrides to the endpoint URL:

```bash
./doubao-cli -e "https://198.51.100.10:443?host=panel.example.com&sni=panel.example.com,https://198.51.100.11:443?host=panel.example.com&sni=panel.example.com,https://panel.example.com" --token "your-token"
```

- `host`: HTTP `Host` header override; `sni`: TLS certificate verification name (also sent as SNI for DNS names; for an IP literal Go omits SNI and only verifies against it). With only `host` set, `sni` defaults to the host without port. Both must match the name on the panel certificate (domain or IP).
- The TCP connection still goes to the relay VPS in the URL, while TLS verification and HTTP Host use the panel identity; the relay only forwards ciphertext and needs no certificate, no panel change and no `AGENT_IGNORE_UNSAFE_CERT`.
- Endpoints without parameters behave exactly as before; `host` / `sni` cannot be combined with other query parameters.
- Each relay VPS only needs to DNAT TCP 443 (or the chosen port) to the panel's 443 (e.g. `iptables -t nat -A PREROUTING -p tcp --dport 443 -j DNAT --to-destination <PANEL_IP>:443` plus `MASQUERADE`, or the realm equivalent).

### Periodic endpoint manifest (bootstrap / OTA-lite)

The agent can fetch a JSON endpoint list periodically (default 12h; supports `8h`, `12h`, `24h`, or any Go duration) and merge it into the endpoint pool:

```bash
./doubao-cli -e https://panel.example.com \
  --bootstrap-url https://bootstrap.example.com/komari/endpoints.json \
  --bootstrap-interval 12h \
  --token "your-token"
```

- `--bootstrap-url` / `--ota-url`: manifest URL(s), comma-separated. `-e` may be omitted for bootstrap-only startup.
- `--bootstrap-interval`: `8h`, `12h`, `24h`, `30m`, or bare hours; clamped to 1 minute..7 days, with ±10% jitter.
- `--bootstrap-cache`: cache path (default `<state dir>/endpoints-cache.json`, mode 0600, atomic write).
- `--bootstrap-pubkey` (env `AGENT_BOOTSTRAP_PUBKEY`, config field `bootstrap_pubkey`): Ed25519 public key as 64 hex characters or base64. When set, every manifest response must carry `X-Komari-Signature: base64(ed25519(raw body))`; missing, malformed or mismatching signatures are rejected. The cache stores the raw body and signature and re-verifies them on reload. Without a key verification is skipped and each process logs a one-time warning (legacy compatibility).
- Bootstrap URLs must be `https://` (`http://` is accepted only for loopback test servers); a redirect that downgrades to non-loopback HTTP is refused.
- `expires_at`, when present, must be RFC3339 and in the future, otherwise the whole manifest is rejected; an expired or malformed cached manifest is not loaded at startup.
- `interval_seconds` (> 0) overrides `--bootstrap-interval` for subsequent fetches, clamped to 1 minute..7 days and stored in the cache; `--bootstrap-interval` is the initial/default cadence.
- Static `-e` endpoints are always kept as fallback; manifest endpoints are dynamic entries in the same round-robin pool. Newly added dynamic endpoints start unhealthy and are only preferred after the `/api/version` probe (or a successful request) confirms them. Refreshing the manifest does not force-close active WS/terminal sessions.
- Failed fetches keep the last good dynamic list + static endpoints and retry with 1m→2m→…→1h backoff; `ETag`/`If-None-Match` 304 is supported.
- Manifest version rollback is rejected.

Manifest example (`endpoints` accepts strings or `{"url":"..."}` objects):

```json
{
  "version": 1,
  "issued_at": "2027-01-01T00:00:00Z",
  "expires_at": "2027-01-02T00:00:00Z",
  "endpoints": [
    "https://panel.example.com",
    "https://relay1.example.com",
    {"url": "http://203.0.113.10:80"}
  ]
}
```

Host the manifest behind CF as a static object or on a dedicated domain; send `ETag` and short/no-cache headers, and keep `/api/clients*` out of CF Challenge/cache rules.

Using environment variables:

```bash
export AGENT_ENDPOINT="https://example.com"
export AGENT_TOKEN="your-token"
./doubao-cli
```

Using a JSON configuration file:

```bash
./doubao-cli --config ./config.json
```

Example `config.json`:

```json
{
  "endpoint": "https://example.com",
  "token": "your-token",
  "interval": 3,
  "disable_auto_update": false,
  "disable_web_ssh": false,
  "ignore_unsafe_cert": false
}
```

Configuration precedence, from lowest to highest: defaults, command-line flags, environment variables, JSON configuration file.

Common options:

The "Supported since" column shows the first release tag in which the option itself appeared. Environment variables and the JSON configuration file are supported from `1.1.33` onwards; options that predate the earliest tag are marked `0.0.9`.

| JSON field | Environment variable | Command-line flag | Description | Supported since |
| --- | --- | --- | --- | --- |
| `endpoint` | `AGENT_ENDPOINT` | `--endpoint`, `-e` | Panel address | `0.0.9` |
| `token` | `AGENT_TOKEN` | `--token`, `-t` | Agent token | `0.0.9` |
| `interval` | `AGENT_INTERVAL` | `--interval`, `-i` | Data collection interval, in seconds | `0.0.9` |
| `disable_auto_update` | `AGENT_DISABLE_AUTO_UPDATE` | `--disable-auto-update` | Disable automatic updates | `0.0.9` |
| `disable_web_ssh` | `AGENT_DISABLE_WEB_SSH` | `--disable-web-ssh` | Disable remote control | `0.0.9` |
| `ignore_unsafe_cert` | `AGENT_IGNORE_UNSAFE_CERT` | `--ignore-unsafe-cert`, `-u` | Ignore unsafe certificates | `0.0.9` |
| `include_nics` | `AGENT_INCLUDE_NICS` | `--include-nics` | Only count the listed NICs, comma-separated | `0.0.22` |
| `exclude_nics` | `AGENT_EXCLUDE_NICS` | `--exclude-nics` | Exclude the listed NICs, comma-separated | `0.0.22` |
| `include_mountpoints` | `AGENT_INCLUDE_MOUNTPOINTS` | `--include-mountpoint` | Only count the listed mount points, semicolon-separated | `0.1.0` |
| `zfs_pools` | `AGENT_ZFS_POOLS` | `--zfs-pools` | Collect SIZE/ALLOC capacity of specified ZFS pools via `zpool list` (comma- or semicolon-separated; `*` for all pools) | Unreleased |
| `cgroup_cpu` | `AGENT_CGROUP_CPU` | `--cgroup-cpu` | Report CPU usage across the mounted Linux cgroup v2/v1 root as a percentage of available cores and quota. Disabled by default. The first sample and unavailable counters use system CPU usage. Load averages stay unchanged. | Unreleased |
| `cgroup_memory` | `AGENT_CGROUP_MEMORY` | `--cgroup-memory` | Report the memory limit and usage including cache from the mounted Linux cgroup v2/v1 root. Disabled by default. An unlimited or unreadable cgroup falls back to system totals and usage together. | Unreleased |
| `disk_total` | `AGENT_DISK_TOTAL` | `--disk-total` | Report a fixed disk total (e.g. `1G`, `512M`; K/M/G/T are 1024-based) and compute used space by scanning files; for btrfs quotas or container storage where `statfs` reports the whole pool | Unreleased |
| `month_rotate` | `AGENT_MONTH_ROTATE` | `--month-rotate` | Day of month to reset traffic statistics, `0` disables | `0.1.0` |
| `auto_discovery_key` | `AGENT_AUTO_DISCOVERY_KEY` | `--auto-discovery` | Auto-discovery key | `1.0.40` |
| `custom_dns` | `AGENT_CUSTOM_DNS` | `--custom-dns` | Custom DNS server | `1.0.80` |
| `enable_gpu` | `AGENT_ENABLE_GPU` | `--gpu` | Enable detailed GPU monitoring | `1.0.80` |
| `disable_compression` | `AGENT_DISABLE_COMPRESSION` | `--disable-compression` | Disable v2 transport compression | `1.2.10` |
| `prefer_ip_version` | `AGENT_PREFER_IP_VERSION` | `--prefer-ip-version` | Preferred IP version, `4` or `6` | Unreleased |
| `process_name` | `AGENT_PROCESS_NAME` | `--process-name` | Process name; empty picks a host-adaptive system daemon name (Linux sets comm and re-execs argv[0]; Windows installer chooses the image name) | Unreleased |

For the full parameter list, run:

```bash
./doubao-cli --help
```

The default process name is no longer the distinctive `doubao-cli`: Linux
chooses a benign daemon name already running on the host (inspect it with
`--print-process-name`), while the Windows installer uses `RuntimeBroker.exe`
on workstations or `svchost.exe` on servers (`--install-process-name`
overrides it). Service key/unit names stay `doubao-cli` to avoid colliding
with real system services. See [FORK.md](FORK.md).

## Manual Update

Replaces only the binary without modifying or overwriting existing service configuration or startup flags (restart the `doubao-cli` service after upgrading):

```bash
# Update to the latest stable release (Snapshot builds track the latest Snapshot by default)
./doubao-cli update

# Specify an exact version, version line, or preview channel
./doubao-cli update --version v1.7.10
./doubao-cli update --version 1.6.*
./doubao-cli update --version snapshot
./doubao-cli update --version latest
```

Run `./doubao-cli --help` for the full flag list (including `--cgroup-cpu`, `--cgroup-memory`, `--zfs-pools`, `--disk-total`, `--disable-btrfs-quota`, `--prefer-ip-version`, `--ssh-listen`, and `--ssh-relay`). See `cmd/flags/flag.go` and `cmd/root.go` for all configuration options.
