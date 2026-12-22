#Requires -Version 5.1
[CmdletBinding()]
param(
    [switch]$Detect,
    [switch]$Yes,
    [switch]$DryRun,
    [switch]$Json,
    [switch]$Help,
    [ValidateSet('', 'both', 'client', 'core')]
    [string]$Role = '',
    [ValidateSet('', 'docker', 'wsl', 'ssh')]
    [string]$Transport = '',
    [string]$Container = 'devcontainer-orchestrator',
    [string]$Socket = '',
    [string]$WslDistro = '',
    [string]$SshTarget = '',
    [string]$CoreDir = '',
    [string]$BinDir = '',
    [string]$Config = '',
    [string]$WorkspaceRoot = '',
    [string]$Version = 'latest',
    [string]$Repo = 'hanzhad/agent-devcontainers-orchestrator',
    [string]$DownloadBaseUrl = '',
    [string[]]$Client = @(),
    [switch]$NoStart
)

$ErrorActionPreference = 'Stop'
$script:Utf8NoBom = New-Object System.Text.UTF8Encoding($false)
$script:ServerName = 'agent-devcontainers-orchestrator'
$script:ValidClients = @('claude-code', 'cursor', 'windsurf', 'antigravity', 'codex', 'opencode', 'gemini-cli', 'vscode')

