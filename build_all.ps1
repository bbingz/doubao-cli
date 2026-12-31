# Requires: PowerShell 5+, Go toolchain, git (optional for version)

# Colors
$Red = 'Red'
$Green = 'Green'
$White = 'White'

# OS/ARCH matrix
$osList = @('windows', 'linux', 'darwin', 'freebsd')
$archList = @('amd64', 'arm64', '386', 'arm', 'loong64')

# Ensure build directory
$buildDir = Join-Path -Path (Get-Location) -ChildPath 'build'
New-Item -ItemType Directory -Force -Path $buildDir | Out-Null

# Detect version from git tags or fallback to dev
$version = (git describe --tags --abbrev=0 2>$null)
if (-not $version) { $version = 'dev' }
$version = $version.Trim()

# Release asset prefix and fork repo: auto-update looks for the same names.
$AssetPrefix = if ($env:ASSET_PREFIX) { $env:ASSET_PREFIX } else { 'doubao-cli' }
$ForkRepo = if ($env:FORK_REPO) { $env:FORK_REPO } else { 'bbingz/doubao-cli' }
if (-not $ForkRepo) { Write-Host 'WARNING: FORK_REPO is empty; auto-update will be disabled in this build.' -ForegroundColor Yellow }
$ldflags = "-s -w -X github.com/komari-monitor/komari-agent/update.CurrentVersion=$version -X github.com/komari-monitor/komari-agent/update.AssetPrefix=$AssetPrefix -X github.com/komari-monitor/komari-agent/update.Repo=$ForkRepo"

# Debranding: after the build, tools/debrand.go rewrites the upstream module
# path in place with a same-length neutral string, so the binary no longer
# contains github.com/komari-monitor/... (garble is not used: its Windows PE
# output fails to load on Go 1.27).

# Check go exists
if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
    Write-Host 'Go toolchain not found in PATH. Please install Go and try again.' -ForegroundColor $Red
    exit 1
}

$failedBuilds = @()

foreach ($goos in $osList) {
    foreach ($goarch in $archList) {
        # Skip loong64 outside Linux and existing unsupported combinations.
        if ((($goos -eq 'windows') -and ($goarch -eq 'arm')) -or
            (($goos -eq 'darwin') -and (($goarch -eq '386') -or ($goarch -eq 'arm'))) -or
            (($goos -ne 'linux') -and ($goarch -eq 'loong64'))) {
            continue
        }

        Write-Host "Building for $goos/$goarch..." -ForegroundColor $White

        $binaryName = "$AssetPrefix-$goos-$goarch"
        if ($goos -eq 'windows') { $binaryName = "$binaryName.exe" }
        $outPath = Join-Path $buildDir $binaryName

        # Set env per invocation
        $env:GOOS = $goos
        $env:GOARCH = $goarch
        $env:CGO_ENABLED = '0'

        & go build -buildvcs=false -trimpath -ldflags $ldflags -o "$outPath"
        $stepOk = ($LASTEXITCODE -eq 0)
        if ($stepOk) {
            # go run must use the host toolchain, not the cross target env.
            Remove-Item Env:GOOS -ErrorAction SilentlyContinue
            Remove-Item Env:GOARCH -ErrorAction SilentlyContinue
            Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
            & go run ./tools/debrand.go $outPath | Out-Null
            $stepOk = ($LASTEXITCODE -eq 0)
        }
        if ($stepOk -and $goos -eq 'darwin') {
            if (Get-Command codesign -ErrorAction SilentlyContinue) {
                & codesign --force --sign - $outPath | Out-Null
                if ($LASTEXITCODE -ne 0) {
                    Write-Host "codesign failed for $binaryName" -ForegroundColor $Red
                    $stepOk = $false
                }
            } else {
                Write-Host "WARNING: codesign unavailable; $binaryName is unsigned and Apple Silicon will SIGKILL it. Publish macOS artifacts from macOS/CI." -ForegroundColor Yellow
            }
        }
        if (-not $stepOk) {
            Write-Host "Failed to build for $goos/$goarch" -ForegroundColor $Red
            $failedBuilds += "$goos/$goarch"
        }
        else {
            Write-Host "Successfully built $binaryName" -ForegroundColor $Green
        }

        # Clear env to avoid affecting subsequent shells (optional)
        Remove-Item Env:GOOS -ErrorAction SilentlyContinue
        Remove-Item Env:GOARCH -ErrorAction SilentlyContinue
        Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
    }
}

if ($failedBuilds.Count -gt 0) {
    Write-Host "`nThe following builds failed:" -ForegroundColor $Red
    foreach ($b in $failedBuilds) { Write-Host "- $b" -ForegroundColor $Red }
}
else {
    Write-Host "`nAll builds completed successfully." -ForegroundColor $Green
}

Write-Host "`nBinaries are in the ./build directory." -ForegroundColor $White
