$ErrorActionPreference = 'Stop'

$RootDir = Split-Path -Parent $PSScriptRoot
$Installer = [System.IO.Path]::Combine($RootDir, 'deploy', 'install-mcp.ps1')

if (-not (Test-Path -LiteralPath $Installer)) {
    [Console]::Error.WriteLine("FAIL: installer not found at $Installer")
    exit 1
}

$script:PassCount = 0
$script:FailCount = 0
$script:PsExe = (Get-Process -Id $PID).Path
$script:TestRoot = [System.IO.Path]::Combine([System.IO.Path]::GetTempPath(), "ado-ps1-test-" + [System.Guid]::NewGuid().ToString('N'))
[void][System.IO.Directory]::CreateDirectory($script:TestRoot)

function Record-Fail {
    param([string]$Message)
    [Console]::Error.WriteLine("FAIL: $Message")
    $script:FailCount++
}

function Record-Pass {
    $script:PassCount++
}

function New-EnvDir {
    param([string]$Name)
    $d = [System.IO.Path]::Combine($script:TestRoot, $Name)
    if (Test-Path -LiteralPath $d) {
        Remove-Item -LiteralPath $d -Recurse -Force
    }
    foreach ($sub in @('home', 'xdg', 'appdata', 'localappdata')) {
        [void][System.IO.Directory]::CreateDirectory([System.IO.Path]::Combine($d, $sub))
    }
    return $d
}

function Quote-Arg {
    param([string]$Arg)
    if ($Arg -eq '') { return '""' }
    if ($Arg -notmatch '[\s"]') { return $Arg }
    $escaped = $Arg -replace '(\\*)"', '$1$1\"'
    $escaped = $escaped -replace '(\\+)$', '$1$1'
    return '"' + $escaped + '"'
}

function Invoke-Installer {
    param(
        [string]$EnvDir,
        [string[]]$InstallerArgs,
        [string]$CustomPath = ''
    )

    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $script:PsExe
    $allArgs = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', $Installer)
    if ($InstallerArgs) {
        $allArgs += $InstallerArgs
    }
    $psi.Arguments = (($allArgs | ForEach-Object { Quote-Arg $_ }) -join ' ')
    $psi.WorkingDirectory = $RootDir
    $psi.UseShellExecute = $false
    $psi.RedirectStandardInput = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $psi.StandardOutputEncoding = [System.Text.Encoding]::UTF8
    $psi.StandardErrorEncoding = [System.Text.Encoding]::UTF8

    $psi.EnvironmentVariables['HOME'] = [System.IO.Path]::Combine($EnvDir, 'home')
    $psi.EnvironmentVariables['USERPROFILE'] = [System.IO.Path]::Combine($EnvDir, 'home')
    $psi.EnvironmentVariables['XDG_CONFIG_HOME'] = [System.IO.Path]::Combine($EnvDir, 'xdg')
    $psi.EnvironmentVariables['APPDATA'] = [System.IO.Path]::Combine($EnvDir, 'appdata')
    $psi.EnvironmentVariables['LOCALAPPDATA'] = [System.IO.Path]::Combine($EnvDir, 'localappdata')
    if ($CustomPath -ne '') {
        $psi.EnvironmentVariables['PATH'] = $CustomPath
    }

    $proc = New-Object System.Diagnostics.Process
    $proc.StartInfo = $psi
    [void]$proc.Start()
    $proc.StandardInput.Close()

    $outTask = $proc.StandardOutput.ReadToEndAsync()
    $errTask = $proc.StandardError.ReadToEndAsync()
    $proc.WaitForExit()

    return [PSCustomObject]@{
        ExitCode = $proc.ExitCode
        Stdout   = $outTask.Result
        Stderr   = $errTask.Result
    }
}

function Assert-ExitCode {
    param($Result, [int]$Expected, [string]$Context)
    if ($Result.ExitCode -ne $Expected) {
        Record-Fail "$Context`: expected exit $Expected, got $($Result.ExitCode); stderr=$($Result.Stderr); stdout=$($Result.Stdout)"
        return $false
    }
    return $true
}

function Assert-NonZero {
    param($Result, [string]$Context)
    if ($Result.ExitCode -eq 0) {
        Record-Fail "$Context`: expected non-zero exit, got 0; stdout=$($Result.Stdout)"
        return $false
    }
    return $true
}

function Assert-Contains {
    param([string]$Haystack, [string]$Needle, [string]$Context)
    if ($null -eq $Haystack -or -not $Haystack.Contains($Needle)) {
        Record-Fail "$Context`: expected output to contain '$Needle', got '$Haystack'"
        return $false
    }
    return $true
}

function Assert-NotContains {
    param([string]$Haystack, [string]$Needle, [string]$Context)
    if ($null -ne $Haystack -and $Haystack.Contains($Needle)) {
        Record-Fail "$Context`: did not expect output to contain '$Needle'"
        return $false
    }
    return $true
}

function Assert-NoBomAndLf {
    param([string]$Path, [string]$Context)
    if (-not (Test-Path -LiteralPath $Path -PathType Leaf)) {
        Record-Fail "$Context`: expected file to exist: $Path"
        return $false
    }
    $bytes = [System.IO.File]::ReadAllBytes($Path)
    if ($bytes.Length -ge 3 -and $bytes[0] -eq 0xEF -and $bytes[1] -eq 0xBB -and $bytes[2] -eq 0xBF) {
        Record-Fail "$Context`: $Path contains UTF-8 BOM"
        return $false
    }
    if ($bytes -contains 13) {
        Record-Fail "$Context`: $Path contains CR/CRLF byte (0x0D)"
        return $false
    }
    return $true
}

function Assert-BytesIdentical {
    param([string]$PathA, [string]$PathB, [string]$Context)
    if (-not (Test-Path -LiteralPath $PathA -PathType Leaf)) {
        Record-Fail "$Context`: missing file $PathA"
        return $false
    }
    if (-not (Test-Path -LiteralPath $PathB -PathType Leaf)) {
        Record-Fail "$Context`: missing file $PathB"
        return $false
    }
    $a = [System.IO.File]::ReadAllBytes($PathA)
    $b = [System.IO.File]::ReadAllBytes($PathB)
    if ($a.Length -ne $b.Length) {
        Record-Fail "$Context`: byte length mismatch ($($a.Length) vs $($b.Length))"
        return $false
    }
    for ($i = 0; $i -lt $a.Length; $i++) {
        if ($a[$i] -ne $b[$i]) {
            Record-Fail "$Context`: byte mismatch at offset $i"
            return $false
        }
    }
    return $true
}

