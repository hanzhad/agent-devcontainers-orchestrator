$ErrorActionPreference = 'Stop'

$RootDir = Split-Path -Parent $PSScriptRoot
$Installer = [System.IO.Path]::Combine($RootDir, 'deploy', 'install.ps1')

if (-not (Test-Path -LiteralPath $Installer)) {
    [Console]::Error.WriteLine("FAIL: installer not found at $Installer")
    exit 1
}

$script:PassCount = 0
$script:FailCount = 0
$script:PsExe = (Get-Process -Id $PID).Path
$script:Utf8NoBom = New-Object System.Text.UTF8Encoding($false)
$script:TestRoot = [System.IO.Path]::Combine(
    [System.IO.Path]::GetTempPath(),
    'ado-install-ps1-test-' + [System.Guid]::NewGuid().ToString('N')
)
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
    foreach ($sub in @('home', 'xdg', 'appdata', 'localappdata', 'work')) {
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
        [string[]]$InstallerArgs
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

function Assert-HasProperty {
    param($Object, [string]$Name, [string]$Context)
    if ($null -eq $Object -or -not ($Object.PSObject.Properties.Name -contains $Name)) {
        Record-Fail "$Context`: missing JSON property '$Name'"
        return $false
    }
    return $true
}

function New-MockFixture {
    param(
        [string]$Name,
        [switch]$BadChecksum
    )

    $dir = [System.IO.Path]::Combine($script:TestRoot, $Name)
    if (Test-Path -LiteralPath $dir) {
        Remove-Item -LiteralPath $dir -Recurse -Force
    }
    [void][System.IO.Directory]::CreateDirectory($dir)

    $files = @{
        'ado-windows-amd64.exe' = "MZ-mock-ado-windows-amd64`n"
        'ado-windows-arm64.exe' = "MZ-mock-ado-windows-arm64`n"
        'docker-compose.yml'    = "services:`n  orchestrator:`n    image: ghcr.io/hanzhad/agent-devcontainers-orchestrator:latest`n"
    }

    $hashes = @{}
    $sumLines = New-Object System.Collections.Generic.List[string]
    foreach ($fileName in ($files.Keys | Sort-Object)) {
        $filePath = [System.IO.Path]::Combine($dir, $fileName)
        [System.IO.File]::WriteAllText($filePath, $files[$fileName], $script:Utf8NoBom)
        $actualHash = (Get-FileHash -LiteralPath $filePath -Algorithm SHA256).Hash.ToLowerInvariant()
        $hashes[$fileName] = $actualHash
        $recordedHash = if ($BadChecksum) { '0' * 64 } else { $actualHash }
        $sumLines.Add("$recordedHash  $fileName")
    }

    $sumsPath = [System.IO.Path]::Combine($dir, 'SHA256SUMS')
    [System.IO.File]::WriteAllText($sumsPath, (($sumLines -join "`n") + "`n"), $script:Utf8NoBom)

    return [PSCustomObject]@{
        Dir          = $dir
        BaseUrl      = (New-Object System.Uri($dir)).AbsoluteUri.TrimEnd('/')
        Sha256ByFile = $hashes
    }
}

try {
    $goodFixture = New-MockFixture -Name 'fixture-good'
    $badFixture = New-MockFixture -Name 'fixture-bad' -BadChecksum

    # 1. -Detect -Json outputs valid JSON with required keys
    $env1 = New-EnvDir 'detect'
    $res1 = Invoke-Installer -EnvDir $env1 -InstallerArgs @('-Detect', '-Json')
    if (Assert-ExitCode $res1 0 'detect') {
        try {
            $detect = $res1.Stdout | ConvertFrom-Json
            $ok = $true
            foreach ($prop in @('os', 'arch', 'has_wsl', 'has_docker', 'recommended_role', 'recommended_transport', 'detected_clients')) {
                if (-not (Assert-HasProperty $detect $prop 'detect')) { $ok = $false }
            }
            if ($ok -and ([string]::IsNullOrWhiteSpace([string]$detect.os) -or [string]::IsNullOrWhiteSpace([string]$detect.arch))) {
                Record-Fail 'detect: os and arch must be non-empty'
                $ok = $false
            }
            if ($ok -and (-not ($detect.has_wsl -is [bool]) -or -not ($detect.has_docker -is [bool]))) {
                Record-Fail 'detect: has_wsl and has_docker must be booleans'
                $ok = $false
            }
            if ($ok) { Record-Pass }
        } catch {
            Record-Fail "detect: invalid JSON output: $($_.Exception.Message); stdout=$($res1.Stdout)"
        }
    }

    # 2. -DryRun creates no files in target directory
    $env2 = New-EnvDir 'dry-run'
    $work2 = [System.IO.Path]::Combine($env2, 'work')
    $res2 = Invoke-Installer -EnvDir $env2 -InstallerArgs @(
        '-DryRun', '-Yes', '-Role', 'both', '-Transport', 'wsl',
        '-BinDir', [System.IO.Path]::Combine($work2, 'bin'),
        '-Config', [System.IO.Path]::Combine($work2, 'client.json'),
        '-CoreDir', [System.IO.Path]::Combine($work2, 'core'),
        '-Json'
    )
    if (Assert-ExitCode $res2 0 'dry-run') {
        try {
            $null = $res2.Stdout | ConvertFrom-Json
            $created = @(Get-ChildItem -LiteralPath $work2 -Recurse -Force -ErrorAction SilentlyContinue)
            if ($created.Count -ne 0) {
                Record-Fail "dry-run: expected no files in $work2, found $($created.Count)"
            } else {
                Record-Pass
            }
        } catch {
            Record-Fail "dry-run: invalid JSON output: $($_.Exception.Message); stdout=$($res2.Stdout)"
        }
    }

    # 3. Client install verifies SHA256SUMS, installs ado.exe, and writes client.json
    $env3 = New-EnvDir 'client-wsl'
    $work3 = [System.IO.Path]::Combine($env3, 'work')
    $bin3 = [System.IO.Path]::Combine($work3, 'bin')
    $cfg3 = [System.IO.Path]::Combine($work3, 'client.json')
    $ado3 = [System.IO.Path]::Combine($bin3, 'ado.exe')
    $res3 = Invoke-Installer -EnvDir $env3 -InstallerArgs @(
        '-Yes', '-Role', 'client', '-Transport', 'wsl', '-WslDistro', 'Ubuntu', '-Socket', '/run/ado.sock',
        '-BinDir', $bin3, '-Config', $cfg3, '-DownloadBaseUrl', $goodFixture.BaseUrl
    )
    if (Assert-ExitCode $res3 0 'client-wsl') {
        $ok = $true
        if (-not (Test-Path -LiteralPath $ado3)) {
            Record-Fail "client-wsl: expected installed binary at $ado3"
            $ok = $false
        } else {
            $installedHash = (Get-FileHash -LiteralPath $ado3 -Algorithm SHA256).Hash.ToLowerInvariant()
            if (-not ($goodFixture.Sha256ByFile.Values -contains $installedHash)) {
                Record-Fail "client-wsl: installed binary hash $installedHash did not match mock fixture"
                $ok = $false
            }
        }
        if (-not (Test-Path -LiteralPath $cfg3)) {
            Record-Fail "client-wsl: expected client config at $cfg3"
            $ok = $false
        } else {
            $cfgObj = Get-Content -LiteralPath $cfg3 -Raw | ConvertFrom-Json
            $cfgProps = $cfgObj.PSObject.Properties.Name
            if ($cfgObj.version -ne 1 -or $cfgObj.transport -ne 'wsl' -or $cfgObj.socket_path -ne '/run/ado.sock') {
                Record-Fail "client-wsl: unexpected client.json content: $(Get-Content -LiteralPath $cfg3 -Raw)"
                $ok = $false
            }
            foreach ($forbidden in @('socket', 'wsl_distro', 'core_dir')) {
                if ($cfgProps -contains $forbidden) {
                    Record-Fail "client-wsl: client.json must not contain unknown key '$forbidden'"
                    $ok = $false
                }
            }
        }
        if ($ok) { Record-Pass }
    }

    # 4. Checksum mismatch fails non-zero and does not install ado.exe
    $env4 = New-EnvDir 'bad-checksum'
    $work4 = [System.IO.Path]::Combine($env4, 'work')
    $bin4 = [System.IO.Path]::Combine($work4, 'bin')
    $cfg4 = [System.IO.Path]::Combine($work4, 'client.json')
    $ado4 = [System.IO.Path]::Combine($bin4, 'ado.exe')
    $res4 = Invoke-Installer -EnvDir $env4 -InstallerArgs @(
        '-Yes', '-Role', 'client', '-Transport', 'wsl', '-WslDistro', 'Ubuntu',
        '-BinDir', $bin4, '-Config', $cfg4, '-DownloadBaseUrl', $badFixture.BaseUrl
    )
    if (Assert-NonZero $res4 'bad-checksum') {
        if (Test-Path -LiteralPath $ado4) {
            Record-Fail "bad-checksum: ado.exe should not be installed on checksum mismatch"
        } else {
            Record-Pass
        }
    }

    # 5. -Client cursor merges MCP server entry while preserving existing-server
    $env5 = New-EnvDir 'cursor-merge'
    $work5 = [System.IO.Path]::Combine($env5, 'work')
    $bin5 = [System.IO.Path]::Combine($work5, 'bin')
    $cfg5 = [System.IO.Path]::Combine($work5, 'client.json')
    $ado5 = [System.IO.Path]::Combine($bin5, 'ado.exe')
    $cursorDir = [System.IO.Path]::Combine($env5, 'home', '.cursor')
    [void][System.IO.Directory]::CreateDirectory($cursorDir)
    $cursorCfgPath = [System.IO.Path]::Combine($cursorDir, 'mcp.json')
    $existingJson = '{"mcpServers":{"existing-server":{"command":"existing-cmd","args":["--flag"]}}}'
    [System.IO.File]::WriteAllText($cursorCfgPath, $existingJson, $script:Utf8NoBom)

    $res5 = Invoke-Installer -EnvDir $env5 -InstallerArgs @(
        '-Yes', '-Role', 'client', '-Transport', 'wsl', '-WslDistro', 'Ubuntu',
        '-Client', 'cursor', '-BinDir', $bin5, '-Config', $cfg5,
        '-DownloadBaseUrl', $goodFixture.BaseUrl
    )
    if (Assert-ExitCode $res5 0 'cursor-merge') {
        $ok = $true
        $mcpObj = Get-Content -LiteralPath $cursorCfgPath -Raw | ConvertFrom-Json
        $servers = $mcpObj.mcpServers
        if (-not (Assert-HasProperty $servers 'existing-server' 'cursor-merge')) {
            $ok = $false
        } elseif ($servers.'existing-server'.command -ne 'existing-cmd' -or @($servers.'existing-server'.args).Count -ne 1 -or @($servers.'existing-server'.args)[0] -ne '--flag') {
            Record-Fail 'cursor-merge: existing-server entry was modified'
            $ok = $false
        }
        if (-not (Assert-HasProperty $servers 'agent-devcontainers-orchestrator' 'cursor-merge')) {
            $ok = $false
        } else {
            $adoEntry = $servers.'agent-devcontainers-orchestrator'
            if ($adoEntry.command -ne $ado5 -or @($adoEntry.args).Count -ne 1 -or @($adoEntry.args)[0] -ne 'mcp') {
                Record-Fail "cursor-merge: unexpected agent-devcontainers-orchestrator entry: command=$($adoEntry.command)"
                $ok = $false
            }
        }
        if ($ok) { Record-Pass }
    }

    # 6. -Role core -NoStart installs docker-compose.yml without ado.exe or client.json
    $env6 = New-EnvDir 'core-nostart'
    $work6 = [System.IO.Path]::Combine($env6, 'work')
    $core6 = [System.IO.Path]::Combine($work6, 'core')
    $bin6 = [System.IO.Path]::Combine($work6, 'bin')
    $cfg6 = [System.IO.Path]::Combine($work6, 'client.json')
    $compose6 = [System.IO.Path]::Combine($core6, 'docker-compose.yml')
    $res6 = Invoke-Installer -EnvDir $env6 -InstallerArgs @(
        '-Yes', '-Role', 'core', '-NoStart', '-CoreDir', $core6,
        '-BinDir', $bin6, '-Config', $cfg6, '-DownloadBaseUrl', $goodFixture.BaseUrl
    )
    if (Assert-ExitCode $res6 0 'core-nostart') {
        $ok = $true
        if (-not (Test-Path -LiteralPath $compose6)) {
            Record-Fail "core-nostart: expected $compose6"
            $ok = $false
        } elseif (-not (Get-Content -LiteralPath $compose6 -Raw).Contains('orchestrator:')) {
            Record-Fail 'core-nostart: docker-compose.yml missing expected orchestrator service'
            $ok = $false
        }
        if (Test-Path -LiteralPath ([System.IO.Path]::Combine($bin6, 'ado.exe'))) {
            Record-Fail 'core-nostart: ado.exe should not be created for -Role core'
            $ok = $false
        }
        if (Test-Path -LiteralPath $cfg6) {
            Record-Fail 'core-nostart: client.json should not be created for -Role core'
            $ok = $false
        }
        if ($ok) { Record-Pass }
    }
} finally {
    if (Test-Path -LiteralPath $script:TestRoot) {
        Remove-Item -LiteralPath $script:TestRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Write-Output "PASS: $script:PassCount, FAIL: $script:FailCount"
if ($script:FailCount -gt 0) {
    exit 1
}
exit 0
