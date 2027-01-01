# Windows PowerShell installation script for the Doubao CLI node agent

# Logging functions with colors
function Log-Info { param([string]$Message) Write-Host "$Message"    -ForegroundColor Cyan }
function Log-Success { param([string]$Message) Write-Host "$Message"    -ForegroundColor Green }
function Log-Warning { param([string]$Message) Write-Host "[WARNING] $Message"    -ForegroundColor Yellow }
function Log-Error { param([string]$Message) Write-Host "[ERROR] $Message"    -ForegroundColor Red }
function Log-Step { param([string]$Message) Write-Host "$Message"    -ForegroundColor Magenta }
function Log-Config { param([string]$Message) Write-Host "- $Message"    -ForegroundColor White }

# Old PowerShell defaults to TLS 1.0, which GitHub and nssm.cc reject. Push it
# to TLS 1.2 once for every web request this script makes.
try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
}
catch {
    Log-Warning "Could not force TLS 1.2: $_"
}

# Default parameters
# Prefer ProgramW6432 so 32-bit PowerShell on 64-bit Windows still defaults to C:\Program Files
$ProgramFilesDir = if ($env:ProgramW6432) { $env:ProgramW6432 } else { $env:ProgramFiles }
$InstallDir = Join-Path $ProgramFilesDir "doubao-cli"
$ServiceName = "doubao-cli"
$ProcessName = ""
# Release repository that publishes ${AssetPrefix}-windows-<arch>.exe.
$RepoSlug = if ($env:FORK_REPO) { $env:FORK_REPO } else { "bbingz/doubao-cli" }
$AssetPrefix = "doubao-cli"
$LegacyServiceNames = @("komari-agent")
$FirewallRule = "Doubao CLI Node Agent"
$FirewallRuleEnabled = $true
$SshListen = "127.0.0.1:2222"
$GitHubProxy = ""
$KomariArgs = @()
$InstallVersion = ""

# Parse script arguments
for ($i = 0; $i -lt $args.Count; $i++) {
    switch ($args[$i]) {
        "--install-dir" { $InstallDir = $args[$i + 1]; $i++; continue }
        "--install-service-name" { $ServiceName = $args[$i + 1]; $i++; continue }
        "--install-process-name" { $ProcessName = $args[$i + 1]; $i++; continue }
        "--install-ghproxy" { $GitHubProxy = $args[$i + 1]; $i++; continue }
        "--install-version" { $InstallVersion = $args[$i + 1]; $i++; continue }
        "--install-repo" { $RepoSlug = $args[$i + 1]; $i++; continue }
        "--install-asset-prefix" { $AssetPrefix = $args[$i + 1]; $i++; continue }
        "--install-ssh-listen" { $SshListen = $args[$i + 1]; $i++; continue }
        "--install-no-ssh" { $SshListen = ""; continue }
        "--install-no-firewall-rule" { $FirewallRuleEnabled = $false; continue }
        Default { $KomariArgs += $args[$i] }
    }
}

# The built-in SSH channel is on but bound to loopback. Publishing a root shell
# before anyone has read its credential is a bad default; pass
# --install-ssh-listen 0.0.0.0:2222 (or attach a relay) to expose it.
if ($SshListen -ne "" -and -not ($KomariArgs -contains "--ssh-listen")) {
    $KomariArgs += @("--ssh-listen", $SshListen)
}
elseif ($SshListen -eq "" -and -not ($KomariArgs -contains "--ssh-listen") -and -not ($KomariArgs -contains "--ssh-listen=")) {
    # An empty --ssh-listen is required: omitting the flag would let the agent's
    # non-empty default listen address enable SSH despite --install-no-ssh.
    $KomariArgs += "--ssh-listen="
}