function Write-Utf8NoBom {
    param([string]$Path, [string]$Content)
    $parent = Split-Path -Parent $Path
    if ($parent -and -not (Test-Path -LiteralPath $parent)) {
        [void][System.IO.Directory]::CreateDirectory($parent)
    }
    [System.IO.File]::WriteAllText($Path, $Content, (New-Object System.Text.UTF8Encoding($false)))
}

function Read-TextOrEmpty {
    param([string]$Path)
    if (-not (Test-Path -LiteralPath $Path -PathType Leaf)) {
        return ''
    }
    return [System.IO.File]::ReadAllText($Path)
}

function Parse-JsonOrNull {
    param([string]$Raw, [string]$Context)
    if ([string]::IsNullOrWhiteSpace($Raw)) {
        Record-Fail "$Context`: empty JSON"
        return $null
    }
    try {
        return ($Raw | ConvertFrom-Json)
    } catch {
        Record-Fail "$Context`: invalid JSON: $($_.Exception.Message)"
        return $null
    }
}

function Has-Prop {
    param($Obj, [string]$Name)
    if ($null -eq $Obj) { return $false }
    return ($null -ne $Obj.PSObject.Properties[$Name])
}

function Assert-ArrayEqual {
    param($Actual, [string[]]$Expected, [string]$Context)
    $actArr = @($Actual)
    if ($actArr.Count -ne $Expected.Count) {
        Record-Fail "$Context`: array length mismatch (expected $($Expected.Count), got $($actArr.Count))"
        return $false
    }
    for ($i = 0; $i -lt $Expected.Count; $i++) {
        if ([string]$actArr[$i] -ne $Expected[$i]) {
            Record-Fail "$Context`: array[$i] expected '$($Expected[$i])', got '$($actArr[$i])'"
            return $false
        }
    }
    return $true
}