function Show-Help {
    @"
Unified Windows installer for agent-devcontainers-orchestrator (ado).
Usage: deploy\install.ps1 [options]
  -Detect                  Detect host environment and exit without changes
  -Yes                     Accept defaults without interactive prompts
  -DryRun                  Print planned actions without writing files
  -Json                    Output machine-readable JSON
  -Help                    Show this help text
  -Role <both|client|core> Install role (default: auto-detected)
  -Transport <docker|wsl|ssh> Client transport (default: auto-detected)
  -Container <name>        Docker container name (default: devcontainer-orchestrator)
  -Socket <path>           Daemon socket path
  -WslDistro <name>        WSL distribution name for wsl transport
  -SshTarget <target>      SSH host target for ssh transport
  -CoreDir <dir>           Directory for docker-compose.yml
  -BinDir <dir>            Directory for ado.exe
  -Config <path>           Path for client.json
  -WorkspaceRoot <dir>     Default workspace root directory
  -Version <tag>           Release version tag or 'latest'
  -Repo <owner/repo>       GitHub repository slug
  -DownloadBaseUrl <url>   Base URL (https:// or file://) for release assets
  -Client <name[,name]>    MCP clients to configure
  -NoStart                 Install core files without starting docker compose
"@ | Write-Output
}

function Join-Paths {
    param([string[]]$Parts)
    return [System.IO.Path]::Combine([string[]]$Parts)
}

function Get-UserHome {
    if (-not [string]::IsNullOrWhiteSpace($env:USERPROFILE)) { return $env:USERPROFILE }
    if (-not [string]::IsNullOrWhiteSpace($env:HOME)) { return $env:HOME }
    return [Environment]::GetFolderPath('UserProfile')
}

function Get-AppDataDir {
    if (-not [string]::IsNullOrWhiteSpace($env:APPDATA)) { return $env:APPDATA }
    return (Join-Paths @((Get-UserHome), 'AppData', 'Roaming'))
}

function Get-LocalAppDataDir {
    if (-not [string]::IsNullOrWhiteSpace($env:LOCALAPPDATA)) { return $env:LOCALAPPDATA }
    return (Join-Paths @((Get-UserHome), 'AppData', 'Local'))
}

function Get-XdgConfigDir {
    if (-not [string]::IsNullOrWhiteSpace($env:XDG_CONFIG_HOME)) { return $env:XDG_CONFIG_HOME }
    return (Join-Paths @((Get-UserHome), '.config'))
}

function Get-HostOs {
    if ($PSVersionTable.PSVersion.Major -lt 6 -or $IsWindows) { return 'windows' }
    if ($IsMacOS) { return 'darwin' }
    return 'linux'
}

function Get-HostArch {
    $raw = ''
    try { $raw = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString() } catch { $raw = $env:PROCESSOR_ARCHITECTURE }
    switch ($raw.ToLowerInvariant()) {
        'x64' { return 'amd64' }
        'amd64' { return 'amd64' }
        'arm64' { return 'arm64' }
        'x86' { return '386' }
        'arm' { return 'arm' }
        default { return 'amd64' }
    }
}

function Test-CommandExists {
    param([string]$Name)
    return ($null -ne (Get-Command -Name $Name -ErrorAction SilentlyContinue))
}

function Invoke-QuietCommand {
    param([string]$FileName, [string[]]$Arguments)
    $prev = $ErrorActionPreference
    $ErrorActionPreference = 'SilentlyContinue'
    try {
        $out = & $FileName @Arguments 2>$null
        return [PSCustomObject]@{ ExitCode = $LASTEXITCODE; Output = ($out -join "`n").Trim() }
    } catch {
        return [PSCustomObject]@{ ExitCode = 1; Output = '' }
    } finally {
        $ErrorActionPreference = $prev
    }
}

function Get-ClientSpecs {
    $h = Get-UserHome
    $a = Get-AppDataDir
    $x = Get-XdgConfigDir
    return [ordered]@{
        'claude-code' = @{ ConfigPath = (Join-Paths @($h, '.claude.json')); ProbePath = (Join-Paths @($h, '.claude')); Format = 'json'; Section = 'mcpServers' }
        'cursor'      = @{ ConfigPath = (Join-Paths @($h, '.cursor', 'mcp.json')); ProbePath = (Join-Paths @($h, '.cursor')); Format = 'json'; Section = 'mcpServers' }
        'windsurf'    = @{ ConfigPath = (Join-Paths @($h, '.codeium', 'windsurf', 'mcp_config.json')); ProbePath = (Join-Paths @($h, '.codeium', 'windsurf')); Format = 'json'; Section = 'mcpServers' }
        'antigravity' = @{ ConfigPath = (Join-Paths @($h, '.gemini', 'config', 'mcp_config.json')); ProbePath = (Join-Paths @($h, '.gemini', 'config')); Format = 'json'; Section = 'mcpServers' }
        'codex'       = @{ ConfigPath = (Join-Paths @($h, '.codex', 'config.toml')); ProbePath = (Join-Paths @($h, '.codex')); Format = 'toml'; Section = 'mcp_servers' }
        'opencode'    = @{ ConfigPath = (Join-Paths @($x, 'opencode', 'opencode.json')); ProbePath = (Join-Paths @($x, 'opencode')); Format = 'opencode'; Section = 'mcp' }
        'gemini-cli'  = @{ ConfigPath = (Join-Paths @($h, '.gemini', 'settings.json')); ProbePath = (Join-Paths @($h, '.gemini')); Format = 'json'; Section = 'mcpServers' }
        'vscode'      = @{ ConfigPath = (Join-Paths @($a, 'Code', 'User', 'mcp.json')); ProbePath = (Join-Paths @($a, 'Code', 'User')); Format = 'vscode'; Section = 'servers' }
    }
}

function Get-DetectedClients {
    $specs = Get-ClientSpecs
    $found = New-Object System.Collections.Generic.List[string]
    foreach ($name in $specs.Keys) {
        $s = $specs[$name]
        if ((Test-Path -LiteralPath $s.ProbePath) -or (Test-Path -LiteralPath $s.ConfigPath)) { $found.Add($name) }
    }
    return $found.ToArray()
}

function Invoke-Detect {
    param([string]$ResolvedBinDir, [string]$ResolvedConfig, [string]$ContainerName)
    $hasWsl = [bool]((Test-CommandExists 'wsl.exe') -or (Test-CommandExists 'wsl'))
    $hasDocker = [bool](Test-CommandExists 'docker')
    $hasCompose = $false
    $coreRunning = $false
    if ($hasDocker) {
        $cmp = Invoke-QuietCommand -FileName 'docker' -Arguments @('compose', 'version')
        if ($cmp.ExitCode -eq 0 -or (Test-CommandExists 'docker-compose')) { $hasCompose = $true }
        $insp = Invoke-QuietCommand -FileName 'docker' -Arguments @('inspect', '-f', '{{.State.Running}}', $ContainerName)
        if ($insp.ExitCode -eq 0 -and $insp.Output -eq 'true') { $coreRunning = $true }
    }
    $hasSsh = [bool](Test-CommandExists 'ssh')
    $existingAdo = ''
    $candidateAdo = Join-Paths @($ResolvedBinDir, 'ado.exe')
    if (Test-Path -LiteralPath $candidateAdo) {
        $existingAdo = $candidateAdo
    } else {
        $cmdAdo = Get-Command -Name 'ado' -ErrorAction SilentlyContinue
        if ($null -ne $cmdAdo) { $existingAdo = $cmdAdo.Source }
    }
    $existingConfig = if (Test-Path -LiteralPath $ResolvedConfig) { $ResolvedConfig } else { '' }
    $detected = @(Get-DetectedClients)
    $recRole = if ($coreRunning) { 'client' } elseif ($hasDocker -or $hasWsl) { 'both' } else { 'client' }
    $recTransport = if ($hasDocker) { 'docker' } elseif ($hasWsl) { 'wsl' } else { 'ssh' }
    return [ordered]@{
        os                    = Get-HostOs
        arch                  = Get-HostArch
        has_wsl               = $hasWsl
        has_docker            = $hasDocker
        has_docker_compose    = $hasCompose
        has_ssh               = $hasSsh
        core_running          = $coreRunning
        existing_ado          = $existingAdo
        existing_config       = $existingConfig
        detected_clients      = $detected
        recommended_role      = $recRole
        recommended_transport = $recTransport
    }
}

function Normalize-Clients {
    param([string[]]$RawClients)
    $result = New-Object System.Collections.Generic.List[string]
    foreach ($item in $RawClients) {
        if ([string]::IsNullOrWhiteSpace($item)) { continue }
        foreach ($part in ($item -split ',')) {
            $name = $part.Trim().ToLowerInvariant()
            if ([string]::IsNullOrWhiteSpace($name)) { continue }
            if ($script:ValidClients -notcontains $name) {
                throw "Unsupported client '$name'. Valid clients: $($script:ValidClients -join ', ')"
            }
            if (-not $result.Contains($name)) { $result.Add($name) }
        }
    }
    return $result.ToArray()
}

function Write-FileAtomic {
    param([string]$DestPath, [string]$Content, [string]$SourcePath)
    $parent = Split-Path -Parent $DestPath
    if (-not [string]::IsNullOrWhiteSpace($parent) -and -not (Test-Path -LiteralPath $parent)) { [void][System.IO.Directory]::CreateDirectory($parent) }
    $leaf = Split-Path -Leaf $DestPath
    $sweepDir = if ([string]::IsNullOrWhiteSpace($parent)) { '.' } else { $parent }
    Get-ChildItem -LiteralPath $sweepDir -Filter "$leaf.old.*" -ErrorAction SilentlyContinue | ForEach-Object { Remove-Item -LiteralPath $_.FullName -Force -ErrorAction SilentlyContinue }
    $tmp = $DestPath + '.tmp.' + [System.Guid]::NewGuid().ToString('N')
    try {
        if (-not [string]::IsNullOrWhiteSpace($SourcePath)) { [System.IO.File]::Copy($SourcePath, $tmp, $true) } else { [System.IO.File]::WriteAllText($tmp, $Content, $script:Utf8NoBom) }
        if (Test-Path -LiteralPath $DestPath) {
            try { [System.IO.File]::Replace($tmp, $DestPath, $null) } catch {
                $backup = $DestPath + '.old.' + [System.Guid]::NewGuid().ToString('N')
                try {
                    [System.IO.File]::Move($DestPath, $backup)
                    [System.IO.File]::Move($tmp, $DestPath)
                    Remove-Item -LiteralPath $backup -Force -ErrorAction SilentlyContinue
                } catch {
                    if ((-not (Test-Path -LiteralPath $DestPath)) -and (Test-Path -LiteralPath $backup)) { [System.IO.File]::Move($backup, $DestPath) }
                    throw
                }
            }
        } else { [System.IO.File]::Move($tmp, $DestPath) }
    } finally { if (Test-Path -LiteralPath $tmp) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue } }
}