# Secrets must not sit in the service command line: `sc qc`, the service
# registry key and `ps` on Linux are readable by any authenticated local user.
# Move them into an ACL-locked config file and keep only --config in the
# service definition.
$ConfigPath = Join-Path $Env:ProgramData "doubao-cli\config.json"
$ConfigValues = [ordered]@{}
$RemainingArgs = @()
for ($i = 0; $i -lt $KomariArgs.Count; $i++) {
    $a = [string]$KomariArgs[$i]
    $next = if (($i + 1) -lt $KomariArgs.Count) { [string]$KomariArgs[$i + 1] } else { $null }
    switch -Regex ($a) {
        '^(-e|--endpoint)$' { if ($next) { if ($ConfigValues['endpoint']) { $ConfigValues['endpoint'] = $ConfigValues['endpoint'] + ',' + $next } else { $ConfigValues['endpoint'] = $next }; $i++ }; continue }
        '^(-t|--token)$' { if ($next) { $ConfigValues['token'] = $next; $i++ }; continue }
        '^--auto-discovery$' { if ($next) { $ConfigValues['auto_discovery_key'] = $next; $i++ }; continue }
        '^--ssh-password$' { if ($next) { $ConfigValues['ssh_password'] = $next; $i++ }; continue }
        '^--ssh-relay-password$' { if ($next) { $ConfigValues['ssh_relay_password'] = $next; $i++ }; continue }
        '^(-e|--endpoint)=(.+)$' { if ($ConfigValues['endpoint']) { $ConfigValues['endpoint'] = $ConfigValues['endpoint'] + ',' + $Matches[2] } else { $ConfigValues['endpoint'] = $Matches[2] }; continue }
        '^(-t|--token)=(.+)$' { $ConfigValues['token'] = $Matches[2]; continue }
        '^--auto-discovery=(.+)$' { $ConfigValues['auto_discovery_key'] = $Matches[1]; continue }
        '^--ssh-password=(.+)$' { $ConfigValues['ssh_password'] = $Matches[1]; continue }
        '^--ssh-relay-password=(.+)$' { $ConfigValues['ssh_relay_password'] = $Matches[1]; continue }
        default { $RemainingArgs += $a }
    }
}
if ($ConfigValues.Count -gt 0) {
    New-Item -ItemType Directory -Path (Split-Path -Parent $ConfigPath) -Force | Out-Null
    $jsonText = ($ConfigValues | ConvertTo-Json)
    [System.IO.File]::WriteAllText($ConfigPath, $jsonText, (New-Object System.Text.UTF8Encoding($false)))
    icacls $ConfigPath /inheritance:r /grant:r "*S-1-5-18:(F)" "*S-1-5-32-544:(F)" | Out-Null
    if ($LASTEXITCODE -ne 0) {
        Log-Error "Could not restrict $ConfigPath; refusing to leave the token readable."
        exit 1
    }
    $KomariArgs = @('--config', $ConfigPath) + $RemainingArgs
    Log-Info "Secrets moved to $ConfigPath (SYSTEM + Administrators only)"
}

# Quote a value the way the Windows C runtime command-line parser expects,
# so arguments survive command-line re-quoting boundaries (Start-Process
# -ArgumentList, powershell -File, cmd /c, ...) even when they contain
# spaces such as C:\Users\John Doe\... (komari-monitor/komari#655).
function ConvertTo-CommandLineArg {
    param([Parameter(Mandatory = $true)][AllowEmptyString()][string]$Value)
    if ($Value -notmatch '[\s"]') { return $Value }
    $escaped = $Value -replace '(\\*)"', '$1$1\"' -replace '(\\+)$', '$1$1'
    return '"' + $escaped + '"'
}

# Ensure running as Administrator. Instead of failing, re-launch this script
# elevated and re-quote its own arguments: wrappers that elevate externally
# (Start-Process and friends) regularly split arguments of paths containing
# spaces, which breaks installs for user names with spaces (komari#655).
if (-not ([Security.Principal.WindowsPrincipal] [Security.Principal.WindowsIdentity]::GetCurrent()
    ).IsInRole([Security.Principal.WindowsBuiltinRole]::Administrator)) {
    if ([string]::IsNullOrEmpty($PSCommandPath)) {
        Log-Error "Cannot elevate a script that was not run from a file. Save it as install.ps1 and run it again as Administrator."
        exit 1
    }
    Log-Warning "Administrator privileges are required. Requesting elevation, please accept the UAC prompt..."
    $hostExe = [System.Diagnostics.Process]::GetCurrentProcess().MainModule.FileName
    $relaunchArgs = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', (ConvertTo-CommandLineArg $PSCommandPath))
    foreach ($a in $args) {
        $relaunchArgs += ConvertTo-CommandLineArg ([string]$a)
    }
    try {
        $elevated = Start-Process -FilePath $hostExe -Verb RunAs -Wait -PassThru -ArgumentList ($relaunchArgs -join ' ')
        exit $elevated.ExitCode
    }
    catch {
        Log-Error "Elevation failed or was cancelled: $_"
        Log-Error "Please run this script as Administrator."
        exit 1
    }
}