# ---------------------------------------------------------------------------
# 1. Plugin Mode: Antigravity & Claude Code
# ---------------------------------------------------------------------------
function Test-PluginAntigravity {
    $envDir = New-EnvDir 'plugin_antigravity'
    $homeDir = [System.IO.Path]::Combine($envDir, 'home')
    $globalCfg = [System.IO.Path]::Combine($homeDir, '.gemini', 'config', 'mcp_config.json')
    $globalOrig = [System.IO.Path]::Combine($envDir, 'global_orig.json')
    $otherKeep = [System.IO.Path]::Combine($homeDir, '.gemini', 'config', 'plugins', 'other-plugin', 'keep.txt')

    Write-Utf8NoBom $globalCfg "{`"mcpServers`":{`"existing`":{`"command`":`"node`",`"args`":[`"srv.js`"]}}}`n"
    Write-Utf8NoBom $globalOrig ([System.IO.File]::ReadAllText($globalCfg))
    Write-Utf8NoBom $otherKeep "keep`n"

    $r = Invoke-Installer $envDir @('--client', 'antigravity', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'antigravity plugin install')

    $pdir = [System.IO.Path]::Combine($homeDir, '.gemini', 'config', 'plugins', 'agent-devcontainers-orchestrator')
    $pluginJsonPath = [System.IO.Path]::Combine($pdir, 'plugin.json')
    $mcpCfgPath = [System.IO.Path]::Combine($pdir, 'mcp_config.json')

    [void](Assert-NoBomAndLf $pluginJsonPath 'antigravity plugin.json')
    [void](Assert-NoBomAndLf $mcpCfgPath 'antigravity mcp_config.json')
    [void](Assert-BytesIdentical $globalCfg $globalOrig 'antigravity plugin must not modify global mcp_config.json')
    if (Test-Path -LiteralPath "$globalCfg.bak") {
        Record-Fail 'antigravity plugin must not create global .bak'
    }

    $pj = Parse-JsonOrNull (Read-TextOrEmpty $pluginJsonPath) 'antigravity plugin.json'
    if ($null -ne $pj) {
        if ($pj.name -ne 'agent-devcontainers-orchestrator' -or
            $pj.displayName -ne 'Agent Devcontainers Orchestrator' -or
            $pj.version -ne '1.0.5' -or
            $pj.description -ne 'Isolated devcontainer slot pool orchestrator and security sandbox MCP server' -or
            $pj.mcpServers -ne './mcp_config.json') {
            Record-Fail 'antigravity plugin.json schema mismatch'
        }
    }

    $mc = Parse-JsonOrNull (Read-TextOrEmpty $mcpCfgPath) 'antigravity mcp_config.json'
    if ($null -ne $mc) {
        if (-not (Has-Prop $mc.mcpServers 'mcp')) {
            Record-Fail 'antigravity mcp_config.json missing default key mcp'
        } else {
            $entry = $mc.mcpServers.PSObject.Properties['mcp'].Value
            if ($entry.command -ne 'docker') { Record-Fail 'antigravity mcp command mismatch' }
            [void](Assert-ArrayEqual $entry.args @('exec', '-i', 'devcontainer-orchestrator', 'agent-devcontainers-orchestrator-mcp') 'antigravity mcp args')
        }
    }

    # Idempotent rerun
    $mcpBefore = [System.IO.Path]::Combine($envDir, 'mcp_before.json')
    if (Test-Path -LiteralPath $mcpCfgPath -PathType Leaf) {
        [System.IO.File]::Copy($mcpCfgPath, $mcpBefore, $true)
    }
    $r = Invoke-Installer $envDir @('--client', 'antigravity', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'antigravity plugin rerun')
    [void](Assert-BytesIdentical $mcpCfgPath $mcpBefore 'antigravity idempotent rerun')

    # Custom --server-name override
    $r = Invoke-Installer $envDir @('--client', 'antigravity', '--transport', 'docker', '--server-name', 'custom-mcp')
    [void](Assert-ExitCode $r 0 'antigravity plugin custom server-name')
    $mc2 = Parse-JsonOrNull (Read-TextOrEmpty $mcpCfgPath) 'antigravity custom server-name'
    if ($null -ne $mc2) {
        if (-not (Has-Prop $mc2.mcpServers 'custom-mcp') -or (Has-Prop $mc2.mcpServers 'mcp')) {
            Record-Fail 'antigravity custom server-name override failed'
        }
    }

    # --remove-legacy-name in plugin mode leaves global config untouched and prints note
    Write-Utf8NoBom $globalCfg "{`"mcpServers`":{`"agent-mcp`":{`"command`":`"old`"}}}`n"
    Write-Utf8NoBom $globalOrig ([System.IO.File]::ReadAllText($globalCfg))
    $r = Invoke-Installer $envDir @('--client', 'antigravity', '--transport', 'docker', '--remove-legacy-name')
    [void](Assert-ExitCode $r 0 'antigravity plugin --remove-legacy-name')
    [void](Assert-BytesIdentical $globalCfg $globalOrig 'plugin --remove-legacy-name must not touch global config')
    [void](Assert-Contains ($r.Stdout + $r.Stderr) '--mode config' 'plugin --remove-legacy-name guidance')

    # Uninstall removes only plugin dir
    $r = Invoke-Installer $envDir @('--client', 'antigravity', '--uninstall')
    [void](Assert-ExitCode $r 0 'antigravity plugin uninstall')
    if (Test-Path -LiteralPath $pdir) { Record-Fail 'antigravity plugin dir not removed' }
    if (-not (Test-Path -LiteralPath $otherKeep)) { Record-Fail 'sibling plugin removed unexpectedly' }
    [void](Assert-BytesIdentical $globalCfg $globalOrig 'global config untouched on plugin uninstall')

    # Uninstall idempotent
    $r = Invoke-Installer $envDir @('--client', 'antigravity', '--uninstall')
    [void](Assert-ExitCode $r 0 'antigravity plugin uninstall idempotent')

    # Dry-run creates zero files
    $envDry = New-EnvDir 'plugin_antigravity_dry'
    $r = Invoke-Installer $envDry @('--client', 'antigravity', '--transport', 'docker', '--dry-run')
    [void](Assert-ExitCode $r 0 'antigravity plugin dry-run')
    if (Test-Path -LiteralPath ([System.IO.Path]::Combine($envDry, 'home', '.gemini'))) {
        Record-Fail 'antigravity dry-run wrote files'
    }

    Record-Pass
}

function Test-PluginClaudeCode {
    $envDir = New-EnvDir 'plugin_claude'
    $homeDir = [System.IO.Path]::Combine($envDir, 'home')
    $globalCfg = [System.IO.Path]::Combine($homeDir, '.claude.json')
    $globalOrig = [System.IO.Path]::Combine($envDir, 'claude_orig.json')
    $otherKeep = [System.IO.Path]::Combine($homeDir, '.claude', 'plugins', 'other', 'keep.txt')

    Write-Utf8NoBom $globalCfg "{`"numStartups`":3,`"mcpServers`":{`"other`":{`"command`":`"echo`"}}}`n"
    Write-Utf8NoBom $globalOrig ([System.IO.File]::ReadAllText($globalCfg))
    Write-Utf8NoBom $otherKeep "keep`n"

    $r = Invoke-Installer $envDir @('--client', 'claude-code', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'claude-code plugin install')

    $pdir = [System.IO.Path]::Combine($homeDir, '.claude', 'plugins', 'agent-devcontainers-orchestrator')
    $pluginJsonPath = [System.IO.Path]::Combine($pdir, '.claude-plugin', 'plugin.json')
    $mcpJsonPath = [System.IO.Path]::Combine($pdir, '.mcp.json')

    [void](Assert-NoBomAndLf $pluginJsonPath 'claude plugin.json')
    [void](Assert-NoBomAndLf $mcpJsonPath 'claude .mcp.json')
    [void](Assert-BytesIdentical $globalCfg $globalOrig 'claude plugin must not touch ~/.claude.json')

    $pj = Parse-JsonOrNull (Read-TextOrEmpty $pluginJsonPath) 'claude plugin.json'
    if ($null -ne $pj) {
        if ($pj.name -ne 'agent-devcontainers-orchestrator' -or
            $pj.version -ne '1.0.5' -or
            $pj.description -ne 'Isolated devcontainer slot pool orchestrator and security sandbox MCP server') {
            Record-Fail 'claude plugin.json schema mismatch'
        }
    }

    $mc = Parse-JsonOrNull (Read-TextOrEmpty $mcpJsonPath) 'claude .mcp.json'
    if ($null -ne $mc) {
        if (-not (Has-Prop $mc.mcpServers 'agent-devcontainers-orchestrator-mcp')) {
            Record-Fail 'claude .mcp.json missing default key'
        } else {
            $entry = $mc.mcpServers.PSObject.Properties['agent-devcontainers-orchestrator-mcp'].Value
            [void](Assert-ArrayEqual $entry.args @('exec', '-i', 'devcontainer-orchestrator', 'agent-devcontainers-orchestrator-mcp') 'claude .mcp.json args')
        }
    }

    # Idempotent rerun
    $r = Invoke-Installer $envDir @('--client', 'claude-code', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'claude-code plugin rerun')

    # Dry-run
    $envDry = New-EnvDir 'plugin_claude_dry'
    $r = Invoke-Installer $envDry @('--client', 'claude-code', '--transport', 'docker', '--dry-run')
    [void](Assert-ExitCode $r 0 'claude-code dry-run')
    if (Test-Path -LiteralPath ([System.IO.Path]::Combine($envDry, 'home', '.claude'))) {
        Record-Fail 'claude-code dry-run wrote files'
    }

    # Uninstall
    $r = Invoke-Installer $envDir @('--client', 'claude-code', '--uninstall')
    [void](Assert-ExitCode $r 0 'claude-code plugin uninstall')
    if (Test-Path -LiteralPath $pdir) { Record-Fail 'claude plugin dir not removed' }
    if (-not (Test-Path -LiteralPath $otherKeep)) { Record-Fail 'sibling claude plugin removed' }
    [void](Assert-BytesIdentical $globalCfg $globalOrig '~/.claude.json untouched on uninstall')

    Record-Pass
}

# ---------------------------------------------------------------------------
# 2. Config Mode: JSON & TOML
# ---------------------------------------------------------------------------
function Test-ConfigJsonLifecycle {
    $envDir = New-EnvDir 'cfg_json'
    $homeDir = [System.IO.Path]::Combine($envDir, 'home')
    $appdataDir = [System.IO.Path]::Combine($envDir, 'appdata')
    $cursorCfg = [System.IO.Path]::Combine($homeDir, '.cursor', 'mcp.json')

    # Missing file + missing parent dir
    $r = Invoke-Installer $envDir @('--client', 'cursor', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'cursor missing file')
    [void](Assert-NoBomAndLf $cursorCfg 'cursor mcp.json')

    # 0-byte file
    $cursorParent = Split-Path -Parent $cursorCfg
    if (-not (Test-Path -LiteralPath $cursorParent)) { [void][System.IO.Directory]::CreateDirectory($cursorParent) }
    [System.IO.File]::WriteAllBytes($cursorCfg, [byte[]]@())
    $r = Invoke-Installer $envDir @('--client', 'cursor', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'cursor 0-byte')
    [void](Assert-NoBomAndLf $cursorCfg 'cursor 0-byte output')
    if (-not (Test-Path -LiteralPath "$cursorCfg.bak")) { Record-Fail '0-byte existing file did not create .bak' }

    # Whitespace-only file
    Write-Utf8NoBom $cursorCfg "   `n`t  `n"
    $r = Invoke-Installer $envDir @('--client', 'cursor', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'cursor whitespace-only')

    # Merge preserving other servers, top-level fields, and agent-mcp without flag
    $mergeSrc = @"
{
  "theme": "dark",
  "featureFlags": {"beta": true},
  "mcpServers": {
    "other": {"command": "npx", "args": ["-y", "other"]},
    "agent-mcp": {"command": "docker", "args": ["exec", "-i", "old", "agent-mcp"]},
    "agent-mcp-v2": {"command": "docker", "args": ["exec", "-i", "v2", "agent-mcp-v2"]}
  }
}
"@
    $mergeSrc = $mergeSrc -replace "`r`n", "`n"
    Write-Utf8NoBom $cursorCfg $mergeSrc
    $origSnap = [System.IO.Path]::Combine($envDir, 'cursor_before.json')
    [System.IO.File]::Copy($cursorCfg, $origSnap, $true)

    $r = Invoke-Installer $envDir @('--client', 'cursor', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'cursor merge')
    [void](Assert-BytesIdentical "$cursorCfg.bak" $origSnap 'cursor .bak matches original')

    $obj = Parse-JsonOrNull (Read-TextOrEmpty $cursorCfg) 'cursor merge'
    if ($null -ne $obj) {
        if ($obj.theme -ne 'dark' -or $obj.featureFlags.beta -ne $true -or
            -not (Has-Prop $obj.mcpServers 'other') -or
            -not (Has-Prop $obj.mcpServers 'agent-mcp') -or
            -not (Has-Prop $obj.mcpServers 'agent-mcp-v2') -or
            -not (Has-Prop $obj.mcpServers 'agent-devcontainers-orchestrator-mcp')) {
            Record-Fail 'cursor merge preservation failed'
        }
    }

    # Idempotent rerun
    $r = Invoke-Installer $envDir @('--client', 'cursor', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'cursor idempotent rerun')

    # --remove-legacy-name
    $r = Invoke-Installer $envDir @('--client', 'cursor', '--transport', 'docker', '--remove-legacy-name')
    [void](Assert-ExitCode $r 0 'cursor --remove-legacy-name')
    $obj2 = Parse-JsonOrNull (Read-TextOrEmpty $cursorCfg) 'cursor --remove-legacy-name'
    if ($null -ne $obj2) {
        if ((Has-Prop $obj2.mcpServers 'agent-mcp') -or -not (Has-Prop $obj2.mcpServers 'agent-mcp-v2') -or -not (Has-Prop $obj2.mcpServers 'other')) {
            Record-Fail 'cursor --remove-legacy-name failed'
        }
    }

    # --uninstall
    $r = Invoke-Installer $envDir @('--client', 'cursor', '--uninstall')
    [void](Assert-ExitCode $r 0 'cursor uninstall')
    $obj3 = Parse-JsonOrNull (Read-TextOrEmpty $cursorCfg) 'cursor uninstall'
    if ($null -ne $obj3) {
        if ((Has-Prop $obj3.mcpServers 'agent-devcontainers-orchestrator-mcp') -or -not (Has-Prop $obj3.mcpServers 'other') -or $obj3.theme -ne 'dark') {
            Record-Fail 'cursor uninstall preservation failed'
        }
    }

    # Uninstall idempotent when key absent
    if (Test-Path -LiteralPath "$cursorCfg.bak") { Remove-Item -LiteralPath "$cursorCfg.bak" -Force }
    $r = Invoke-Installer $envDir @('--client', 'cursor', '--uninstall')
    [void](Assert-ExitCode $r 0 'cursor uninstall idempotent')
    if (Test-Path -LiteralPath "$cursorCfg.bak") {
        Record-Fail 'uninstall when key absent should not create .bak'
    }

    # All remaining JSON clients
    $r = Invoke-Installer $envDir @('--client', 'antigravity', '--mode', 'config', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'antigravity config')
    [void](Assert-NoBomAndLf ([System.IO.Path]::Combine($homeDir, '.gemini', 'config', 'mcp_config.json')) 'antigravity config')

    $r = Invoke-Installer $envDir @('--client', 'claude-code', '--mode', 'config', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'claude-code config')
    [void](Assert-NoBomAndLf ([System.IO.Path]::Combine($homeDir, '.claude.json')) 'claude-code config')

    $r = Invoke-Installer $envDir @('--client', 'windsurf', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'windsurf config')
    [void](Assert-NoBomAndLf ([System.IO.Path]::Combine($homeDir, '.codeium', 'windsurf', 'mcp_config.json')) 'windsurf config')

    $r = Invoke-Installer $envDir @('--client', 'gemini-cli', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'gemini-cli config')
    [void](Assert-NoBomAndLf ([System.IO.Path]::Combine($homeDir, '.gemini', 'settings.json')) 'gemini-cli config')

    $r = Invoke-Installer $envDir @('--client', 'claude-desktop', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'claude-desktop config')
    [void](Assert-NoBomAndLf ([System.IO.Path]::Combine($appdataDir, 'Claude', 'claude_desktop_config.json')) 'claude-desktop config')

    $r = Invoke-Installer $envDir @('--client', 'vscode', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'vscode config')
    $vsCfg = [System.IO.Path]::Combine($appdataDir, 'Code', 'User', 'mcp.json')
    [void](Assert-NoBomAndLf $vsCfg 'vscode config')
    $vsObj = Parse-JsonOrNull (Read-TextOrEmpty $vsCfg) 'vscode config'
    if ($null -ne $vsObj) {
        $vsEntry = $vsObj.servers.PSObject.Properties['agent-devcontainers-orchestrator-mcp'].Value
        if ($vsEntry.type -ne 'stdio' -or $vsEntry.command -ne 'docker') {
            Record-Fail 'vscode servers schema mismatch'
        }
    }

    Record-Pass
}

function Test-ConfigJsonCorrupt {
    $envDir = New-EnvDir 'cfg_json_corrupt'
    $target = [System.IO.Path]::Combine($envDir, 'corrupt.json')
    $badPayloads = @('{bad json', '[]', 'null', '"string"', '123', '{"mcpServers": []}')

    for ($i = 0; $i -lt $badPayloads.Count; $i++) {
        Write-Utf8NoBom $target $badPayloads[$i]
        $snap = [System.IO.Path]::Combine($envDir, "orig_$i.json")
        [System.IO.File]::Copy($target, $snap, $true)
        if (Test-Path -LiteralPath "$target.bak") { Remove-Item -LiteralPath "$target.bak" -Force }

        $r = Invoke-Installer $envDir @('--target', $target, '--transport', 'docker')
        [void](Assert-NonZero $r "corrupt JSON #$i")
        [void](Assert-Contains $r.Stderr $target "corrupt JSON #$i stderr has path")
        if (Test-Path -LiteralPath "$target.bak") { Record-Fail "corrupt JSON #$i created .bak" }
        [void](Assert-BytesIdentical $target $snap "corrupt JSON #$i untouched")

        $rDry = Invoke-Installer $envDir @('--target', $target, '--transport', 'docker', '--dry-run')
        [void](Assert-NonZero $rDry "corrupt JSON #$i --dry-run")
        [void](Assert-Contains $rDry.Stderr $target "corrupt JSON #$i --dry-run stderr has path")
        if (Test-Path -LiteralPath "$target.bak") { Record-Fail "corrupt JSON #$i --dry-run created .bak" }
        [void](Assert-BytesIdentical $target $snap "corrupt JSON #$i --dry-run untouched")

        $rUn = Invoke-Installer $envDir @('--target', $target, '--uninstall')
        [void](Assert-NonZero $rUn "corrupt JSON #$i --uninstall")
        [void](Assert-BytesIdentical $target $snap "corrupt JSON #$i --uninstall untouched")
    }

    Write-Utf8NoBom $target '{"servers": "invalid"}'
    $snapSrv = [System.IO.Path]::Combine($envDir, 'orig_srv.json')
    [System.IO.File]::Copy($target, $snapSrv, $true)
    $r = Invoke-Installer $envDir @('--target', $target, '--format', 'servers', '--transport', 'docker')
    [void](Assert-NonZero $r 'non-object servers')
    [void](Assert-Contains $r.Stderr $target 'non-object servers stderr has path')
    [void](Assert-BytesIdentical $target $snapSrv 'non-object servers untouched')

    Record-Pass
}

function Test-ConfigTomlLifecycle {
    $envDir = New-EnvDir 'cfg_toml'
    $codexCfg = [System.IO.Path]::Combine($envDir, 'home', '.codex', 'config.toml')

    # Missing file + missing parent dir
    $r = Invoke-Installer $envDir @('--client', 'codex', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'codex missing file')
    [void](Assert-NoBomAndLf $codexCfg 'codex config.toml')
    [void](Assert-Contains (Read-TextOrEmpty $codexCfg) '[mcp_servers.agent-devcontainers-orchestrator-mcp]' 'codex table header')

    # 0-byte & whitespace-only
    $codexParent = Split-Path -Parent $codexCfg
    if (-not (Test-Path -LiteralPath $codexParent)) { [void][System.IO.Directory]::CreateDirectory($codexParent) }
    [System.IO.File]::WriteAllBytes($codexCfg, [byte[]]@())
    $r = Invoke-Installer $envDir @('--client', 'codex', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'codex 0-byte')
    if (-not (Test-Path -LiteralPath "$codexCfg.bak")) { Record-Fail 'codex 0-byte did not create .bak' }

    Write-Utf8NoBom $codexCfg "   `n`t`n"
    $r = Invoke-Installer $envDir @('--client', 'codex', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'codex whitespace-only')

    # Complex TOML merge: comments, top-level fields, multiline string/array traps,
    # quoted/bare normalization, subtables, and prefix-collision safety (agent-mcp-v2)
    $tomlSeed = @"
# User header comment
model = "o3"

[notes]
banner = """
[mcp_servers.agent-devcontainers-orchestrator-mcp]
not a section header
"""
tags = [
  "[mcp_servers.agent-mcp]",
  "ok"
]

[mcp_servers.other]
command = "npx"
args = ["-y", "other"]

[mcp_servers.other.env]
FOO = "bar"

[mcp_servers."agent-devcontainers-orchestrator-mcp"]
command = "stale"
args = ["old"]

[mcp_servers."agent-devcontainers-orchestrator-mcp".env]
OLD_VAR = "1"

[mcp_servers.agent-mcp]
command = "old"

[mcp_servers.'agent-mcp'.env]
LEGACY = "1"

[mcp_servers.agent-mcp-v2]
command = "keep-v2"

[features]
shell = true
"@
    $tomlSeed = $tomlSeed -replace "`r`n", "`n"
    Write-Utf8NoBom $codexCfg $tomlSeed
    $origSnap = [System.IO.Path]::Combine($envDir, 'codex_before.toml')
    [System.IO.File]::Copy($codexCfg, $origSnap, $true)

    $r = Invoke-Installer $envDir @('--client', 'codex', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'codex merge without --remove-legacy-name')
    [void](Assert-NoBomAndLf $codexCfg 'codex merged toml')
    [void](Assert-BytesIdentical "$codexCfg.bak" $origSnap 'codex .bak matches original')

    $body = Read-TextOrEmpty $codexCfg
    [void](Assert-Contains $body '# User header comment' 'codex preserves comment')
    [void](Assert-Contains $body 'model = "o3"' 'codex preserves top-level key')
    [void](Assert-Contains $body '[mcp_servers.other]' 'codex preserves other')
    [void](Assert-Contains $body '[mcp_servers.other.env]' 'codex preserves other subtable')
    [void](Assert-Contains $body '[mcp_servers.agent-mcp-v2]' 'codex preserves agent-mcp-v2')
    [void](Assert-Contains $body '[features]' 'codex preserves features')
    [void](Assert-Contains $body 'not a section header' 'codex preserves multiline string')
    [void](Assert-Contains $body 'LEGACY = "1"' 'codex keeps legacy agent-mcp without flag')
    [void](Assert-NotContains $body 'command = "stale"' 'codex replaced stale quoted table')
    [void](Assert-NotContains $body 'OLD_VAR = "1"' 'codex replaced stale subtable')

    # --remove-legacy-name
    $r = Invoke-Installer $envDir @('--client', 'codex', '--transport', 'docker', '--remove-legacy-name')
    [void](Assert-ExitCode $r 0 'codex --remove-legacy-name')
    $body2 = Read-TextOrEmpty $codexCfg
    [void](Assert-NotContains $body2 'LEGACY = "1"' 'codex removed legacy subtable')
    [void](Assert-NotContains $body2 'command = "old"' 'codex removed legacy table')
    [void](Assert-Contains $body2 '[mcp_servers.agent-mcp-v2]' 'codex preserved agent-mcp-v2')

    # Idempotent rerun
    $r = Invoke-Installer $envDir @('--client', 'codex', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'codex rerun')

    # Uninstall
    $r = Invoke-Installer $envDir @('--client', 'codex', '--uninstall')
    [void](Assert-ExitCode $r 0 'codex uninstall')
    $body3 = Read-TextOrEmpty $codexCfg
    [void](Assert-Contains $body3 '[mcp_servers.other]' 'codex uninstall kept other')
    [void](Assert-Contains $body3 '[mcp_servers.agent-mcp-v2]' 'codex uninstall kept agent-mcp-v2')
    [void](Assert-Contains $body3 'not a section header' 'codex uninstall kept multiline literal')
    [void](Assert-NotContains $body3 'args = ["exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]' 'codex uninstall left server args behind')
    $hdrMatches = [regex]::Matches($body3, '(?m)^\[mcp_servers\.agent-devcontainers-orchestrator-mcp\]$')
    if ($hdrMatches.Count -ne 1) {
        Record-Fail "codex uninstall expected only 1 literal [mcp_servers.agent-devcontainers-orchestrator-mcp] inside banner, got $($hdrMatches.Count)"
    }

    # Inline / dotted legacy key under [mcp_servers] without prefix collision
    $inlineToml = "[mcp_servers]`n`"agent-mcp`" = { command = `"old-inline`" }`nagent-mcp-v2 = { command = `"keep-inline-v2`" }`n"
    Write-Utf8NoBom $codexCfg $inlineToml
    $r = Invoke-Installer $envDir @('--client', 'codex', '--transport', 'docker', '--remove-legacy-name')
    [void](Assert-ExitCode $r 0 'codex --remove-legacy-name inline key')
    $bodyInline = Read-TextOrEmpty $codexCfg
    [void](Assert-NotContains $bodyInline 'old-inline' 'codex removed inline agent-mcp')
    [void](Assert-Contains $bodyInline 'keep-inline-v2' 'codex preserved inline agent-mcp-v2')

    # Corrupt TOML cases
    $badTomls = @(
        "[mcp_servers.broken`ncommand = `"x`"`n",
        "= `"missing_key`"`n",
        "key = `"unterminated`n"
    )
    for ($i = 0; $i -lt $badTomls.Count; $i++) {
        Write-Utf8NoBom $codexCfg $badTomls[$i]
        $badSnap = [System.IO.Path]::Combine($envDir, "corrupt_toml_$i.toml")
        [System.IO.File]::Copy($codexCfg, $badSnap, $true)
        if (Test-Path -LiteralPath "$codexCfg.bak") { Remove-Item -LiteralPath "$codexCfg.bak" -Force }

        $r = Invoke-Installer $envDir @('--client', 'codex', '--transport', 'docker')
        [void](Assert-NonZero $r "corrupt TOML #$i")
        [void](Assert-Contains $r.Stderr $codexCfg "corrupt TOML #$i stderr has path")
        if (Test-Path -LiteralPath "$codexCfg.bak") { Record-Fail "corrupt TOML #$i created .bak" }
        [void](Assert-BytesIdentical $codexCfg $badSnap "corrupt TOML #$i untouched")

        $rDry = Invoke-Installer $envDir @('--client', 'codex', '--transport', 'docker', '--dry-run')
        [void](Assert-NonZero $rDry "corrupt TOML #$i --dry-run")
        [void](Assert-BytesIdentical $codexCfg $badSnap "corrupt TOML #$i --dry-run untouched")
    }

    # Gate 2 F4: non-table mcp_servers must fail non-zero under --uninstall without .bak or edits
    $badTypeToml = [System.IO.Path]::Combine($envDir, 'bad_type.toml')
    $badTypeSnap = [System.IO.Path]::Combine($envDir, 'bad_type_orig.toml')
    Write-Utf8NoBom $badTypeToml "mcp_servers = `"bad`"`n"
    [System.IO.File]::Copy($badTypeToml, $badTypeSnap, $true)
    if (Test-Path -LiteralPath "$badTypeToml.bak") { Remove-Item -LiteralPath "$badTypeToml.bak" -Force }
    $rF4 = Invoke-Installer $envDir @('--target', $badTypeToml, '--format', 'toml', '--uninstall')
    [void](Assert-NonZero $rF4 'non-table mcp_servers --target --uninstall')
    [void](Assert-Contains $rF4.Stderr $badTypeToml 'non-table mcp_servers stderr has path')
    if (Test-Path -LiteralPath "$badTypeToml.bak") { Record-Fail 'non-table mcp_servers --uninstall created .bak' }
    [void](Assert-BytesIdentical $badTypeToml $badTypeSnap 'non-table mcp_servers --uninstall untouched')

    Write-Utf8NoBom $codexCfg "mcp_servers = `"bad`"`n"
    $codexBadSnap = [System.IO.Path]::Combine($envDir, 'codex_bad_type_orig.toml')
    [System.IO.File]::Copy($codexCfg, $codexBadSnap, $true)
    if (Test-Path -LiteralPath "$codexCfg.bak") { Remove-Item -LiteralPath "$codexCfg.bak" -Force }
    $rF4Codex = Invoke-Installer $envDir @('--client', 'codex', '--uninstall')
    [void](Assert-NonZero $rF4Codex 'non-table mcp_servers --client codex --uninstall')
    [void](Assert-Contains $rF4Codex.Stderr $codexCfg 'non-table mcp_servers codex stderr has path')
    if (Test-Path -LiteralPath "$codexCfg.bak") { Record-Fail 'non-table mcp_servers codex created .bak' }
    [void](Assert-BytesIdentical $codexCfg $codexBadSnap 'non-table mcp_servers codex untouched')

    Record-Pass
}

# ---------------------------------------------------------------------------
# 3. Universal Flags, Topologies, Auto-Detect, Validation
# ---------------------------------------------------------------------------
function Test-UniversalAndTopologies {
    $envDir = New-EnvDir 'universal'

    # Windows default auto-detect: wsl.exe when available on PATH, docker when absent
    if (Get-Command wsl.exe -ErrorAction SilentlyContinue) {
        $r = Invoke-Installer $envDir @('--print')
        [void](Assert-ExitCode $r 0 'windows default auto-detect with wsl.exe')
        $p = $r.Stdout | ConvertFrom-Json
        $e = $p.mcpServers.PSObject.Properties['agent-devcontainers-orchestrator-mcp'].Value
        if ($e.command -ne 'wsl.exe') { Record-Fail "expected wsl.exe on Windows with wsl.exe in PATH, got $($e.command)" }
        [void](Assert-ArrayEqual $e.args @('-e', 'docker', 'exec', '-i', 'devcontainer-orchestrator', 'agent-devcontainers-orchestrator-mcp') 'windows default wsl args')
    }

    # Shadow PATH without wsl.exe -> auto-detect falls back to docker
    $noWslBin = [System.IO.Path]::Combine($envDir, 'no_wsl_bin')
    [void][System.IO.Directory]::CreateDirectory($noWslBin)
    $r = Invoke-Installer $envDir @('--print') $noWslBin
    [void](Assert-ExitCode $r 0 'windows auto-detect without wsl.exe')
    $pNoWsl = $r.Stdout | ConvertFrom-Json
    if ($pNoWsl.mcpServers.PSObject.Properties['agent-devcontainers-orchestrator-mcp'].Value.command -ne 'docker') {
        Record-Fail 'expected docker fallback when wsl.exe absent'
    }

    # --print + --format matrix
    $r = Invoke-Installer $envDir @('--print', '--client', 'vscode', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 '--print --client vscode')
    $vs = $r.Stdout | ConvertFrom-Json
    if ($vs.servers.PSObject.Properties['agent-devcontainers-orchestrator-mcp'].Value.type -ne 'stdio') {
        Record-Fail '--print --client vscode schema mismatch'
    }

    $r = Invoke-Installer $envDir @('--print', '--client', 'codex', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 '--print --client codex')
    [void](Assert-Contains $r.Stdout '[mcp_servers.agent-devcontainers-orchestrator-mcp]' '--print --client codex')

    $r = Invoke-Installer $envDir @('--print', '--client', 'antigravity', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 '--print --client antigravity plugin')
    $agP = $r.Stdout | ConvertFrom-Json
    if (-not (Has-Prop $agP 'plugin.json') -or -not (Has-Prop $agP 'mcp_config.json') -or -not (Has-Prop $agP.'mcp_config.json'.mcpServers 'mcp')) {
        Record-Fail '--print --client antigravity plugin schema mismatch'
    }

    $r = Invoke-Installer $envDir @('--print', '--client', 'antigravity', '--mode', 'config', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 '--print --client antigravity --mode config')
    $agC = $r.Stdout | ConvertFrom-Json
    if (-not (Has-Prop $agC.mcpServers 'agent-devcontainers-orchestrator-mcp')) {
        Record-Fail '--print --client antigravity --mode config schema mismatch'
    }

    $r = Invoke-Installer $envDir @('--print', '--client', 'claude-code', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 '--print --client claude-code plugin')
    $ccP = $r.Stdout | ConvertFrom-Json
    if (-not (Has-Prop $ccP '.claude-plugin/plugin.json') -or -not (Has-Prop $ccP '.mcp.json')) {
        Record-Fail '--print --client claude-code plugin schema mismatch'
    }

    $r = Invoke-Installer $envDir @('--print', '--format', 'servers', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 '--print --format servers')
    $srvObj = $r.Stdout | ConvertFrom-Json
    if ($srvObj.servers.PSObject.Properties['agent-devcontainers-orchestrator-mcp'].Value.type -ne 'stdio') {
        Record-Fail '--print --format servers mismatch'
    }

    $r = Invoke-Installer $envDir @('--print', '--format', 'toml', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 '--print --format toml')
    [void](Assert-Contains $r.Stdout '[mcp_servers.agent-devcontainers-orchestrator-mcp]' '--print --format toml')

    # Gate 2 F1: --print --mode plugin (without --client) prints Antigravity plugin bundle
    $r = Invoke-Installer $envDir @('--print', '--transport', 'docker', '--mode', 'plugin')
    [void](Assert-ExitCode $r 0 '--print --mode plugin without --client')
    $f1Obj = Parse-JsonOrNull $r.Stdout 'F1 --print --mode plugin'
    if ($null -ne $f1Obj) {
        if (-not (Has-Prop $f1Obj 'plugin.json') -or -not (Has-Prop $f1Obj 'mcp_config.json') -or -not (Has-Prop $f1Obj.'mcp_config.json'.mcpServers 'mcp')) {
            Record-Fail 'F1: --print --mode plugin without --client schema mismatch'
        }
    }

    # Gate 2 F2: --print --client antigravity --mode plugin --format json emits key "mcp"
    $r = Invoke-Installer $envDir @('--print', '--transport', 'docker', '--client', 'antigravity', '--mode', 'plugin', '--format', 'json')
    [void](Assert-ExitCode $r 0 '--print --client antigravity --mode plugin --format json')
    $f2Obj = Parse-JsonOrNull $r.Stdout 'F2 antigravity plugin --format json'
    if ($null -ne $f2Obj) {
        if (-not (Has-Prop $f2Obj.mcpServers 'mcp') -or (Has-Prop $f2Obj.mcpServers 'agent-devcontainers-orchestrator-mcp')) {
            Record-Fail 'F2: antigravity plugin --format json must emit mcp key'
        }
    }

    # Topology flags
    $r = Invoke-Installer $envDir @('--print', '--wsl-distro', 'Ubuntu-24.04')
    [void](Assert-ExitCode $r 0 '--wsl-distro')
    $w = ($r.Stdout | ConvertFrom-Json).mcpServers.PSObject.Properties['agent-devcontainers-orchestrator-mcp'].Value
    if ($w.command -ne 'wsl.exe') { Record-Fail '--wsl-distro command mismatch' }
    [void](Assert-ArrayEqual $w.args @('-d', 'Ubuntu-24.04', '-e', 'docker', 'exec', '-i', 'devcontainer-orchestrator', 'agent-devcontainers-orchestrator-mcp') '--wsl-distro args')

    $r = Invoke-Installer $envDir @('--print', '--ssh', 'ops@vps.example.com')
    [void](Assert-ExitCode $r 0 '--ssh')
    $s1 = ($r.Stdout | ConvertFrom-Json).mcpServers.PSObject.Properties['agent-devcontainers-orchestrator-mcp'].Value
    if ($s1.command -ne 'ssh') { Record-Fail '--ssh command mismatch' }
    [void](Assert-ArrayEqual $s1.args @('-T', 'ops@vps.example.com', 'docker', 'exec', '-i', 'devcontainer-orchestrator', 'agent-devcontainers-orchestrator-mcp') '--ssh args')

    $r = Invoke-Installer $envDir @('--print', '--ssh', 'ops@vps.example.com', '--ssh-port', '2222', '--container', 'my-orch', '--ro', '--holder-prefix', 'team/a')
    [void](Assert-ExitCode $r 0 '--ssh + port + ro + holder-prefix')
    $s2 = ($r.Stdout | ConvertFrom-Json).mcpServers.PSObject.Properties['agent-devcontainers-orchestrator-mcp'].Value
    [void](Assert-ArrayEqual $s2.args @('-T', '-p', '2222', 'ops@vps.example.com', 'docker', 'exec', '-i', 'my-orch', 'agent-devcontainers-orchestrator-mcp', '--ro', '--holder-prefix', 'team/a') '--ssh port ro holder-prefix args')

    $r = Invoke-Installer $envDir @('--print', '--transport', 'docker', '--rw')
    [void](Assert-ExitCode $r 0 '--rw')
    $rw = ($r.Stdout | ConvertFrom-Json).mcpServers.PSObject.Properties['agent-devcontainers-orchestrator-mcp'].Value
    [void](Assert-ArrayEqual $rw.args @('exec', '-i', 'devcontainer-orchestrator', 'agent-devcontainers-orchestrator-mcp', '--rw') '--rw args')

    # --target with servers and toml
    $tJson = [System.IO.Path]::Combine($envDir, 'custom', 'mcp.json')
    $r = Invoke-Installer $envDir @('--target', $tJson, '--format', 'servers', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 '--target --format servers')
    [void](Assert-NoBomAndLf $tJson '--target servers')

    $tToml = [System.IO.Path]::Combine($envDir, 'custom', 'config.toml')
    $r = Invoke-Installer $envDir @('--target', $tToml, '--format', 'toml', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 '--target --format toml')
    [void](Assert-NoBomAndLf $tToml '--target toml')
    [void](Assert-Contains (Read-TextOrEmpty $tToml) '[mcp_servers.agent-devcontainers-orchestrator-mcp]' '--target toml content')

    # Auto-detect + --yes + non-TTY failure without --yes
    $envAuto = New-EnvDir 'auto_detect'
    $r = Invoke-Installer $envAuto @('--transport', 'docker', '--yes')
    [void](Assert-NonZero $r 'auto-detect with no clients')
    $r = Invoke-Installer $envAuto @('--uninstall')
    [void](Assert-ExitCode $r 0 'auto-detect --uninstall with no clients')

    [void][System.IO.Directory]::CreateDirectory([System.IO.Path]::Combine($envAuto, 'home', '.gemini', 'config'))
    [void][System.IO.Directory]::CreateDirectory([System.IO.Path]::Combine($envAuto, 'home', '.cursor'))

    $r = Invoke-Installer $envAuto @('--transport', 'docker')
    [void](Assert-NonZero $r 'auto-detect non-TTY without --yes must fail')
    if (Test-Path -LiteralPath ([System.IO.Path]::Combine($envAuto, 'home', '.cursor', 'mcp.json'))) {
        Record-Fail 'non-TTY abort wrote files'
    }

    $r = Invoke-Installer $envAuto @('--transport', 'docker', '--dry-run')
    [void](Assert-ExitCode $r 0 'auto-detect --dry-run without --yes')
    if (Test-Path -LiteralPath ([System.IO.Path]::Combine($envAuto, 'home', '.cursor', 'mcp.json'))) {
        Record-Fail 'auto-detect --dry-run wrote files'
    }

    $r = Invoke-Installer $envAuto @('--transport', 'docker', '--yes')
    [void](Assert-ExitCode $r 0 'auto-detect --yes')
    if (-not (Test-Path -LiteralPath ([System.IO.Path]::Combine($envAuto, 'home', '.gemini', 'config', 'plugins', 'agent-devcontainers-orchestrator', 'plugin.json')))) {
        Record-Fail 'auto-detect did not install antigravity plugin'
    }
    if (-not (Test-Path -LiteralPath ([System.IO.Path]::Combine($envAuto, 'home', '.cursor', 'mcp.json')))) {
        Record-Fail 'auto-detect did not install cursor config'
    }
    if (Test-Path -LiteralPath ([System.IO.Path]::Combine($envAuto, 'home', '.gemini', 'settings.json'))) {
        Record-Fail 'gemini-cli false positive from .gemini/config'
    }

    # Duplicate --client deduplication preserves original .bak
    $envDup = New-EnvDir 'dup_client'
    $dupCfg = [System.IO.Path]::Combine($envDup, 'home', '.cursor', 'mcp.json')
    $dupOrig = [System.IO.Path]::Combine($envDup, 'orig.json')
    Write-Utf8NoBom $dupCfg "{`"mcpServers`":{`"sentinel`":{`"command`":`"keep`"}}}`n"
    [System.IO.File]::Copy($dupCfg, $dupOrig, $true)
    $r = Invoke-Installer $envDup @('--client', 'cursor', '--client', 'cursor', '--transport', 'docker')
    [void](Assert-ExitCode $r 0 'duplicate --client cursor')
    [void](Assert-BytesIdentical "$dupCfg.bak" $dupOrig 'duplicate --client must not overwrite .bak')

    # --help
    $r = Invoke-Installer $envDir @('--help')
    [void](Assert-ExitCode $r 0 '--help')

    # Validation errors
    $invalidCases = @(
        @('--transport', 'ssh'),
        @('--ssh', '-oProxyCommand=calc'),
        @('--ro', '--rw'),
        @('--print', '--target', ([System.IO.Path]::Combine($envDir, 'x.json'))),
        @('--print', '--uninstall'),
        @('--format', 'servers', '--client', 'cursor'),
        @('--wsl-distro', 'Ubuntu', '--transport', 'docker'),
        @('--ssh', 'ops@host', '--transport', 'wsl'),
        @('--ssh-port', '2222'),
        @('--ssh', 'ops@host', '--ssh-port', '0'),
        @('--ssh', 'ops@host', '--ssh-port', '70000'),
        @('--mode', 'plugin', '--client', 'cursor'),
        @('--target', ([System.IO.Path]::Combine($envDir, 'x.json')), '--mode', 'plugin'),
        @('--target', ([System.IO.Path]::Combine($envDir, 'x.json')), '--client', 'cursor'),
        @('--print', '--mode', 'config', '--format', 'plugin'),
        @('--client', 'unknown-ide'),
        @('--container', ''),
        @('--server-name', '')
    )
    foreach ($caseArgs in $invalidCases) {
        $r = Invoke-Installer $envDir $caseArgs
        [void](Assert-NonZero $r ("invalid CLI: " + ($caseArgs -join ' ')))
    }

    Record-Pass
}

try {
    Test-PluginAntigravity
    Test-PluginClaudeCode
    Test-ConfigJsonLifecycle
    Test-ConfigJsonCorrupt
    Test-ConfigTomlLifecycle
    Test-UniversalAndTopologies
} finally {
    if (Test-Path -LiteralPath $script:TestRoot) {
        Remove-Item -LiteralPath $script:TestRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Write-Output "install_mcp_ps1_test.ps1: $($script:PassCount) test groups passed, $($script:FailCount) failures"
if ($script:FailCount -ne 0) {
    exit 1
}