function Invoke-DownloadFile {
    param([string]$Url, [string]$DestPath)
    $uri = New-Object System.Uri($Url)
    if ($uri.IsFile) {
        if (-not (Test-Path -LiteralPath $uri.LocalPath)) { throw "Source file not found: $($uri.LocalPath)" }
        [System.IO.File]::Copy($uri.LocalPath, $DestPath, $true)
        return
    }
    try {
        [System.Net.ServicePointManager]::SecurityProtocol = (
            [System.Net.ServicePointManager]::SecurityProtocol -bor [System.Net.SecurityProtocolType]::Tls12
        )
    } catch { }
    $wc = New-Object System.Net.WebClient
    try { $wc.DownloadFile($Url, $DestPath) } finally { $wc.Dispose() }
}

function Get-ExpectedSha256 {
    param([string]$SumsPath, [string]$FileName)
    foreach ($line in ([System.IO.File]::ReadAllLines($SumsPath, $script:Utf8NoBom))) {
        if ($line -match '^\s*([0-9a-fA-F]{64})\s+\*?(.+?)\s*$') {
            if ($Matches[2].Trim() -eq $FileName) { return $Matches[1].ToLowerInvariant() }
        }
    }
    return $null
}

function Assert-FileSha256 {
    param([string]$FilePath, [string]$ExpectedHash, [string]$Label)
    if ([string]::IsNullOrWhiteSpace($ExpectedHash)) { throw "Checksum entry missing for $Label in SHA256SUMS" }
    $actual = (Get-FileHash -LiteralPath $FilePath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actual -ne $ExpectedHash.ToLowerInvariant()) {
        throw "SHA-256 mismatch for $Label (expected $ExpectedHash, got $actual)"
    }
}

