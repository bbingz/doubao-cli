# PowerShell Shell Integration (OSC 633)
# 兼容 Windows PowerShell 5.1 与 PowerShell 7+

if ($env:NODE_SHELL_INTEGRATION -eq "1") {
    return
}
$env:NODE_SHELL_INTEGRATION = "1"

$script:__nodeEsc = [char]0x1b
$script:__nodeBel = [char]0x07
$script:__nodeInitialized = $false
$script:__nodeCmdPending = $false
$script:__nodeLastHistoryId = -1

function script:ConvertTo-NodeEscapedValue {
    param([string]$Value)
    if ([string]::IsNullOrEmpty($Value)) {
        return ""
    }
    if ($Value.Length -gt 2048) {
        $Value = $Value.Substring(0, 2048)
    }
    return $Value.Replace('\', '\\').Replace(';', '\x3b').Replace("`n", '\x0a').Replace("`r", '\x0d')
}

# 若存在 PSConsoleHostReadLine（PSReadLine），先挂钩以便命令回车执行前实时上报 633;E 与 633;C
if (Get-Command PSConsoleHostReadLine -ErrorAction SilentlyContinue) {
    $script:__nodeOrigReadLine = $function:PSConsoleHostReadLine
    function global:PSConsoleHostReadLine {
        $line = & $script:__nodeOrigReadLine
        if (-not [string]::IsNullOrWhiteSpace($line)) {
            $script:__nodeCmdPending = $true
            $cmdEsc = script:ConvertTo-NodeEscapedValue $line
            [Console]::Write("$script:__nodeEsc]633;E;$cmdEsc$script:__nodeBel$script:__nodeEsc]633;C$script:__nodeBel")
        }
        return $line
    }
}

$script:__nodeOrigPrompt = $function:prompt

function global:prompt {
    $lastSuccess = $?
    $lastExitCode = $global:LASTEXITCODE
    $exitCode = if ($lastSuccess) { 0 } elseif ($null -ne $lastExitCode -and $lastExitCode -ne 0) { $lastExitCode } else { 1 }

    $out = ""
    if ($script:__nodeInitialized) {
        $latestHistory = Get-History -Count 1 -ErrorAction SilentlyContinue
        $hasNewHistory = ($null -ne $latestHistory -and $latestHistory.Id -ne $script:__nodeLastHistoryId)
        if ($hasNewHistory) {
            $script:__nodeLastHistoryId = $latestHistory.Id
        }
        if ($script:__nodeCmdPending) {
            $script:__nodeCmdPending = $false
            $out += "$script:__nodeEsc]633;D;$exitCode$script:__nodeBel"
        } elseif ($hasNewHistory) {
            $cmdEsc = script:ConvertTo-NodeEscapedValue $latestHistory.CommandLine
            $out += "$script:__nodeEsc]633;E;$cmdEsc$script:__nodeBel$script:__nodeEsc]633;C$script:__nodeBel"
            $out += "$script:__nodeEsc]633;D;$exitCode$script:__nodeBel"
        } else {
            $out += "$script:__nodeEsc]633;D$script:__nodeBel"
        }
    }
    $script:__nodeInitialized = $true

    $cwd = (Get-Location).Path
    $cwdEsc = script:ConvertTo-NodeEscapedValue $cwd
    $out += "$script:__nodeEsc]633;P;Cwd=$cwdEsc$script:__nodeBel"
    $out += "$script:__nodeEsc]633;A$script:__nodeBel"

    if ($null -ne $script:__nodeOrigPrompt) {
        $promptText = & $script:__nodeOrigPrompt
    } else {
        $promptText = "PS $cwd> "
    }
    if ($null -eq $promptText) {
        $promptText = ""
    }

    $out += "$promptText$script:__nodeEsc]633;B$script:__nodeBel"
    $global:LASTEXITCODE = $lastExitCode
    return $out
}