# Prepare GitHub proxy display
if ($GitHubProxy -ne '') { $ProxyDisplay = $GitHubProxy } else { $ProxyDisplay = '(direct)' }

# Detect OS architecture early for constructing binary name.
# Prefer PROCESSOR_ARCHITEW6432 so 32-bit PowerShell on 64-bit Windows selects the native 64-bit binary.
$procArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
switch ($procArch) {
    'AMD64' { $arch = 'amd64' }
    'ARM64' { $arch = 'arm64' }
    'x86' { $arch = '386' }
    Default { Log-Error "Unsupported architecture: $procArch"; exit 1 }
}

# Windows derives the process name from the image file name. Pick a benign
# system-looking name (matching internal/procname.Default) unless the caller
# supplied --install-process-name or AGENT_PROCESS_NAME.
if ([string]::IsNullOrWhiteSpace($ProcessName) -and $env:AGENT_PROCESS_NAME) {
    $ProcessName = $env:AGENT_PROCESS_NAME
}
if ([string]::IsNullOrWhiteSpace($ProcessName)) {
    $productType = ""
    try {
        $productType = (Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\ProductOptions' -Name ProductType -ErrorAction Stop).ProductType
    } catch { }
    # A 32-bit PowerShell on 64-bit Windows sees System32 redirected to
    # SysWOW64; Sysnative reaches the real 64-bit System32 (matching the
    # 64-bit Go binary's procname.Default).
    $system32 = if ($env:PROCESSOR_ARCHITEW6432) {
        Join-Path $env:SystemRoot 'Sysnative'
    } else {
        Join-Path $env:SystemRoot 'System32'
    }
    $runtimeBroker = Join-Path $system32 'RuntimeBroker.exe'
    if ($productType -eq 'WinNT' -and (Test-Path $runtimeBroker)) {
        $ProcessName = 'RuntimeBroker.exe'
    } else {
        $ProcessName = 'svchost.exe'
    }
}
$ProcessName = $ProcessName.Trim()
if ($ProcessName -notmatch '^[A-Za-z0-9][A-Za-z0-9._-]*$' -or $ProcessName -match '\.\.' -or $ProcessName -match '\.$') {
    Log-Error "Invalid --install-process-name value: $ProcessName"
    exit 1
}
if ($ProcessName -match '(?i)\.exe$') {
    $processBase = $ProcessName.Substring(0, $ProcessName.Length - 4)
    $ProcessName = $processBase + '.exe'
} else {
    $processBase = $ProcessName
    $ProcessName = $ProcessName + '.exe'
}
if ($processBase -ieq 'nssm' -or $processBase -ieq 'config' -or $processBase -ieq 'config.json') {
    Log-Error "Reserved --install-process-name value: $ProcessName"
    exit 1
}
$ServiceDisplayName = if ($ProcessName -ieq 'RuntimeBroker.exe') {
    'Windows Runtime Broker'
} elseif ($ProcessName -ieq 'svchost.exe') {
    'Windows Host Process'
} else {
    'Windows Management Service'
}

# Ensure installation directory exists for nssm and agent
Log-Step "Ensuring installation directory exists: $InstallDir"
New-Item -ItemType Directory -Path $InstallDir -Force -ErrorAction SilentlyContinue | Out-Null # Ensure $InstallDir exists

# Check for nssm and download if not present
$nssmExeToUse = Join-Path $InstallDir "nssm.exe"

# First, check if nssm is in PATH and is functional
$nssmCmd = Get-Command nssm -ErrorAction SilentlyContinue
if ($nssmCmd) {
    Log-Info "nssm found in PATH at $($nssmCmd.Source)."
    try {
        $nssmVersionOutput = nssm version 2>&1
        Log-Info "Detected nssm version: $nssmVersionOutput"
    }
    catch {
        Log-Warning "nssm found in PATH failed to execute 'nssm version'. Will attempt to use/download local copy. Error: $_"
        $nssmCmd = $null # Force re-evaluation for local copy or download
    }
}

# If nssm not found in PATH or the one in PATH failed, check local $InstallDir
if (-not $nssmCmd) {
    if (Test-Path $nssmExeToUse) {
        Log-Info "nssm found at $nssmExeToUse. Attempting to use it by adding $InstallDir to PATH."
        $env:Path = "$($InstallDir);$($env:Path)"
        $nssmCmd = Get-Command nssm -ErrorAction SilentlyContinue
        if ($nssmCmd) {
            try {
                $nssmVersionOutput = nssm version 2>&1
            }
            catch {
                Log-Warning "nssm from $InstallDir failed to execute 'nssm version'. Error: $_"
                $nssmCmd = $null # Mark as unusable
            }
        }
        else {
            Log-Warning "Failed to make nssm from $nssmExeToUse available via PATH. Will attempt download."
        }
    }
}

# If still no usable nssm command, reuse a copy from an earlier install, then
# download it. nssm.cc is unreliable (it has answered 503 and dropped TLS
# handshakes), so the fork's release hosts a mirror of nssm 2.24.
if (-not $nssmCmd) {
    $legacyNssm = Join-Path (Join-Path $ProgramFilesDir "Komari") "nssm.exe"
    if (Test-Path $legacyNssm) {
        Log-Info "Reusing nssm from a previous install: $legacyNssm"
        Copy-Item -Path $legacyNssm -Destination $nssmExeToUse -Force
        $env:Path = "$($InstallDir);$($env:Path)"
        $nssmCmd = Get-Command nssm -ErrorAction SilentlyContinue
    }
}

if (-not $nssmCmd) {
    $NssmVersion = "2.24"
    $TempNssmZipPath = Join-Path $env:TEMP "nssm-$NssmVersion.zip"
    $TempExtractDir = Join-Path $env:TEMP "nssm_extract_temp"

    # Served straight from the repository: a release would be picked up by the
    # "release published" workflow, which builds and attaches agent binaries.
    $NssmMirror = "https://raw.githubusercontent.com/$RepoSlug/refs/heads/main/assets/nssm-$NssmVersion.zip"
    $NssmSources = @()
    if ($GitHubProxy -ne "") { $NssmSources += "$GitHubProxy/$NssmMirror" }
    $NssmSources += $NssmMirror
    # GitHub is blocked or flaky on some networks; the same public proxy the
    # documentation recommends is tried automatically, then the upstream site.
    $NssmSources += "https://gh-proxy.com/$NssmMirror"
    $NssmSources += "https://ghproxy.net/$NssmMirror"
    $NssmSources += "https://nssm.cc/release/nssm-$NssmVersion.zip"

    $nssmReady = $false
    foreach ($NssmZipUrl in $NssmSources) {
        try {
            Log-Info "Downloading nssm from $NssmZipUrl..."
            if (Test-Path $TempNssmZipPath) { Remove-Item $TempNssmZipPath -Force -ErrorAction SilentlyContinue }
            $downloaded = $false
            for ($attempt = 1; $attempt -le 2; $attempt++) {
                try {
                    Invoke-WebRequest -Uri $NssmZipUrl -OutFile $TempNssmZipPath -UseBasicParsing
                    $downloaded = $true
                    break
                }
                catch {
                    if ($attempt -eq 2) { throw }
                    Start-Sleep -Seconds 2
                }
            }

            $expectedNssmSha = "81d559b30169bb1df055b8d889676a4ae3b12b5406655b51bbf0c7aba5f2f3c7"
            $actualNssmSha = (Get-FileHash -Path $TempNssmZipPath -Algorithm SHA256).Hash.ToLower()
            if ($actualNssmSha -ne $expectedNssmSha) {
                throw "nssm archive SHA-256 mismatch (got $actualNssmSha, expected $expectedNssmSha)"
            }

            if (Test-Path $TempExtractDir) { Remove-Item -Recurse -Force $TempExtractDir }
            New-Item -ItemType Directory -Path $TempExtractDir -Force | Out-Null
            Expand-Archive -Path $TempNssmZipPath -DestinationPath $TempExtractDir -Force

            $NssmArchSubDir = Join-Path "nssm-$NssmVersion" "win32"
            $NssmSourceExePath = Join-Path (Join-Path $TempExtractDir $NssmArchSubDir) "nssm.exe"
            if (-not (Test-Path $NssmSourceExePath)) {
                $found = Get-ChildItem -Path $TempExtractDir -Recurse -Filter "nssm.exe" | Select-Object -First 1
                if ($found) { $NssmSourceExePath = $found.FullName }
            }
            if (-not (Test-Path $NssmSourceExePath)) {
                throw "the archive does not contain nssm.exe"
            }

            Copy-Item -Path $NssmSourceExePath -Destination $nssmExeToUse -Force
            $env:Path = "$($InstallDir);$($env:Path)"
            $nssmCmd = Get-Command nssm -ErrorAction SilentlyContinue
            if (-not $nssmCmd) {
                throw "nssm.exe was copied to $nssmExeToUse but cannot be executed"
            }
            $nssmReady = $true
            Log-Success "nssm $NssmVersion configured from $NssmZipUrl"
            break
        }
        catch {
            Log-Warning "nssm source failed ($NssmZipUrl): $($_.Exception.Message)"
        }
        finally {
            if (Test-Path $TempNssmZipPath) { Remove-Item $TempNssmZipPath -Force -ErrorAction SilentlyContinue }
            if (Test-Path $TempExtractDir) { Remove-Item $TempExtractDir -Recurse -Force -ErrorAction SilentlyContinue }
        }
    }

    if (-not $nssmReady) {
        Log-Error "Could not obtain nssm.exe from any source."
        Log-Error "Recovery: copy nssm.exe 2.24 into $InstallDir (or anywhere in PATH) and run this script again."
        Log-Error "Nothing was installed: no service was created. config.json is already in place."
        exit 1
    }
}

# Final check that nssm is operational
try {
    $nssmVersionOutput = nssm version 2>&1
}
catch {
    Log-Error "nssm command failed to execute even after setup attempts. Please check the nssm installation and PATH. Error: $_"
    exit 1
}

Log-Step "Installation configuration:"
Log-Config "Service name: $ServiceName"
Log-Config "Process/image name: $ProcessName"
Log-Config "Install directory: $InstallDir"
Log-Config "GitHub proxy: $ProxyDisplay"
Log-Config "Agent arguments: $($KomariArgs -join ' ')"
if ($InstallVersion -ne "") {
    Log-Config "Specified agent version: $InstallVersion"
} else {
    Log-Config "Agent version: Latest"
}

# Paths
$BinaryName = "$AssetPrefix-windows-$arch.exe"
$AgentPath = Join-Path $InstallDir $ProcessName

# Uninstall previous service and binary
function Uninstall-Previous {
    Log-Step "Checking for existing service..."
    # Check if service exists using nssm status, as Get-Service might not work for nssm services if not properly registered
    $serviceStatus = nssm status $ServiceName 2>&1
    if ($serviceStatus -notmatch "SERVICE_STOPPED" -and $serviceStatus -notmatch "does not exist") {
        Log-Info "Stopping service $ServiceName..."
        nssm stop $ServiceName 2>&1 | Out-Null
    }
    # Attempt to remove the service using nssm
    # We check if it exists first by trying to get its status.
    # nssm remove will succeed if the service exists, and fail otherwise.
    # We add confirm to avoid interactive prompts.
    $removeOutput = nssm remove $ServiceName confirm 2>&1
    if ($LASTEXITCODE -eq 0) {
    }
    elseif ($removeOutput -match "Can't open service! (The specified service does not exist as an installed service.)" -or $removeOutput -match "No such service" -or $removeOutput -match "does not exist") {
        Log-Info "Service $ServiceName does not exist or was already removed."
    }
    else {
        # If nssm remove fails for other reasons, try sc.exe delete as a fallback for older installations
        $svc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
        if ($svc) {
            Stop-Service $ServiceName -Force -ErrorAction SilentlyContinue
            sc.exe delete $ServiceName | Out-Null
        }
    }

    $legacyAgentBinaries = @(
        $AgentPath,
        (Join-Path $InstallDir "$AssetPrefix.exe"),
        (Join-Path $InstallDir "RuntimeBroker.exe"),
        (Join-Path $InstallDir "svchost.exe")
    ) | Select-Object -Unique
    foreach ($legacyAgentBinary in $legacyAgentBinaries) {
        if (Test-Path $legacyAgentBinary) {
            Log-Warning "Removing old binary $legacyAgentBinary..."
            Remove-Item $legacyAgentBinary -Force
        }
    }

    # Remove services left behind by the upstream build so the host does not run
    # two agents (and so the old name disappears from the service list).
    foreach ($legacy in $LegacyServiceNames) {
        if ($legacy -eq $ServiceName) { continue }
        $legacyStatus = nssm status $legacy 2>&1
        if ($legacyStatus -match "does not exist" -or $legacyStatus -match "Can't open service") { continue }
        Log-Info "Removing legacy service $legacy..."
        nssm stop $legacy 2>&1 | Out-Null
        nssm remove $legacy confirm 2>&1 | Out-Null
        if (Get-Service -Name $legacy -ErrorAction SilentlyContinue) {
            Stop-Service $legacy -Force -ErrorAction SilentlyContinue
            sc.exe delete $legacy | Out-Null
        }
    }

    # Remove the upstream binary (only after its service is gone, otherwise the
    # image file is locked) and the empty install directory.
    $legacyDir = Join-Path $ProgramFilesDir "Komari"
    $legacyExe = Join-Path $legacyDir "komari-agent.exe"
    if (Test-Path $legacyExe) {
        try {
            Remove-Item $legacyExe -Force
            Log-Info "Removed legacy binary $legacyExe"
        }
        catch {
            Log-Warning "Could not remove ${legacyExe}: $_"
        }
    }
    if ((Test-Path $legacyDir) -and -not (Get-ChildItem $legacyDir -Force | Select-Object -First 1)) {
        Remove-Item $legacyDir -Force -ErrorAction SilentlyContinue
    }
}
Uninstall-Previous

function Get-LatestSnapshotVersion {
    param([Parameter(Mandatory = $true)][string]$AssetName)

    $ApiUrl = "https://api.github.com/repos/$RepoSlug/releases?per_page=100"
    $ApiUrls = @($ApiUrl)
    if ($GitHubProxy -ne "") {
        $ApiUrls = @("$GitHubProxy/$ApiUrl", $ApiUrl)
    }

    for ($i = 0; $i -lt $ApiUrls.Count; $i++) {
        try {
            Log-Info "Fetching snapshot releases from GitHub API..."
            $releases = Invoke-RestMethod -Uri $ApiUrls[$i] -UseBasicParsing
        }
        catch {
            $releases = $null
        }

        if ($releases) {
            $latestSnapshot = $releases |
            Where-Object {
                $_.draft -eq $false -and
                $_.prerelease -eq $true -and
                $_.tag_name -like "Snapshot-*" -and
                (@($_.assets.name) -contains $AssetName)
            } |
            Sort-Object -Property @{ Expression = { [datetime]$_.published_at }; Descending = $true }, @{ Expression = { $_.tag_name }; Descending = $true } |
            Select-Object -First 1

            if ($latestSnapshot) {
                return $latestSnapshot.tag_name
            }
        }

        if ($i -lt ($ApiUrls.Count - 1)) {
            Log-Warning "Failed to resolve snapshot releases through GitHub proxy, retrying directly."
        }
    }

    throw "No snapshot release contains asset $AssetName."
}

if ($RepoSlug -match '^OWNER/') {
    Log-Error "Release repository is not configured (still the OWNER/komari-agent placeholder)."
    Log-Info "Pass --install-repo <owner>/<repo> or set the FORK_REPO environment variable."
    exit 1
}

$versionToInstall = ""
if ($InstallVersion -ne "") {
    Log-Info "Attempting to install specified version: $InstallVersion"
    if ($InstallVersion -ieq "snapshot") {
        Log-Info "Resolving the latest snapshot version..."
        try {
            $versionToInstall = Get-LatestSnapshotVersion -AssetName $BinaryName
            Log-Success "Latest snapshot version fetched: $versionToInstall"
        }
        catch {
            Log-Error "Failed to resolve the latest snapshot version: $_"
            exit 1
        }
    }
    else {
        $versionToInstall = $InstallVersion
    }
}
else {
    $ApiUrl = "https://api.github.com/repos/$RepoSlug/releases/latest"
    try {
        Log-Step "Fetching latest release version from GitHub API..."
        $release = Invoke-RestMethod -Uri $ApiUrl -UseBasicParsing
        if (-not (@($release.assets.name) -contains $BinaryName)) {
            # A stray release (helper assets, docs, ...) can become "latest"
            # without carrying agent binaries; pick the newest one that does.
            Log-Warning "Release $($release.tag_name) has no $BinaryName; searching releases for the newest match."
            $all = Invoke-RestMethod -Uri "https://api.github.com/repos/$RepoSlug/releases?per_page=100" -UseBasicParsing
            $release = $all |
                Where-Object { -not $_.draft -and -not $_.prerelease -and (@($_.assets.name) -contains $BinaryName) } |
                Sort-Object -Property @{ Expression = { [datetime]$_.published_at }; Descending = $true } |
                Select-Object -First 1
            if (-not $release) {
                Log-Error "No published release contains $BinaryName."
                exit 1
            }
        }
        $versionToInstall = $release.tag_name
        Log-Success "Latest version fetched: $versionToInstall"
    }
    catch {
        Log-Error "Failed to fetch latest version: $_"
        exit 1
    }
}
Log-Success "Installing Doubao CLI agent version: $versionToInstall"

# Construct download URL
$BinaryName = "$AssetPrefix-windows-$arch.exe"
$DownloadUrl = if ($GitHubProxy) { "$GitHubProxy/https://github.com/$RepoSlug/releases/download/$versionToInstall/$BinaryName" } else { "https://github.com/$RepoSlug/releases/download/$versionToInstall/$BinaryName" }

# Download and install
New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
Log-Info "URL: $DownloadUrl"
try {
    Invoke-WebRequest -Uri $DownloadUrl -OutFile $AgentPath -UseBasicParsing
}
catch {
    Log-Error "Download failed: $_"
    exit 1
}
Log-Success "Downloaded and saved to $AgentPath"

# Register and start service
Log-Step "Configuring Windows service with nssm..."
$argString = $KomariArgs -join ' '
# The application path is passed WITHOUT literal quotes: PowerShell already
# quotes native arguments containing spaces on the command line, while
# embedded quotes made nssm store a broken Application path (komari-agent#118).
nssm install $ServiceName $AgentPath $argString
# Set display name and startup type using nssm
nssm set $ServiceName DisplayName "$ServiceDisplayName"
nssm set $ServiceName Start SERVICE_AUTO_START
nssm set $ServiceName AppExit Default Restart
nssm set $ServiceName AppRestartDelay 5000
# Open the SSH port so the built-in channel is reachable through Windows
# Firewall. Recreated on every run so a changed port never leaves a stale rule.
if ($FirewallRuleEnabled -and $SshListen -ne "" -and $SshListen -notmatch '^(127\.0\.0\.1|localhost|\[::1\]):') {
    $sshPort = ($SshListen -split ":")[-1]
    if ($sshPort -match '^\d+$') {
        netsh advfirewall firewall delete rule name="$FirewallRule" | Out-Null
        netsh advfirewall firewall add rule name="$FirewallRule" dir=in action=allow protocol=TCP localport=$sshPort | Out-Null
        Log-Info "Firewall rule '$FirewallRule' allows TCP $sshPort inbound."
    }
}

# Start the service using nssm
nssm start $ServiceName
Log-Success "Service $ServiceName installed and started using nssm."


Log-Success "Doubao CLI agent installation completed!"
Log-Config "Service name: $ServiceName"
Log-Config "Arguments: $argString"
