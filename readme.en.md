# doubao-cli

简体中文: [readme.md](readme.md) | English

Internal `doubao-cli` fork of `komari-agent`. See [FORK.md](FORK.md) for fork differences, build flags, and the embedded SSH channel.

## Configuration

Parameters can be passed as command-line flags, environment variables, or a JSON configuration file.

Minimal startup example:

```bash
./doubao-cli --endpoint "https://example.com" --token "your-token"
```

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

Run `./doubao-cli --help` for the full flag list (including `--cgroup-cpu`, `--zfs-pools`, `--disk-total`, `--disable-btrfs-quota`, `--prefer-ip-version`, `--ssh-listen`, and `--ssh-relay`).

## Manual Update

Replaces only the binary while keeping the existing service configuration and arguments (restart the `doubao-cli` service after updating):

```bash
# Update to the latest stable release (Snapshot builds track the latest Snapshot)
./doubao-cli update

# Target a specific version, version line, or snapshot channel
./doubao-cli update --version v1.7.0
./doubao-cli update --version 1.6.*
./doubao-cli update --version snapshot
./doubao-cli update --version latest
```

See `cmd/flags/flag.go` and `cmd/root.go` for all configuration options.