function Update-JsonMcpConfig {
    param([string]$ConfigPath, [string]$SectionKey, [string]$Format, [string]$AdoPath)
    $root = [PSCustomObject]@{}
    if (Test-Path -LiteralPath $ConfigPath) {
        $raw = [System.IO.File]::ReadAllText($ConfigPath, $script:Utf8NoBom)
        if (-not [string]::IsNullOrWhiteSpace($raw)) { $root = $raw | ConvertFrom-Json }
    }
    if (-not ($root.PSObject.Properties.Name -contains $SectionKey) -or $null -eq $root.$SectionKey) {
        Add-Member -InputObject $root -MemberType NoteProperty -Name $SectionKey -Value ([PSCustomObject]@{}) -Force
    }
    $entry = if ($Format -eq 'vscode') {
        [PSCustomObject]@{ type = 'stdio'; command = $AdoPath; args = @('mcp') }
    } elseif ($Format -eq 'opencode') {
        [PSCustomObject]@{ type = 'local'; command = @($AdoPath, 'mcp') }
    } else {
        [PSCustomObject]@{ command = $AdoPath; args = @('mcp') }
    }
    Add-Member -InputObject $root.$SectionKey -MemberType NoteProperty -Name $script:ServerName -Value $entry -Force
    Write-FileAtomic -DestPath $ConfigPath -Content (($root | ConvertTo-Json -Depth 12) + "`n")
}

function Update-CodexTomlConfig {
    param([string]$ConfigPath, [string]$AdoPath)
    $escaped = $AdoPath.Replace('\', '\\').Replace('"', '\"')
    $block = "[mcp_servers.$($script:ServerName)]`ncommand = `"$escaped`"`nargs = [`"mcp`"]`n"
    $hdrPattern = '^\s*\[mcp_servers\.' + [regex]::Escape($script:ServerName) + '(\.[^\]]+)?\]\s*(#.*)?$'
    $kept = New-Object System.Collections.Generic.List[string]
    if (Test-Path -LiteralPath $ConfigPath) {
        $skip = $false
        foreach ($line in ([System.IO.File]::ReadAllLines($ConfigPath, $script:Utf8NoBom))) {
            if ($line -match $hdrPattern) { $skip = $true; continue }
            if ($skip -and ($line -match '^\s*\[')) { $skip = $false }
            if (-not $skip) { $kept.Add($line) }
        }
    }
    $prefix = ($kept.ToArray() -join "`n").TrimEnd("`r", "`n")
    $updated = if ([string]::IsNullOrWhiteSpace($prefix)) { $block } else { "$prefix`n`n$block" }
    Write-FileAtomic -DestPath $ConfigPath -Content $updated
}

function Read-PromptValue {
    param([string]$Prompt, [string]$Default)
    $suffix = if ([string]::IsNullOrWhiteSpace($Default)) { '' } else { " [$Default]" }
    $val = Read-Host -Prompt "$Prompt$suffix"
    if ([string]::IsNullOrWhiteSpace($val)) { return $Default }
    return $val.Trim()
}

try {
    if ($Help) { Show-Help; exit 0 }

    $resolvedBinDir = if (-not [string]::IsNullOrWhiteSpace($BinDir)) { $BinDir } else { Join-Paths @((Get-LocalAppDataDir), 'ado', 'bin') }
    $resolvedConfig = if (-not [string]::IsNullOrWhiteSpace($Config)) {
        $Config
    } elseif (-not [string]::IsNullOrWhiteSpace($env:ADO_CONFIG)) {
        $env:ADO_CONFIG
    } else {
        Join-Paths @((Get-AppDataDir), 'ado', 'client.json')
    }
    $resolvedCoreDir = if (-not [string]::IsNullOrWhiteSpace($CoreDir)) { $CoreDir } else { Join-Paths @((Get-LocalAppDataDir), 'ado', 'core') }
    $resolvedBaseUrl = if (-not [string]::IsNullOrWhiteSpace($DownloadBaseUrl)) {
        $DownloadBaseUrl.TrimEnd('/')
    } elseif ($Version -eq 'latest') {
        "https://github.com/$Repo/releases/latest/download"
    } else {
        "https://github.com/$Repo/releases/download/$Version"
    }

    $detectInfo = Invoke-Detect -ResolvedBinDir $resolvedBinDir -ResolvedConfig $resolvedConfig -ContainerName $Container
    if ($Detect) {
        if ($Json) {
            ($detectInfo | ConvertTo-Json -Depth 6) | Write-Output
        } else {
            foreach ($k in $detectInfo.Keys) {
                $v = if ($detectInfo[$k] -is [System.Array]) { $detectInfo[$k] -join ', ' } else { $detectInfo[$k] }
                Write-Output "${k}: $v"
            }
        }
        exit 0
    }

    $selectedClients = @(Normalize-Clients -RawClients $Client)
    $interactive = (-not $Yes) -and (-not $DryRun) -and (-not $Json) -and (-not [Console]::IsInputRedirected)
    $effRole = if (-not [string]::IsNullOrWhiteSpace($Role)) {
        $Role
    } elseif ($interactive) {
        Read-PromptValue -Prompt 'Install role (both, client, core)' -Default $detectInfo.recommended_role
    } else {
        $detectInfo.recommended_role
    }
    $effRole = $effRole.Trim().ToLowerInvariant()
    if ($effRole -notin @('both', 'client', 'core')) {
        throw "Invalid role '$effRole'. Expected: both, client, core."
    }

    $effTransport = $Transport
    if ($effRole -in @('both', 'client')) {
        if ([string]::IsNullOrWhiteSpace($effTransport)) {
            $effTransport = if ($interactive) {
                Read-PromptValue -Prompt 'Transport (docker, wsl, ssh)' -Default $detectInfo.recommended_transport
            } else {
                $detectInfo.recommended_transport
            }
        }
        $effTransport = $effTransport.Trim().ToLowerInvariant()
        if ($effTransport -notin @('docker', 'wsl', 'ssh')) {
            throw "Invalid transport '$effTransport'. Expected: docker, wsl, ssh."
        }
        if ($effTransport -eq 'wsl' -and [string]::IsNullOrWhiteSpace($WslDistro) -and $interactive) {
            $WslDistro = Read-PromptValue -Prompt 'WSL distro' -Default 'Ubuntu'
        }
        if ($effTransport -eq 'ssh' -and [string]::IsNullOrWhiteSpace($SshTarget) -and $interactive) {
            $SshTarget = Read-PromptValue -Prompt 'SSH target (user@host)' -Default ''
        }
        if ($selectedClients.Count -eq 0 -and $interactive -and $detectInfo.detected_clients.Count -gt 0) {
            $ans = Read-PromptValue -Prompt "Configure detected MCP clients ($($detectInfo.detected_clients -join ', '))? (y/n)" -Default 'y'
            if ($ans.ToLowerInvariant().StartsWith('y')) { $selectedClients = @($detectInfo.detected_clients) }
        }
        $selectedClients = @(Normalize-Clients -RawClients $selectedClients)
    }

    $assetArch = if ($detectInfo.arch -eq 'arm64') { 'arm64' } else { 'amd64' }
    $assetName = "ado-windows-$assetArch.exe"
    $adoDest = Join-Paths @($resolvedBinDir, 'ado.exe')
    $composeDest = Join-Paths @($resolvedCoreDir, 'docker-compose.yml')
    $specs = Get-ClientSpecs

    $plannedActions = New-Object System.Collections.Generic.List[string]
    if ($effRole -in @('both', 'client')) {
        $plannedActions.Add("Download and verify $assetName -> $adoDest")
        $plannedActions.Add("Write client config -> $resolvedConfig")
        foreach ($c in $selectedClients) { $plannedActions.Add("Configure MCP client $c -> $($specs[$c].ConfigPath)") }
    }
    if ($effRole -in @('both', 'core')) {
        $plannedActions.Add("Download and verify docker-compose.yml -> $composeDest")
        if (-not $NoStart) { $plannedActions.Add("Run docker compose -f $composeDest up -d") }
    }

    if ($DryRun) {
        $plan = [ordered]@{
            dry_run           = $true
            role              = $effRole
            transport         = $effTransport
            download_base_url = $resolvedBaseUrl
            bin_path          = $adoDest
            config_path       = $resolvedConfig
            core_compose_path = $composeDest
            clients           = $selectedClients
            no_start          = [bool]$NoStart
            actions           = @($plannedActions.ToArray())
        }
        if ($Json) { ($plan | ConvertTo-Json -Depth 6) | Write-Output } else {
            Write-Output 'Dry run plan:'
            foreach ($a in $plannedActions) { Write-Output "  - $a" }
        }
        exit 0
    }

    $tmpDir = Join-Paths @([System.IO.Path]::GetTempPath(), 'ado-install-' + [System.Guid]::NewGuid().ToString('N'))
    [void][System.IO.Directory]::CreateDirectory($tmpDir)
    try {
        $sumsPath = Join-Paths @($tmpDir, 'SHA256SUMS')
        $hasSums = $false
        if ($effRole -in @('both', 'client')) {
            Invoke-DownloadFile -Url "$resolvedBaseUrl/SHA256SUMS" -DestPath $sumsPath
            $hasSums = $true
            $tmpBin = Join-Paths @($tmpDir, $assetName)
            Invoke-DownloadFile -Url "$resolvedBaseUrl/$assetName" -DestPath $tmpBin
            Assert-FileSha256 -FilePath $tmpBin -ExpectedHash (Get-ExpectedSha256 -SumsPath $sumsPath -FileName $assetName) -Label $assetName
            Write-FileAtomic -DestPath $adoDest -SourcePath $tmpBin

            $cfgObj = [ordered]@{ version = 1; transport = $effTransport }
            if (-not [string]::IsNullOrWhiteSpace($Container)) { $cfgObj['container'] = $Container }
            if (-not [string]::IsNullOrWhiteSpace($Socket)) { $cfgObj['socket_path'] = $Socket }
            if (-not [string]::IsNullOrWhiteSpace($SshTarget)) { $cfgObj['ssh_target'] = $SshTarget }
            if (-not [string]::IsNullOrWhiteSpace($WorkspaceRoot)) { $cfgObj['workspace_root'] = $WorkspaceRoot }
            Write-FileAtomic -DestPath $resolvedConfig -Content (($cfgObj | ConvertTo-Json -Depth 6) + "`n")

            foreach ($c in $selectedClients) {
                $s = $specs[$c]
                if ($s.Format -eq 'toml') {
                    Update-CodexTomlConfig -ConfigPath $s.ConfigPath -AdoPath $adoDest
                } else {
                    Update-JsonMcpConfig -ConfigPath $s.ConfigPath -SectionKey $s.Section -Format $s.Format -AdoPath $adoDest
                }
            }
        }
        if ($effRole -in @('both', 'core')) {
            if (-not $hasSums) {
                Invoke-DownloadFile -Url "$resolvedBaseUrl/SHA256SUMS" -DestPath $sumsPath
                $hasSums = $true
            }
            $tmpCompose = Join-Paths @($tmpDir, 'docker-compose.yml')
            Invoke-DownloadFile -Url "$resolvedBaseUrl/docker-compose.yml" -DestPath $tmpCompose
            Assert-FileSha256 -FilePath $tmpCompose -ExpectedHash (Get-ExpectedSha256 -SumsPath $sumsPath -FileName 'docker-compose.yml') -Label 'docker-compose.yml'
            Write-FileAtomic -DestPath $composeDest -SourcePath $tmpCompose
            if (-not $NoStart) {
                $prevEap = $ErrorActionPreference
                $ErrorActionPreference = 'Continue'
                try {
                    $composeOut = & docker compose -f $composeDest up -d 2>&1
                    $composeCode = $LASTEXITCODE
                } finally {
                    $ErrorActionPreference = $prevEap
                }
                $composeText = ($composeOut | Out-String).Trim()
                if ($composeCode -ne 0) { throw "docker compose up -d failed (exit $composeCode): $composeText" }
                if (-not $Json -and -not [string]::IsNullOrWhiteSpace($composeText)) { [Console]::Error.WriteLine($composeText) }
            }
        }
    } finally {
        if (Test-Path -LiteralPath $tmpDir) { Remove-Item -LiteralPath $tmpDir -Recurse -Force -ErrorAction SilentlyContinue }
    }

    $summary = [ordered]@{
        status            = 'ok'
        role              = $effRole
        transport         = $effTransport
        bin_path          = if ($effRole -in @('both', 'client')) { $adoDest } else { '' }
        config_path       = if ($effRole -in @('both', 'client')) { $resolvedConfig } else { '' }
        core_compose_path = if ($effRole -in @('both', 'core')) { $composeDest } else { '' }
        clients           = $selectedClients
    }
    if ($Json) { ($summary | ConvertTo-Json -Depth 6) | Write-Output } else { Write-Output "Installed agent-devcontainers-orchestrator (role=$effRole)." }
    exit 0
} catch {
    [Console]::Error.WriteLine("ERROR: $($_.Exception.Message)")
    exit 1
}
