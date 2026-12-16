Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$script:IsScriptFile = -not [string]::IsNullOrEmpty($PSCommandPath)

& {
    function Exit-WithCode {
        param([int]$Code)
        if ($script:IsScriptFile) {
            exit $Code
        }
        if ($Code -ne 0) {
            throw "Installer failed with exit code $Code"
        }
        return
    }

    function Write-Err {
        param([string]$Message)
        [Console]::Error.WriteLine($Message)
    }

    function Show-Usage {
        $usage = @'
Usage: install-mcp.ps1 [OPTIONS]

Install or uninstall the agent-devcontainers-orchestrator-mcp stdio MCP server.

Options:
  --transport <auto|docker|wsl|ssh>   Transport topology (default: auto)
  --wsl-distro <name>                 Target WSL distro (implies wsl)
  --ssh <user@host>                   Remote SSH host (implies ssh)
  --ssh-port <1..65535>               SSH port (requires ssh transport)
  --container <name>                  Container name (default: devcontainer-orchestrator)
  --server-name <name>                MCP server key override
  --ro                                Pass --ro to MCP server
  --rw                                Pass --rw to MCP server
  --holder-prefix <name>              Pass --holder-prefix <name> to MCP server
  --client <name>                     Target client (repeatable):
                                      antigravity, claude-code, cursor, windsurf,
                                      claude-desktop, gemini-cli, vscode, codex
  --mode <plugin|config>              Install mode (plugin only for antigravity, claude-code)
  --target <path>                     Write to an explicit config file path
  --format <fmt>                      Format for --target (mcpServers|servers|toml)
                                      or --print (json|mcpServers|servers|toml|plugin)
  --print                             Print generated snippet to stdout without writing files
  --dry-run                           Validate and print planned actions without writing
  --yes, -y                           Skip confirmation prompt in auto-detect mode
  --uninstall                         Remove installed plugin directory or server entry
  --remove-legacy-name                Also remove legacy agent-mcp key in config mode
  -h, --help                          Show this help message
'@
        Write-Output ($usage -replace "`r`n", "`n")
    }

    function Assert-SafeFlagValue {
        param(
            [string]$Flag,
            [AllowEmptyString()][string]$Value
        )
        if ([string]::IsNullOrEmpty($Value)) {
            throw "Flag $Flag requires a non-empty value."
        }
        if ($Value.IndexOf([char]0) -ge 0 -or $Value.IndexOf("`n") -ge 0 -or $Value.IndexOf("`r") -ge 0) {
            throw "Flag $Flag contains invalid control characters."
        }
    }

    function Get-IsWindowsHost {
        if ($PSVersionTable.PSVersion.Major -lt 6) {
            return $true
        }
        return [System.Runtime.InteropServices.RuntimeInformation]::IsOSPlatform([System.Runtime.InteropServices.OSPlatform]::Windows)
    }

    function Get-IsMacOSHost {
        if ($PSVersionTable.PSVersion.Major -lt 6) {
            return $false
        }
        return [System.Runtime.InteropServices.RuntimeInformation]::IsOSPlatform([System.Runtime.InteropServices.OSPlatform]::OSX)
    }

    function Get-HomeDir {
        if (Get-IsWindowsHost) {
            if (-not [string]::IsNullOrWhiteSpace($env:USERPROFILE)) {
                return $env:USERPROFILE
            }
            if (-not [string]::IsNullOrWhiteSpace($env:HOME)) {
                return $env:HOME
            }
            return [Environment]::GetFolderPath('UserProfile')
        }
        if (-not [string]::IsNullOrWhiteSpace($env:HOME)) {
            return $env:HOME
        }
        return [Environment]::GetFolderPath('UserProfile')
    }

    function Get-AppDataDir {
        param([string]$HomeDir)
        if (-not [string]::IsNullOrWhiteSpace($env:APPDATA)) {
            return $env:APPDATA
        }
        $fallback = [Environment]::GetFolderPath('ApplicationData')
        if (-not [string]::IsNullOrWhiteSpace($fallback)) {
            return $fallback
        }
        return (Join-Path (Join-Path $HomeDir 'AppData') 'Roaming')
    }

    function Get-XdgConfigDir {
        param([string]$HomeDir)
        if (-not [string]::IsNullOrWhiteSpace($env:XDG_CONFIG_HOME)) {
            return $env:XDG_CONFIG_HOME
        }
        return (Join-Path $HomeDir '.config')
    }

    function Join-Paths {
        param([string[]]$Parts)
        $p = $Parts[0]
        for ($i = 1; $i -lt $Parts.Length; $i++) {
            $p = Join-Path $p $Parts[$i]
        }
        return $p
    }

    function Get-ClientRegistry {
        $homeDir = Get-HomeDir
        $isWin = Get-IsWindowsHost
        $isMac = Get-IsMacOSHost

        if ($isWin) {
            $appData = Get-AppDataDir -HomeDir $homeDir
            $claudeDesktopDir = Join-Path $appData 'Claude'
            $vscodeUserDir = Join-Paths @($appData, 'Code', 'User')
        } elseif ($isMac) {
            $appSupport = Join-Paths @($homeDir, 'Library', 'Application Support')
            $claudeDesktopDir = Join-Path $appSupport 'Claude'
            $vscodeUserDir = Join-Paths @($appSupport, 'Code', 'User')
        } else {
            $xdg = Get-XdgConfigDir -HomeDir $homeDir
            $claudeDesktopDir = Join-Path $xdg 'Claude'
            $vscodeUserDir = Join-Paths @($xdg, 'Code', 'User')
        }

        $antigravityConfigDir = Join-Paths @($homeDir, '.gemini', 'config')
        $claudeDir = Join-Path $homeDir '.claude'
        $claudeJson = Join-Path $homeDir '.claude.json'
        $cursorDir = Join-Path $homeDir '.cursor'
        $windsurfDir = Join-Paths @($homeDir, '.codeium', 'windsurf')
        $geminiSettings = Join-Paths @($homeDir, '.gemini', 'settings.json')
        $codexDir = Join-Path $homeDir '.codex'

        $registry = [ordered]@{
            'antigravity' = [ordered]@{
                Name = 'antigravity'
                DefaultMode = 'plugin'
                SupportsPlugin = $true
                PluginDir = Join-Paths @($antigravityConfigDir, 'plugins', 'agent-devcontainers-orchestrator')
                ConfigPath = Join-Path $antigravityConfigDir 'mcp_config.json'
                ConfigFormat = 'mcpServers'
                ProbeType = 'dir'
                ProbePaths = @($antigravityConfigDir)
            }
            'claude-code' = [ordered]@{
                Name = 'claude-code'
                DefaultMode = 'plugin'
                SupportsPlugin = $true
                PluginDir = Join-Paths @($claudeDir, 'plugins', 'agent-devcontainers-orchestrator')
                ConfigPath = $claudeJson
                ConfigFormat = 'mcpServers'
                ProbeType = 'dir_or_file'
                ProbePaths = @($claudeDir, $claudeJson)
            }
            'cursor' = [ordered]@{
                Name = 'cursor'
                DefaultMode = 'config'
                SupportsPlugin = $false
                PluginDir = $null
                ConfigPath = Join-Path $cursorDir 'mcp.json'
                ConfigFormat = 'mcpServers'
                ProbeType = 'dir'
                ProbePaths = @($cursorDir)
            }
            'windsurf' = [ordered]@{
                Name = 'windsurf'
                DefaultMode = 'config'
                SupportsPlugin = $false
                PluginDir = $null
                ConfigPath = Join-Path $windsurfDir 'mcp_config.json'
                ConfigFormat = 'mcpServers'
                ProbeType = 'dir'
                ProbePaths = @($windsurfDir)
            }
            'claude-desktop' = [ordered]@{
                Name = 'claude-desktop'
                DefaultMode = 'config'
                SupportsPlugin = $false
                PluginDir = $null
                ConfigPath = Join-Path $claudeDesktopDir 'claude_desktop_config.json'
                ConfigFormat = 'mcpServers'
                ProbeType = 'dir'
                ProbePaths = @($claudeDesktopDir)
            }
            'gemini-cli' = [ordered]@{
                Name = 'gemini-cli'
                DefaultMode = 'config'
                SupportsPlugin = $false
                PluginDir = $null
                ConfigPath = $geminiSettings
                ConfigFormat = 'mcpServers'
                ProbeType = 'file'
                ProbePaths = @($geminiSettings)
            }
            'vscode' = [ordered]@{
                Name = 'vscode'
                DefaultMode = 'config'
                SupportsPlugin = $false
                PluginDir = $null
                ConfigPath = Join-Path $vscodeUserDir 'mcp.json'
                ConfigFormat = 'servers'
                ProbeType = 'dir'
                ProbePaths = @($vscodeUserDir)
            }
            'codex' = [ordered]@{
                Name = 'codex'
                DefaultMode = 'config'
                SupportsPlugin = $false
                PluginDir = $null
                ConfigPath = Join-Path $codexDir 'config.toml'
                ConfigFormat = 'toml'
                ProbeType = 'dir'
                ProbePaths = @($codexDir)
            }
        }
        return $registry
    }

    function Test-ClientDetected {
        param([hashtable]$ClientDef)
        switch ($ClientDef.ProbeType) {
            'dir' {
                return (Test-Path -LiteralPath $ClientDef.ProbePaths[0] -PathType Container)
            }
            'file' {
                return (Test-Path -LiteralPath $ClientDef.ProbePaths[0] -PathType Leaf)
            }
            'dir_or_file' {
                $d = Test-Path -LiteralPath $ClientDef.ProbePaths[0] -PathType Container
                $f = Test-Path -LiteralPath $ClientDef.ProbePaths[1] -PathType Leaf
                return ($d -or $f)
            }
        }
        return $false
    }

    function Normalize-LF {
        param([string]$Text)
        $norm = $Text -replace "`r`n", "`n"
        $norm = $norm.TrimEnd("`n")
        if ($norm.Length -eq 0) {
            return ""
        }
        return ($norm + "`n")
    }

    function ConvertTo-CleanJson {
        param([object]$Obj)
        $json = $Obj | ConvertTo-Json -Depth 100
        return (Normalize-LF -Text $json)
    }

    function Read-Utf8Text {
        param([string]$Path)
        return [System.IO.File]::ReadAllText($Path, [System.Text.Encoding]::UTF8)
    }

    function Write-AtomicFile {
        param(
            [string]$Path,
            [string]$Content,
            [bool]$CreateBackup
        )
        $parent = Split-Path -Parent $Path
        if (-not [string]::IsNullOrEmpty($parent) -and -not (Test-Path -LiteralPath $parent -PathType Container)) {
            New-Item -ItemType Directory -Path $parent -Force | Out-Null
        }
        $fileName = [System.IO.Path]::GetFileName($Path)
        $tmpName = ".{0}.{1}.{2}.tmp" -f $fileName, $PID, ([Guid]::NewGuid().ToString('N'))
        $tmpPath = if ([string]::IsNullOrEmpty($parent)) { $tmpName } else { Join-Path $parent $tmpName }
        $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
        try {
            [System.IO.File]::WriteAllText($tmpPath, $Content, $utf8NoBom)
            if (Test-Path -LiteralPath $Path -PathType Leaf) {
                if ($CreateBackup) {
                    [System.IO.File]::Copy($Path, ($Path + '.bak'), $true)
                }
                [System.IO.File]::Replace($tmpPath, $Path, [NullString]::Value)
            } else {
                [System.IO.File]::Move($tmpPath, $Path)
            }
        } finally {
            if (Test-Path -LiteralPath $tmpPath -PathType Leaf) {
                Remove-Item -LiteralPath $tmpPath -Force -ErrorAction SilentlyContinue
            }
        }
    }

    function Parse-StrictJsonObject {
        param(
            [string]$RawText,
            [string]$DisplayPath
        )
        if ([string]::IsNullOrWhiteSpace($RawText)) {
            return [PSCustomObject]@{}
        }
        $trimmed = $RawText.TrimStart()
        if (-not $trimmed.StartsWith('{')) {
            throw "Invalid JSON root in ${DisplayPath}: expected JSON object."
        }
        try {
            $parsed = ConvertFrom-Json -InputObject $RawText
        } catch {
            throw "Invalid JSON in ${DisplayPath}: $($_.Exception.Message)"
        }
        if ($null -eq $parsed -or $parsed -is [array] -or $parsed -isnot [System.Management.Automation.PSCustomObject]) {
            throw "Invalid JSON root in ${DisplayPath}: expected JSON object."
        }
        return $parsed
    }

    function Get-OrCreateJsonContainer {
        param(
            [psobject]$Root,
            [string]$RootKey,
            [string]$DisplayPath
        )
        $prop = $Root.PSObject.Properties[$RootKey]
        if ($null -eq $prop) {
            $newObj = [PSCustomObject]@{}
            $Root.PSObject.Properties.Add((New-Object System.Management.Automation.PSNoteProperty($RootKey, $newObj)))
            return $newObj
        }
        $val = $prop.Value
        if ($null -eq $val -or $val -is [array] -or $val -isnot [System.Management.Automation.PSCustomObject]) {
            throw "Invalid JSON property '$RootKey' in ${DisplayPath}: expected JSON object."
        }
        return $val
    }

    function Set-JsonProperty {
        param(
            [psobject]$Obj,
            [string]$Key,
            [object]$Value
        )
        $existing = $Obj.PSObject.Properties[$Key]
        if ($null -ne $existing) {
            $existing.Value = $Value
        } else {
            $Obj.PSObject.Properties.Add((New-Object System.Management.Automation.PSNoteProperty($Key, $Value)))
        }
    }

    function Remove-JsonPropertyCaseExact {
        param(
            [psobject]$Obj,
            [string]$Key
        )
        $toRemove = $null
        foreach ($p in $Obj.PSObject.Properties) {
            if ($p.Name -ceq $Key) {
                $toRemove = $p.Name
                break
            }
        }
        if ($null -ne $toRemove) {
            $Obj.PSObject.Properties.Remove($toRemove)
            return $true
        }
        return $false
    }

    # --- Strict TOML 1.0 parser and section editor ---

    function New-OrdDict {
        return (New-Object 'System.Collections.Generic.Dictionary[string, object]')
    }

    function Format-TomlKey {
        param([string]$Key)
        if ($Key -cmatch '^[A-Za-z0-9_-]+$') {
            return $Key
        }
        return (Format-TomlString -Value $Key)
    }

    function Format-TomlString {
        param([string]$Value)
        $sb = New-Object System.Text.StringBuilder
        [void]$sb.Append('"')
        for ($i = 0; $i -lt $Value.Length; $i++) {
            $ch = $Value[$i]
            $code = [int]$ch
            switch ($code) {
                0x5C { [void]$sb.Append('\\'); break }
                0x22 { [void]$sb.Append('\"'); break }
                0x08 { [void]$sb.Append('\b'); break }
                0x0C { [void]$sb.Append('\f'); break }
                0x0A { [void]$sb.Append('\n'); break }
                0x0D { [void]$sb.Append('\r'); break }
                0x09 { [void]$sb.Append('\t'); break }
                default {
                    if ($code -lt 0x20 -or $code -eq 0x7F) {
                        [void]$sb.Append(('\u{0:X4}' -f $code))
                    } else {
                        [void]$sb.Append($ch)
                    }
                }
            }
        }
        [void]$sb.Append('"')
        return $sb.ToString()
    }

    function Skip-TomlHSpace {
        param([hashtable]$St)
        while ($St.Pos -lt $St.Len) {
            $ch = $St.Text[$St.Pos]
            if ($ch -eq ' ' -or $ch -eq "`t") {
                $St.Pos++
            } else {
                break
            }
        }
    }

    function Skip-TomlComment {
        param([hashtable]$St)
        if ($St.Pos -lt $St.Len -and $St.Text[$St.Pos] -eq '#') {
            $St.Pos++
            while ($St.Pos -lt $St.Len) {
                $ch = $St.Text[$St.Pos]
                $code = [int]$ch
                if ($ch -eq "`n") {
                    break
                }
                if (($code -lt 0x20 -and $code -ne 0x09) -or $code -eq 0x7F) {
                    throw "Invalid control character in comment at line $($St.Line)."
                }
                $St.Pos++
            }
        }
    }

    function Skip-TomlWSAndComments {
        param([hashtable]$St)
        while ($St.Pos -lt $St.Len) {
            $ch = $St.Text[$St.Pos]
            if ($ch -eq ' ' -or $ch -eq "`t") {
                $St.Pos++
            } elseif ($ch -eq "`n") {
                $St.Pos++
                $St.Line++
            } elseif ($ch -eq '#') {
                Skip-TomlComment -St $St
            } else {
                break
            }
        }
    }

    function Read-TomlBasicString {
        param([hashtable]$St)
        $startLine = $St.Line
        $St.Pos++ # consume opening "
        $sb = New-Object System.Text.StringBuilder
        while ($St.Pos -lt $St.Len) {
            $ch = $St.Text[$St.Pos]
            $code = [int]$ch
            if ($ch -eq '"') {
                $St.Pos++
                return $sb.ToString()
            }
            if ($ch -eq "`n") {
                throw "Unclosed basic string starting at line $startLine."
            }
            if ($ch -eq '\') {
                $St.Pos++
                if ($St.Pos -ge $St.Len) {
                    throw "Unclosed escape sequence at line $($St.Line)."
                }
                $esc = $St.Text[$St.Pos]
                $St.Pos++
                switch ($esc) {
                    '"'  { [void]$sb.Append('"'); break }
                    '\'  { [void]$sb.Append('\'); break }
                    'b'  { [void]$sb.Append("`b"); break }
                    'f'  { [void]$sb.Append("`f"); break }
                    'n'  { [void]$sb.Append("`n"); break }
                    'r'  { [void]$sb.Append("`r"); break }
                    't'  { [void]$sb.Append("`t"); break }
                    'u' {
                        if ($St.Pos + 4 -gt $St.Len) {
                            throw "Incomplete \u escape at line $($St.Line)."
                        }
                        $hex = $St.Text.Substring($St.Pos, 4)
                        if ($hex -notmatch '^[0-9A-Fa-f]{4}$') {
                            throw "Invalid \u escape '\u$hex' at line $($St.Line)."
                        }
                        $cp = [Convert]::ToInt32($hex, 16)
                        if ($cp -ge 0xD800 -and $cp -le 0xDFFF) {
                            throw "Invalid surrogate code point '\u$hex' at line $($St.Line)."
                        }
                        [void]$sb.Append([char]$cp)
                        $St.Pos += 4
                        break
                    }
                    'U' {
                        if ($St.Pos + 8 -gt $St.Len) {
                            throw "Incomplete \U escape at line $($St.Line)."
                        }
                        $hex = $St.Text.Substring($St.Pos, 8)
                        if ($hex -notmatch '^[0-9A-Fa-f]{8}$') {
                            throw "Invalid \U escape '\U$hex' at line $($St.Line)."
                        }
                        $cp = [Convert]::ToInt32($hex, 16)
                        if ($cp -gt 0x10FFFF -or ($cp -ge 0xD800 -and $cp -le 0xDFFF)) {
                            throw "Invalid code point '\U$hex' at line $($St.Line)."
                        }
                        [void]$sb.Append([char]::ConvertFromUtf32($cp))
                        $St.Pos += 8
                        break
                    }
                    default {
                        throw "Invalid escape '\$esc' at line $($St.Line)."
                    }
                }
                continue
            }
            if (($code -lt 0x20 -and $code -ne 0x09) -or $code -eq 0x7F) {
                throw "Invalid control character in string at line $($St.Line)."
            }
            [void]$sb.Append($ch)
            $St.Pos++
        }
        throw "Unclosed basic string starting at line $startLine."
    }

    function Read-TomlMultilineBasicString {
        param([hashtable]$St)
        $startLine = $St.Line
        $St.Pos += 3 # consume """
        if ($St.Pos -lt $St.Len -and $St.Text[$St.Pos] -eq "`n") {
            $St.Pos++
            $St.Line++
        }
        while ($St.Pos -lt $St.Len) {
            $ch = $St.Text[$St.Pos]
            $code = [int]$ch
            if ($ch -eq '"') {
                $qCount = 0
                while (($St.Pos + $qCount) -lt $St.Len -and $St.Text[$St.Pos + $qCount] -eq '"') {
                    $qCount++
                }
                if ($qCount -ge 3) {
                    if ($qCount -ge 6) {
                        throw "Too many consecutive quotes in multiline basic string at line $($St.Line)."
                    }
                    $St.Pos += $qCount
                    return
                }
                $St.Pos += $qCount
                continue
            }
            if ($ch -eq '\') {
                $St.Pos++
                if ($St.Pos -ge $St.Len) {
                    throw "Unclosed escape in multiline basic string at line $($St.Line)."
                }
                $esc = $St.Text[$St.Pos]
                if ($esc -eq ' ' -or $esc -eq "`t" -or $esc -eq "`n") {
                    # Line-ending backslash trims spaces/tabs up to newline, then any whitespace/newlines
                    $sawNewline = $false
                    while ($St.Pos -lt $St.Len) {
                        $w = $St.Text[$St.Pos]
                        if ($w -eq ' ' -or $w -eq "`t") {
                            $St.Pos++
                        } elseif ($w -eq "`n") {
                            $sawNewline = $true
                            $St.Pos++
                            $St.Line++
                        } else {
                            break
                        }
                    }
                    if (-not $sawNewline) {
                        throw "Invalid line-ending backslash escape at line $($St.Line)."
                    }
                    continue
                }
                $St.Pos++
                switch ($esc) {
                    '"'  { break }
                    '\'  { break }
                    'b'  { break }
                    'f'  { break }
                    'n'  { break }
                    'r'  { break }
                    't'  { break }
                    'u' {
                        if ($St.Pos + 4 -gt $St.Len) { throw "Incomplete \u escape at line $($St.Line)." }
                        $hex = $St.Text.Substring($St.Pos, 4)
                        if ($hex -notmatch '^[0-9A-Fa-f]{4}$') { throw "Invalid \u escape at line $($St.Line)." }
                        $cp = [Convert]::ToInt32($hex, 16)
                        if ($cp -ge 0xD800 -and $cp -le 0xDFFF) { throw "Invalid surrogate in \u escape at line $($St.Line)." }
                        $St.Pos += 4
                        break
                    }
                    'U' {
                        if ($St.Pos + 8 -gt $St.Len) { throw "Incomplete \U escape at line $($St.Line)." }
                        $hex = $St.Text.Substring($St.Pos, 8)
                        if ($hex -notmatch '^[0-9A-Fa-f]{8}$') { throw "Invalid \U escape at line $($St.Line)." }
                        $cp = [Convert]::ToInt32($hex, 16)
                        if ($cp -gt 0x10FFFF -or ($cp -ge 0xD800 -and $cp -le 0xDFFF)) { throw "Invalid code point in \U escape at line $($St.Line)." }
                        $St.Pos += 8
                        break
                    }
                    default {
                        throw "Invalid escape '\$esc' at line $($St.Line)."
                    }
                }
                continue
            }
            if ($ch -eq "`n") {
                $St.Line++
            } elseif (($code -lt 0x20 -and $code -ne 0x09) -or $code -eq 0x7F) {
                throw "Invalid control character in multiline string at line $($St.Line)."
            }
            $St.Pos++
        }
        throw "Unclosed multiline basic string starting at line $startLine."
    }

    function Read-TomlLiteralString {
        param([hashtable]$St)
        $startLine = $St.Line
        $St.Pos++ # consume opening '
        $sb = New-Object System.Text.StringBuilder
        while ($St.Pos -lt $St.Len) {
            $ch = $St.Text[$St.Pos]
            $code = [int]$ch
            if ($ch -eq "'") {
                $St.Pos++
                return $sb.ToString()
            }
            if ($ch -eq "`n") {
                throw "Unclosed literal string starting at line $startLine."
            }
            if (($code -lt 0x20 -and $code -ne 0x09) -or $code -eq 0x7F) {
                throw "Invalid control character in literal string at line $($St.Line)."
            }
            [void]$sb.Append($ch)
            $St.Pos++
        }
        throw "Unclosed literal string starting at line $startLine."
    }

    function Read-TomlMultilineLiteralString {
        param([hashtable]$St)
        $startLine = $St.Line
        $St.Pos += 3 # consume '''
        if ($St.Pos -lt $St.Len -and $St.Text[$St.Pos] -eq "`n") {
            $St.Pos++
            $St.Line++
        }
        while ($St.Pos -lt $St.Len) {
            $ch = $St.Text[$St.Pos]
            $code = [int]$ch
            if ($ch -eq "'") {
                $qCount = 0
                while (($St.Pos + $qCount) -lt $St.Len -and $St.Text[$St.Pos + $qCount] -eq "'") {
                    $qCount++
                }
                if ($qCount -ge 3) {
                    if ($qCount -ge 6) {
                        throw "Too many consecutive quotes in multiline literal string at line $($St.Line)."
                    }
                    $St.Pos += $qCount
                    return
                }
                $St.Pos += $qCount
                continue
            }
            if ($ch -eq "`n") {
                $St.Line++
            } elseif (($code -lt 0x20 -and $code -ne 0x09) -or $code -eq 0x7F) {
                throw "Invalid control character in multiline literal string at line $($St.Line)."
            }
            $St.Pos++
        }
        throw "Unclosed multiline literal string starting at line $startLine."
    }

    function Read-TomlSimpleKey {
        param([hashtable]$St)
        if ($St.Pos -ge $St.Len) {
            throw "Expected key at line $($St.Line)."
        }
        $ch = $St.Text[$St.Pos]
        if ($ch -eq '"') {
            if (($St.Pos + 2) -lt $St.Len -and $St.Text.Substring($St.Pos, 3) -eq '"""') {
                throw "Multiline string cannot be used as key at line $($St.Line)."
            }
            return (Read-TomlBasicString -St $St)
        }
        if ($ch -eq "'") {
            if (($St.Pos + 2) -lt $St.Len -and $St.Text.Substring($St.Pos, 3) -eq "'''") {
                throw "Multiline literal string cannot be used as key at line $($St.Line)."
            }
            return (Read-TomlLiteralString -St $St)
        }
        $start = $St.Pos
        while ($St.Pos -lt $St.Len) {
            $c = $St.Text[$St.Pos]
            if (($c -ge 'A' -and $c -le 'Z') -or ($c -ge 'a' -and $c -le 'z') -or ($c -ge '0' -and $c -le '9') -or $c -eq '_' -or $c -eq '-') {
                $St.Pos++
            } else {
                break
            }
        }
        if ($St.Pos -eq $start) {
            throw "Invalid key at line $($St.Line)."
        }
        return $St.Text.Substring($start, $St.Pos - $start)
    }

    function Read-TomlKeyPath {
        param([hashtable]$St)
        $parts = New-Object System.Collections.ArrayList
        [void]$parts.Add((Read-TomlSimpleKey -St $St))
        while ($true) {
            Skip-TomlHSpace -St $St
            if ($St.Pos -lt $St.Len -and $St.Text[$St.Pos] -eq '.') {
                $St.Pos++
                Skip-TomlHSpace -St $St
                [void]$parts.Add((Read-TomlSimpleKey -St $St))
            } else {
                break
            }
        }
        return ,([string[]]$parts.ToArray([string]))
    }

    function Test-TomlScalarToken {
        param([string]$Token)
        if ($Token -ceq 'true' -or $Token -ceq 'false') { return $true }
        if ($Token -cmatch '^[+-]?(?:inf|nan)$') { return $true }
        if ($Token -cmatch '^0x[0-9A-Fa-f](?:_?[0-9A-Fa-f])*$') { return $true }
        if ($Token -cmatch '^0o[0-7](?:_?[0-7])*$') { return $true }
        if ($Token -cmatch '^0b[01](?:_?[01])*$') { return $true }
        if ($Token -cmatch '^[+-]?(?:0|[1-9](?:_?[0-9])*)$') { return $true }
        if ($Token -cmatch '^[+-]?(?:0|[1-9](?:_?[0-9])*)(?:\.[0-9](?:_?[0-9])*(?:[eE][+-]?[0-9](?:_?[0-9])*)?|[eE][+-]?[0-9](?:_?[0-9])*)$') { return $true }
        if ($Token -cmatch '^\d{4}-(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01])$') { return $true }
        if ($Token -cmatch '^\d{4}-(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01])[Tt ](?:[01]\d|2[0-3]):[0-5]\d:(?:[0-5]\d|60)(?:\.\d+)?(?:[Zz]|[+-](?:[01]\d|2[0-3]):[0-5]\d)?$') { return $true }
        if ($Token -cmatch '^(?:[01]\d|2[0-3]):[0-5]\d:(?:[0-5]\d|60)(?:\.\d+)?$') { return $true }
        return $false
    }

    function Read-TomlValue {
        param([hashtable]$St)
        if ($St.Pos -ge $St.Len) {
            throw "Expected value at line $($St.Line)."
        }
        $ch = $St.Text[$St.Pos]
        if ($ch -eq '"') {
            if (($St.Pos + 2) -lt $St.Len -and $St.Text.Substring($St.Pos, 3) -eq '"""') {
                Read-TomlMultilineBasicString -St $St
            } else {
                [void](Read-TomlBasicString -St $St)
            }
            return @{ Type = 'value' }
        }
        if ($ch -eq "'") {
            if (($St.Pos + 2) -lt $St.Len -and $St.Text.Substring($St.Pos, 3) -eq "'''") {
                Read-TomlMultilineLiteralString -St $St
            } else {
                [void](Read-TomlLiteralString -St $St)
            }
            return @{ Type = 'value' }
        }
        if ($ch -eq '[') {
            $arrStartLine = $St.Line
            $St.Pos++
            Skip-TomlWSAndComments -St $St
            if ($St.Pos -lt $St.Len -and $St.Text[$St.Pos] -eq ']') {
                $St.Pos++
                return @{ Type = 'value' }
            }
            while ($true) {
                if ($St.Pos -ge $St.Len) {
                    throw "Unclosed array starting at line $arrStartLine."
                }
                [void](Read-TomlValue -St $St)
                Skip-TomlWSAndComments -St $St
                if ($St.Pos -ge $St.Len) {
                    throw "Unclosed array starting at line $arrStartLine."
                }
                $sep = $St.Text[$St.Pos]
                if ($sep -eq ',') {
                    $St.Pos++
                    Skip-TomlWSAndComments -St $St
                    if ($St.Pos -lt $St.Len -and $St.Text[$St.Pos] -eq ']') {
                        $St.Pos++
                        return @{ Type = 'value' }
                    }
                } elseif ($sep -eq ']') {
                    $St.Pos++
                    return @{ Type = 'value' }
                } else {
                    throw "Expected ',' or ']' in array at line $($St.Line)."
                }
            }
        }
        if ($ch -eq '{') {
            $tblStartLine = $St.Line
            $St.Pos++
            $inlineRoot = @{ Type = 'inline_table'; Explicit = $true; Sealed = $true; Children = (New-OrdDict) }
            Skip-TomlHSpace -St $St
            if ($St.Pos -lt $St.Len -and $St.Text[$St.Pos] -eq '}') {
                $St.Pos++
                return $inlineRoot
            }
            while ($true) {
                if ($St.Pos -ge $St.Len) {
                    throw "Unclosed inline table starting at line $tblStartLine."
                }
                $kPath = Read-TomlKeyPath -St $St
                Skip-TomlHSpace -St $St
                if ($St.Pos -ge $St.Len -or $St.Text[$St.Pos] -ne '=') {
                    throw "Expected '=' in inline table at line $($St.Line)."
                }
                $St.Pos++
                Skip-TomlHSpace -St $St
                $vNode = Read-TomlValue -St $St
                Add-TomlDottedKey -Table $inlineRoot -KeyPath $kPath -ValueNode $vNode -Line $St.Line
                Skip-TomlHSpace -St $St
                if ($St.Pos -ge $St.Len) {
                    throw "Unclosed inline table starting at line $tblStartLine."
                }
                $sep = $St.Text[$St.Pos]
                if ($sep -eq ',') {
                    $St.Pos++
                    Skip-TomlHSpace -St $St
                    if ($St.Pos -lt $St.Len -and $St.Text[$St.Pos] -eq '}') {
                        throw "Trailing comma is not allowed in inline table at line $($St.Line)."
                    }
                } elseif ($sep -eq '}') {
                    $St.Pos++
                    return $inlineRoot
                } else {
                    throw "Expected ',' or '}' in inline table at line $($St.Line)."
                }
            }
        }
        # Scalar unquoted value
        $start = $St.Pos
        while ($St.Pos -lt $St.Len) {
            $c = $St.Text[$St.Pos]
            if ($c -eq ' ' -or $c -eq "`t" -or $c -eq "`n" -or $c -eq '#' -or $c -eq ',' -or $c -eq ']' -or $c -eq '}') {
                break
            }
            $St.Pos++
        }
        if ($St.Pos -eq $start) {
            throw "Unexpected character '$($St.Text[$St.Pos])' where value expected at line $($St.Line)."
        }
        $tok = $St.Text.Substring($start, $St.Pos - $start)
        # Support space-separated Offset/Local Date-Time (YYYY-MM-DD HH:MM:SS...)
        if ($tok -cmatch '^\d{4}-\d{2}-\d{2}$' -and $St.Pos -lt $St.Len -and $St.Text[$St.Pos] -eq ' ') {
            $savePos = $St.Pos
            $St.Pos++
            $tStart = $St.Pos
            while ($St.Pos -lt $St.Len) {
                $c = $St.Text[$St.Pos]
                if ($c -eq ' ' -or $c -eq "`t" -or $c -eq "`n" -or $c -eq '#' -or $c -eq ',' -or $c -eq ']' -or $c -eq '}') {
                    break
                }
                $St.Pos++
            }
            $timePart = $St.Text.Substring($tStart, $St.Pos - $tStart)
            if ($timePart -cmatch '^(?:[01]\d|2[0-3]):[0-5]\d:(?:[0-5]\d|60)(?:\.\d+)?(?:[Zz]|[+-](?:[01]\d|2[0-3]):[0-5]\d)?$') {
                $tok = "$tok $timePart"
            } else {
                $St.Pos = $savePos
            }
        }
        if (-not (Test-TomlScalarToken -Token $tok)) {
            throw "Invalid TOML value '$tok' at line $($St.Line)."
        }
        return @{ Type = 'value' }
    }

    function Add-TomlDottedKey {
        param(
            [hashtable]$Table,
            [string[]]$KeyPath,
            [hashtable]$ValueNode,
            [int]$Line
        )
        $cur = $Table
        for ($i = 0; $i -lt ($KeyPath.Length - 1); $i++) {
            $seg = $KeyPath[$i]
            if (-not $cur.Children.ContainsKey($seg)) {
                $sub = @{ Type = 'implicit_table'; Explicit = $false; Sealed = $true; DottedCreated = $true; Children = (New-OrdDict) }
                $cur.Children[$seg] = $sub
                $cur = $sub
            } else {
                $existing = $cur.Children[$seg]
                if ($existing.Type -eq 'value' -or $existing.Type -eq 'inline_table' -or $existing.Type -eq 'array_table') {
                    throw "Cannot assign dotted key through non-table '$seg' at line $Line."
                }
                if ($existing.Type -eq 'table' -and $existing.Explicit) {
                    throw "Cannot extend explicitly defined table '$seg' via dotted key at line $Line."
                }
                $existing.Sealed = $true
                $cur = $existing
            }
        }
        $last = $KeyPath[$KeyPath.Length - 1]
        if ($cur.Children.ContainsKey($last)) {
            throw "Duplicate TOML key '$last' at line $Line."
        }
        $cur.Children[$last] = $ValueNode
    }

    function Navigate-TomlTableHeader {
        param(
            [hashtable]$Root,
            [string[]]$Path,
            [bool]$IsArray,
            [int]$Line
        )
        $cur = $Root
        for ($i = 0; $i -lt ($Path.Length - 1); $i++) {
            $seg = $Path[$i]
            if (-not $cur.Children.ContainsKey($seg)) {
                $sub = @{ Type = 'implicit_table'; Explicit = $false; Sealed = $false; DottedCreated = $false; Children = (New-OrdDict) }
                $cur.Children[$seg] = $sub
                $cur = $sub
            } else {
                $existing = $cur.Children[$seg]
                if ($existing.Type -eq 'array_table') {
                    $cur = $existing.Elements[$existing.Elements.Count - 1]
                } elseif ($existing.Type -eq 'table' -or $existing.Type -eq 'implicit_table') {
                    $cur = $existing
                } else {
                    throw "Cannot define table under non-table key '$seg' at line $Line."
                }
            }
        }
        $last = $Path[$Path.Length - 1]
        if ($IsArray) {
            if (-not $cur.Children.ContainsKey($last)) {
                $aot = @{ Type = 'array_table'; Elements = (New-Object System.Collections.ArrayList) }
                $cur.Children[$last] = $aot
            } else {
                $aot = $cur.Children[$last]
                if ($aot.Type -ne 'array_table') {
                    throw "Cannot redefine '$last' as array of tables at line $Line."
                }
            }
            $elem = @{ Type = 'table'; Explicit = $true; Sealed = $false; DottedCreated = $false; Children = (New-OrdDict) }
            [void]$aot.Elements.Add($elem)
            return $elem
        } else {
            if (-not $cur.Children.ContainsKey($last)) {
                $tbl = @{ Type = 'table'; Explicit = $true; Sealed = $false; DottedCreated = $false; Children = (New-OrdDict) }
                $cur.Children[$last] = $tbl
                return $tbl
            } else {
                $existing = $cur.Children[$last]
                if ($existing.Type -eq 'implicit_table' -and (-not $existing.Explicit) -and (-not $existing.Sealed)) {
                    $existing.Type = 'table'
                    $existing.Explicit = $true
                    return $existing
                }
                throw "Duplicate or invalid table header [$($Path -join '.')] at line $Line."
            }
        }
    }

    function Parse-StrictToml {
        param(
            [string]$RawText,
            [string]$DisplayPath
        )
        if ($RawText -match "`r(?!`n)") {
            throw "Invalid bare CR in TOML file ${DisplayPath}."
        }
        $norm = $RawText -replace "`r`n", "`n"
        $root = @{ Type = 'table'; Explicit = $true; Sealed = $false; DottedCreated = $false; Children = (New-OrdDict) }
        $st = @{ Text = $norm; Len = $norm.Length; Pos = 0; Line = 1 }
        $curTable = $root
        $curPath = @()

        $headers = New-Object System.Collections.ArrayList
        $statements = New-Object System.Collections.ArrayList

        try {
            while ($true) {
                Skip-TomlWSAndComments -St $st
                if ($st.Pos -ge $st.Len) {
                    break
                }
                $stmtStartLine = $st.Line
                $ch = $st.Text[$st.Pos]
                if ($ch -eq '[') {
                    $isArray = $false
                    $st.Pos++
                    if ($st.Pos -lt $st.Len -and $st.Text[$st.Pos] -eq '[') {
                        $isArray = $true
                        $st.Pos++
                    }
                    Skip-TomlHSpace -St $st
                    $path = Read-TomlKeyPath -St $st
                    Skip-TomlHSpace -St $st
                    if ($isArray) {
                        if (($st.Pos + 1) -ge $st.Len -or $st.Text[$st.Pos] -ne ']' -or $st.Text[$st.Pos + 1] -ne ']') {
                            throw "Expected ']]' to close array-of-tables header at line $($st.Line)."
                        }
                        $st.Pos += 2
                    } else {
                        if ($st.Pos -ge $st.Len -or $st.Text[$st.Pos] -ne ']') {
                            throw "Expected ']' to close table header at line $($st.Line)."
                        }
                        $st.Pos++
                    }
                    Skip-TomlHSpace -St $st
                    Skip-TomlComment -St $st
                    if ($st.Pos -lt $st.Len) {
                        if ($st.Text[$st.Pos] -ne "`n") {
                            throw "Unexpected trailing content after table header at line $($st.Line)."
                        }
                        $st.Pos++
                        $st.Line++
                    }
                    $curTable = Navigate-TomlTableHeader -Root $root -Path $path -IsArray $isArray -Line $stmtStartLine
                    $curPath = $path
                    [void]$headers.Add(@{
                        Path = $path
                        IsArray = $isArray
                        Line = $stmtStartLine
                        LastStmtEndLine = $stmtStartLine
                    })
                } else {
                    $kPath = Read-TomlKeyPath -St $st
                    Skip-TomlHSpace -St $st
                    if ($st.Pos -ge $st.Len -or $st.Text[$st.Pos] -ne '=') {
                        throw "Expected '=' after key at line $($st.Line)."
                    }
                    $st.Pos++
                    Skip-TomlHSpace -St $st
                    $valNode = Read-TomlValue -St $st
                    $stmtEndLine = $st.Line
                    Skip-TomlHSpace -St $st
                    Skip-TomlComment -St $st
                    if ($st.Pos -lt $st.Len) {
                        if ($st.Text[$st.Pos] -ne "`n") {
                            throw "Unexpected trailing content after value at line $($st.Line)."
                        }
                        $st.Pos++
                        $st.Line++
                    }
                    Add-TomlDottedKey -Table $curTable -KeyPath $kPath -ValueNode $valNode -Line $stmtStartLine
                    if ($headers.Count -gt 0) {
                        $headers[$headers.Count - 1].LastStmtEndLine = $stmtEndLine
                    }
                    [void]$statements.Add(@{
                        TablePath = $curPath
                        KeyPath = $kPath
                        StartLine = $stmtStartLine
                        EndLine = $stmtEndLine
                    })
                }
            }
        } catch {
            throw "Invalid TOML in ${DisplayPath}: $($_.Exception.Message)"
        }

        return @{
            NormalizedText = $norm
            Root = $root
            Headers = $headers
            Statements = $statements
        }
    }

    function Test-KeyInExactList {
        param(
            [string]$Key,
            [string[]]$List
        )
        foreach ($item in $List) {
            if ($Key -ceq $item) { return $true }
        }
        return $false
    }

    function Edit-TomlMcpServers {
        param(
            [string]$RawText,
            [string]$DisplayPath,
            [string]$ServerName,
            [string]$Command,
            [string[]]$ArgsList,
            [bool]$IsUninstall,
            [bool]$RemoveLegacy
        )
        $parsed = Parse-StrictToml -RawText $RawText -DisplayPath $DisplayPath

        if ($parsed.Root.Children.ContainsKey('mcp_servers')) {
            $msNode = $parsed.Root.Children['mcp_servers']
            if ($msNode.Type -ne 'table' -and $msNode.Type -ne 'implicit_table') {
                throw "Invalid TOML in ${DisplayPath}: 'mcp_servers' is not a table."
            }
        }

        $keysToRemove = New-Object System.Collections.ArrayList
        [void]$keysToRemove.Add($ServerName)
        if ($RemoveLegacy -and ($ServerName -cne 'agent-mcp')) {
            [void]$keysToRemove.Add('agent-mcp')
        }
        $removeSet = [string[]]$keysToRemove.ToArray([string])

        $lines = $parsed.NormalizedText -split "`n"
        # Trim trailing empty split artifact if normalized text ended with \n
        if ($parsed.NormalizedText.Length -eq 0) {
            $lines = @()
        } elseif ($parsed.NormalizedText.EndsWith("`n")) {
            $lines = $lines[0..($lines.Length - 2)]
        }

        $lineCount = $lines.Length
        $removeMask = New-Object bool[] $lineCount
        $removedAny = $false

        # 1. Remove matching [mcp_servers] inline/dotted statements and root mcp_servers.<key>.* statements
        foreach ($stmt in $parsed.Statements) {
            $tp = $stmt.TablePath
            $kp = $stmt.KeyPath
            $matchKey = $null
            if ($tp.Length -eq 1 -and ($tp[0] -ceq 'mcp_servers') -and $kp.Length -ge 1) {
                $matchKey = $kp[0]
            } elseif ($tp.Length -eq 0 -and $kp.Length -ge 2 -and ($kp[0] -ceq 'mcp_servers')) {
                $matchKey = $kp[1]
            }
            if ($null -ne $matchKey -and (Test-KeyInExactList -Key $matchKey -List $removeSet)) {
                $removedAny = $true
                for ($ln = $stmt.StartLine; $ln -le $stmt.EndLine; $ln++) {
                    $removeMask[$ln - 1] = $true
                }
            }
        }

        # 2. Remove matching [mcp_servers.<key>] and [mcp_servers.<key>.*] sections
        $hdrList = $parsed.Headers
        for ($hIdx = 0; $hIdx -lt $hdrList.Count; $hIdx++) {
            $hdr = $hdrList[$hIdx]
            $hp = $hdr.Path
            if ($hp.Length -ge 2 -and ($hp[0] -ceq 'mcp_servers') -and (Test-KeyInExactList -Key $hp[1] -List $removeSet)) {
                $removedAny = $true
                $nextStart = if (($hIdx + 1) -lt $hdrList.Count) { $hdrList[$hIdx + 1].Line } else { $lineCount + 1 }
                for ($ln = $hdr.Line; $ln -le $hdr.LastStmtEndLine; $ln++) {
                    $removeMask[$ln - 1] = $true
                }
                # Check if lines between LastStmtEndLine+1 and nextStart-1 are purely blank lines
                $onlyBlank = $true
                for ($ln = ($hdr.LastStmtEndLine + 1); $ln -lt $nextStart; $ln++) {
                    if (-not [string]::IsNullOrWhiteSpace($lines[$ln - 1])) {
                        $onlyBlank = $false
                        break
                    }
                }
                if ($onlyBlank) {
                    for ($ln = ($hdr.LastStmtEndLine + 1); $ln -lt $nextStart; $ln++) {
                        $removeMask[$ln - 1] = $true
                    }
                } else {
                    # Remove a single blank line directly after LastStmtEndLine if one exists
                    if (($hdr.LastStmtEndLine + 1) -lt $nextStart -and [string]::IsNullOrWhiteSpace($lines[$hdr.LastStmtEndLine])) {
                        $removeMask[$hdr.LastStmtEndLine] = $true
                    }
                }
            }
        }

        $keptLines = New-Object System.Collections.ArrayList
        for ($i = 0; $i -lt $lineCount; $i++) {
            if (-not $removeMask[$i]) {
                [void]$keptLines.Add($lines[$i])
            }
        }

        # Trim trailing blank lines from keptLines
        while ($keptLines.Count -gt 0 -and [string]::IsNullOrWhiteSpace($keptLines[$keptLines.Count - 1])) {
            $keptLines.RemoveAt($keptLines.Count - 1)
        }
        # Trim leading blank lines only if top section was removed
        if ($removedAny -and $keptLines.Count -gt 0 -and [string]::IsNullOrWhiteSpace($keptLines[0]) -and ($lineCount -gt 0 -and $removeMask[0])) {
            while ($keptLines.Count -gt 0 -and [string]::IsNullOrWhiteSpace($keptLines[0])) {
                $keptLines.RemoveAt(0)
            }
        }

        $bodyText = if ($keptLines.Count -gt 0) { ($keptLines.ToArray([string]) -join "`n") + "`n" } else { "" }

        if ($IsUninstall) {
            if (-not $removedAny) {
                return @{ Changed = $false; Content = $parsed.NormalizedText }
            }
            if ($bodyText.Length -gt 0) {
                [void](Parse-StrictToml -RawText $bodyText -DisplayPath $DisplayPath)
            }
            return @{ Changed = $true; Content = $bodyText }
        }

        $snippet = Build-TomlSnippet -ServerName $ServerName -Command $Command -ArgsList $ArgsList
        $newText = if ($bodyText.Length -gt 0) {
            $bodyText + "`n" + $snippet
        } else {
            $snippet
        }
        [void](Parse-StrictToml -RawText $newText -DisplayPath $DisplayPath)
        $changed = ($newText -cne $parsed.NormalizedText)
        return @{ Changed = $changed; Content = $newText }
    }

    function Build-TomlSnippet {
        param(
            [string]$ServerName,
            [string]$Command,
            [string[]]$ArgsList
        )
        $fmtKey = Format-TomlKey -Key $ServerName
        $fmtCmd = Format-TomlString -Value $Command
        $argTokens = New-Object System.Collections.ArrayList
        foreach ($a in $ArgsList) {
            [void]$argTokens.Add((Format-TomlString -Value $a))
        }
        $argsJoined = ($argTokens.ToArray([string])) -join ', '
        return ("[mcp_servers.{0}]`ncommand = {1}`nargs = [{2}]`n" -f $fmtKey, $fmtCmd, $argsJoined)
    }

    # --- Payload builders ---

    function Build-CommandPayload {
        param(
            [string]$Transport,
            [string]$WslDistro,
            [string]$SshTarget,
            [string]$SshPort,
            [string]$Container,
            [bool]$ReadOnly,
            [bool]$ReadWrite,
            [string]$HolderPrefix
        )
        $mcpArgs = New-Object System.Collections.ArrayList
        [void]$mcpArgs.Add('agent-devcontainers-orchestrator-mcp')
        if ($ReadOnly) {
            [void]$mcpArgs.Add('--ro')
        } elseif ($ReadWrite) {
            [void]$mcpArgs.Add('--rw')
        }
        if (-not [string]::IsNullOrEmpty($HolderPrefix)) {
            [void]$mcpArgs.Add('--holder-prefix')
            [void]$mcpArgs.Add($HolderPrefix)
        }

        $cmd = ''
        $cmdArgs = New-Object System.Collections.ArrayList
        switch ($Transport) {
            'wsl' {
                $cmd = 'wsl.exe'
                if (-not [string]::IsNullOrEmpty($WslDistro)) {
                    [void]$cmdArgs.Add('-d')
                    [void]$cmdArgs.Add($WslDistro)
                }
                [void]$cmdArgs.Add('-e')
                [void]$cmdArgs.Add('docker')
                [void]$cmdArgs.Add('exec')
                [void]$cmdArgs.Add('-i')
                [void]$cmdArgs.Add($Container)
                break
            }
            'docker' {
                $cmd = 'docker'
                [void]$cmdArgs.Add('exec')
                [void]$cmdArgs.Add('-i')
                [void]$cmdArgs.Add($Container)
                break
            }
            'ssh' {
                $cmd = 'ssh'
                [void]$cmdArgs.Add('-T')
                if (-not [string]::IsNullOrEmpty($SshPort)) {
                    [void]$cmdArgs.Add('-p')
                    [void]$cmdArgs.Add($SshPort)
                }
                [void]$cmdArgs.Add($SshTarget)
                [void]$cmdArgs.Add('docker')
                [void]$cmdArgs.Add('exec')
                [void]$cmdArgs.Add('-i')
                [void]$cmdArgs.Add($Container)
                break
            }
        }
        foreach ($ma in $mcpArgs) {
            [void]$cmdArgs.Add($ma)
        }
        return @{
            Command = $cmd
            Args = [string[]]$cmdArgs.ToArray([string])
        }
    }

    function New-ServerEntryObj {
        param(
            [string]$Format,
            [string]$Command,
            [string[]]$ArgsList
        )
        if ($Format -eq 'servers') {
            return [PSCustomObject]([ordered]@{
                type = 'stdio'
                command = $Command
                args = [string[]]$ArgsList
            })
        }
        return [PSCustomObject]([ordered]@{
            command = $Command
            args = [string[]]$ArgsList
        })
    }

    function Build-AntigravityPluginObjects {
        param(
            [string]$ServerName,
            [string]$Command,
            [string[]]$ArgsList
        )
        $pluginManifest = [PSCustomObject]([ordered]@{
            name = 'agent-devcontainers-orchestrator'
            displayName = 'Agent Devcontainers Orchestrator'
            version = '1.0.5'
            description = 'Isolated devcontainer slot pool orchestrator and security sandbox MCP server'
            mcpServers = './mcp_config.json'
        })
        $serversObj = [PSCustomObject]@{}
        Set-JsonProperty -Obj $serversObj -Key $ServerName -Value (New-ServerEntryObj -Format 'mcpServers' -Command $Command -ArgsList $ArgsList)
        $mcpConfig = [PSCustomObject]([ordered]@{
            mcpServers = $serversObj
        })
        return @{
            'plugin.json' = $pluginManifest
            'mcp_config.json' = $mcpConfig
        }
    }

    function Build-ClaudeCodePluginObjects {
        param(
            [string]$ServerName,
            [string]$Command,
            [string[]]$ArgsList
        )
        $pluginManifest = [PSCustomObject]([ordered]@{
            name = 'agent-devcontainers-orchestrator'
            version = '1.0.5'
            description = 'Isolated devcontainer slot pool orchestrator and security sandbox MCP server'
        })
        $serversObj = [PSCustomObject]@{}
        Set-JsonProperty -Obj $serversObj -Key $ServerName -Value (New-ServerEntryObj -Format 'mcpServers' -Command $Command -ArgsList $ArgsList)
        $mcpJson = [PSCustomObject]([ordered]@{
            mcpServers = $serversObj
        })
        return @{
            '.claude-plugin/plugin.json' = $pluginManifest
            '.mcp.json' = $mcpJson
        }
    }

    # --- CLI Argument Parsing ---

    $transport = 'auto'
    $transportExplicit = $false
    $wslDistro = $null
    $sshTarget = $null
    $sshPort = $null
    $container = 'devcontainer-orchestrator'
    $serverNameOverride = $null
    $flagRo = $false
    $flagRw = $false
    $holderPrefix = $null
    $clients = New-Object System.Collections.ArrayList
    $clientSeen = New-OrdDict
    $modeOverride = $null
    $targetPath = $null
    $formatOverride = $null
    $flagPrint = $false
    $flagDryRun = $false
    $flagYes = $false
    $flagUninstall = $false
    $flagRemoveLegacy = $false

    $validClients = @('antigravity', 'claude-code', 'cursor', 'windsurf', 'claude-desktop', 'gemini-cli', 'vscode', 'codex')

    try {
        $i = 0
        while ($i -lt $args.Length) {
            $arg = [string]$args[$i]
            if ($arg -eq '-h' -or $arg -eq '--help') {
                Show-Usage
                Exit-WithCode 0
                return
            }

            $flagName = $arg
            $hasInlineVal = $false
            $inlineVal = ''
            if ($arg.StartsWith('--') -and $arg.Contains('=')) {
                $eqIdx = $arg.IndexOf('=')
                $flagName = $arg.Substring(0, $eqIdx)
                $inlineVal = $arg.Substring($eqIdx + 1)
                $hasInlineVal = $true
            }

            switch ($flagName) {
                '--transport' {
                    $val = if ($hasInlineVal) { $inlineVal } else {
                        if (($i + 1) -ge $args.Length) { throw "Missing value for --transport." }
                        $i++
                        [string]$args[$i]
                    }
                    Assert-SafeFlagValue -Flag '--transport' -Value $val
                    if ($val -cnotin @('auto', 'docker', 'wsl', 'ssh')) {
                        throw "Invalid --transport '$val'. Allowed: auto, docker, wsl, ssh."
                    }
                    $transport = $val
                    $transportExplicit = $true
                    break
                }
                '--wsl-distro' {
                    $val = if ($hasInlineVal) { $inlineVal } else {
                        if (($i + 1) -ge $args.Length) { throw "Missing value for --wsl-distro." }
                        $i++
                        [string]$args[$i]
                    }
                    Assert-SafeFlagValue -Flag '--wsl-distro' -Value $val
                    $wslDistro = $val
                    break
                }
                '--ssh' {
                    $val = if ($hasInlineVal) { $inlineVal } else {
                        if (($i + 1) -ge $args.Length) { throw "Missing value for --ssh." }
                        $i++
                        [string]$args[$i]
                    }
                    Assert-SafeFlagValue -Flag '--ssh' -Value $val
                    if ($val.StartsWith('-')) {
                        throw "Invalid --ssh target '$val': cannot start with '-'."
                    }
                    $sshTarget = $val
                    break
                }
                '--ssh-port' {
                    $val = if ($hasInlineVal) { $inlineVal } else {
                        if (($i + 1) -ge $args.Length) { throw "Missing value for --ssh-port." }
                        $i++
                        [string]$args[$i]
                    }
                    Assert-SafeFlagValue -Flag '--ssh-port' -Value $val
                    if ($val -notmatch '^\d+$') {
                        throw "Invalid --ssh-port '$val': must be an integer in 1..65535."
                    }
                    $portNum = 0
                    if (-not [int]::TryParse($val, [ref]$portNum) -or $portNum -lt 1 -or $portNum -gt 65535) {
                        throw "Invalid --ssh-port '$val': must be in 1..65535."
                    }
                    $sshPort = $val
                    break
                }
                '--container' {
                    $val = if ($hasInlineVal) { $inlineVal } else {
                        if (($i + 1) -ge $args.Length) { throw "Missing value for --container." }
                        $i++
                        [string]$args[$i]
                    }
                    Assert-SafeFlagValue -Flag '--container' -Value $val
                    $container = $val
                    break
                }
                '--server-name' {
                    $val = if ($hasInlineVal) { $inlineVal } else {
                        if (($i + 1) -ge $args.Length) { throw "Missing value for --server-name." }
                        $i++
                        [string]$args[$i]
                    }
                    Assert-SafeFlagValue -Flag '--server-name' -Value $val
                    $serverNameOverride = $val
                    break
                }
                '--holder-prefix' {
                    $val = if ($hasInlineVal) { $inlineVal } else {
                        if (($i + 1) -ge $args.Length) { throw "Missing value for --holder-prefix." }
                        $i++
                        [string]$args[$i]
                    }
                    Assert-SafeFlagValue -Flag '--holder-prefix' -Value $val
                    $holderPrefix = $val
                    break
                }
                '--client' {
                    $val = if ($hasInlineVal) { $inlineVal } else {
                        if (($i + 1) -ge $args.Length) { throw "Missing value for --client." }
                        $i++
                        [string]$args[$i]
                    }
                    Assert-SafeFlagValue -Flag '--client' -Value $val
                    if ($val -cnotin $validClients) {
                        throw "Unknown --client '$val'. Allowed: $($validClients -join ', ')."
                    }
                    if (-not $clientSeen.ContainsKey($val)) {
                        $clientSeen[$val] = $true
                        [void]$clients.Add($val)
                    }
                    break
                }
                '--mode' {
                    $val = if ($hasInlineVal) { $inlineVal } else {
                        if (($i + 1) -ge $args.Length) { throw "Missing value for --mode." }
                        $i++
                        [string]$args[$i]
                    }
                    Assert-SafeFlagValue -Flag '--mode' -Value $val
                    if ($val -cnotin @('plugin', 'config')) {
                        throw "Invalid --mode '$val'. Allowed: plugin, config."
                    }
                    $modeOverride = $val
                    break
                }
                '--target' {
                    $val = if ($hasInlineVal) { $inlineVal } else {
                        if (($i + 1) -ge $args.Length) { throw "Missing value for --target." }
                        $i++
                        [string]$args[$i]
                    }
                    Assert-SafeFlagValue -Flag '--target' -Value $val
                    $targetPath = $val
                    break
                }
                '--format' {
                    $val = if ($hasInlineVal) { $inlineVal } else {
                        if (($i + 1) -ge $args.Length) { throw "Missing value for --format." }
                        $i++
                        [string]$args[$i]
                    }
                    Assert-SafeFlagValue -Flag '--format' -Value $val
                    if ($val -cnotin @('mcpServers', 'servers', 'toml', 'json', 'plugin')) {
                        throw "Invalid --format '$val'. Allowed: mcpServers, servers, toml, json, plugin."
                    }
                    $formatOverride = $val
                    break
                }
                '--ro' {
                    if ($hasInlineVal) { throw "Flag --ro does not accept a value." }
                    $flagRo = $true
                    break
                }
                '--rw' {
                    if ($hasInlineVal) { throw "Flag --rw does not accept a value." }
                    $flagRw = $true
                    break
                }
                '--print' {
                    if ($hasInlineVal) { throw "Flag --print does not accept a value." }
                    $flagPrint = $true
                    break
                }
                '--dry-run' {
                    if ($hasInlineVal) { throw "Flag --dry-run does not accept a value." }
                    $flagDryRun = $true
                    break
                }
                '--yes' {
                    if ($hasInlineVal) { throw "Flag --yes does not accept a value." }
                    $flagYes = $true
                    break
                }
                '-y' {
                    if ($hasInlineVal) { throw "Flag -y does not accept a value." }
                    $flagYes = $true
                    break
                }
                '--uninstall' {
                    if ($hasInlineVal) { throw "Flag --uninstall does not accept a value." }
                    $flagUninstall = $true
                    break
                }
                '--remove-legacy-name' {
                    if ($hasInlineVal) { throw "Flag --remove-legacy-name does not accept a value." }
                    $flagRemoveLegacy = $true
                    break
                }
                default {
                    throw "Unknown or unexpected argument: $arg"
                }
            }
            $i++
        }

        # --- Semantic CLI validation ---
        if ($flagRo -and $flagRw) {
            throw "Flags --ro and --rw are mutually exclusive."
        }
        if ($null -ne $wslDistro -and $transportExplicit -and ($transport -cne 'auto' -and $transport -cne 'wsl')) {
            throw "Flag --wsl-distro conflicts with --transport $transport."
        }
        if ($null -ne $sshTarget -and $transportExplicit -and ($transport -cne 'auto' -and $transport -cne 'ssh')) {
            throw "Flag --ssh conflicts with --transport $transport."
        }
        if ($null -ne $sshTarget -and $null -ne $wslDistro) {
            throw "Flags --ssh and --wsl-distro are mutually exclusive."
        }

        $effectiveTransport = $transport
        if ($effectiveTransport -ceq 'auto') {
            if ($null -ne $sshTarget) {
                $effectiveTransport = 'ssh'
            } elseif ($null -ne $wslDistro) {
                $effectiveTransport = 'wsl'
            } elseif (Get-IsWindowsHost) {
                $wslCmd = Get-Command 'wsl.exe' -ErrorAction SilentlyContinue
                if ($null -ne $wslCmd) {
                    $effectiveTransport = 'wsl'
                } else {
                    $effectiveTransport = 'docker'
                }
            } else {
                $effectiveTransport = 'docker'
            }
        }

        if ($effectiveTransport -ceq 'ssh' -and $null -eq $sshTarget) {
            throw "Transport 'ssh' requires --ssh <user@host>."
        }
        if ($null -ne $sshPort -and $effectiveTransport -cne 'ssh') {
            throw "Flag --ssh-port is only valid with ssh transport."
        }

        if ($flagPrint -and $flagUninstall) {
            throw "Flags --print and --uninstall are mutually exclusive."
        }
        if ($flagPrint -and $null -ne $targetPath) {
            throw "Flags --print and --target are mutually exclusive."
        }
        if ($null -ne $targetPath -and $clients.Count -gt 0) {
            throw "Flags --target and --client are mutually exclusive."
        }
        if ($null -ne $targetPath -and $modeOverride -ceq 'plugin') {
            throw "Flag --target cannot be combined with --mode plugin."
        }
        if ($null -ne $formatOverride) {
            if ($flagPrint) {
                # All 5 formats allowed for --print; plugin restricted below
            } elseif ($null -ne $targetPath) {
                if ($formatOverride -cnotin @('mcpServers', 'servers', 'toml')) {
                    throw "Format '$formatOverride' is not valid with --target. Allowed: mcpServers, servers, toml."
                }
            } else {
                throw "Flag --format is only allowed with --target or --print."
            }
        }

        $payload = Build-CommandPayload -Transport $effectiveTransport -WslDistro $wslDistro -SshTarget $sshTarget -SshPort $sshPort -Container $container -ReadOnly $flagRo -ReadWrite $flagRw -HolderPrefix $holderPrefix

        # --- --print mode ---
        if ($flagPrint) {
            if ($clients.Count -gt 1) {
                throw "Flag --print accepts at most one --client."
            }
            $printClient = if ($clients.Count -eq 1) { [string]$clients[0] } else { $null }
            if ($modeOverride -ceq 'plugin' -and $null -ne $printClient -and $printClient -cnotin @('antigravity', 'claude-code')) {
                throw "Client '$printClient' does not support plugin mode."
            }

            $effFmt = $formatOverride
            if ($null -eq $effFmt) {
                if ($printClient -ceq 'vscode') {
                    $effFmt = 'servers'
                } elseif ($printClient -ceq 'codex') {
                    $effFmt = 'toml'
                } elseif ($printClient -cnotin @('antigravity', 'claude-code')) {
                    if ($modeOverride -ceq 'plugin') {
                        $effFmt = 'plugin'
                    } else {
                        $effFmt = 'json'
                    }
                } elseif ($modeOverride -ceq 'config') {
                    $effFmt = 'mcpServers'
                } else {
                    $effFmt = 'plugin'
                }
            }

            if ($effFmt -ceq 'plugin' -and $modeOverride -ceq 'config') {
                throw "--format plugin conflicts with --mode config."
            }
            if ($effFmt -ceq 'plugin' -and $null -ne $printClient -and $printClient -cnotin @('antigravity', 'claude-code')) {
                throw "Format 'plugin' is only supported for antigravity and claude-code."
            }

            $printServerName = if ($null -ne $serverNameOverride) {
                $serverNameOverride
            } elseif ($effFmt -ceq 'plugin' -and ($null -eq $printClient -or $printClient -ceq 'antigravity')) {
                'mcp'
            } elseif ($printClient -ceq 'antigravity' -and $modeOverride -ceq 'plugin') {
                'mcp'
            } else {
                'agent-devcontainers-orchestrator-mcp'
            }

            if ($effFmt -ceq 'toml') {
                $outText = Build-TomlSnippet -ServerName $printServerName -Command $payload.Command -ArgsList $payload.Args
                Write-Output $outText.TrimEnd("`n")
            } elseif ($effFmt -ceq 'servers') {
                $srvMap = [PSCustomObject]@{}
                Set-JsonProperty -Obj $srvMap -Key $printServerName -Value (New-ServerEntryObj -Format 'servers' -Command $payload.Command -ArgsList $payload.Args)
                $outObj = [PSCustomObject]([ordered]@{ servers = $srvMap })
                Write-Output (ConvertTo-CleanJson -Obj $outObj).TrimEnd("`n")
            } elseif ($effFmt -ceq 'plugin') {
                if ($printClient -ceq 'claude-code') {
                    $files = Build-ClaudeCodePluginObjects -ServerName $printServerName -Command $payload.Command -ArgsList $payload.Args
                    $outObj = [PSCustomObject]([ordered]@{
                        '.claude-plugin/plugin.json' = $files['.claude-plugin/plugin.json']
                        '.mcp.json' = $files['.mcp.json']
                    })
                } else {
                    $files = Build-AntigravityPluginObjects -ServerName $printServerName -Command $payload.Command -ArgsList $payload.Args
                    $outObj = [PSCustomObject]([ordered]@{
                        'plugin.json' = $files['plugin.json']
                        'mcp_config.json' = $files['mcp_config.json']
                    })
                }
                Write-Output (ConvertTo-CleanJson -Obj $outObj).TrimEnd("`n")
            } else {
                # json / mcpServers
                $srvMap = [PSCustomObject]@{}
                Set-JsonProperty -Obj $srvMap -Key $printServerName -Value (New-ServerEntryObj -Format 'mcpServers' -Command $payload.Command -ArgsList $payload.Args)
                $outObj = [PSCustomObject]([ordered]@{ mcpServers = $srvMap })
                Write-Output (ConvertTo-CleanJson -Obj $outObj).TrimEnd("`n")
            }

            Exit-WithCode 0
            return
        }

        # --- Resolve target plan ---
        $registry = Get-ClientRegistry
        $targets = New-Object System.Collections.ArrayList
        $isAutoDetect = $false

        if ($null -ne $targetPath) {
            $tFmt = if ($null -ne $formatOverride) { $formatOverride } else { 'mcpServers' }
            $sName = if ($null -ne $serverNameOverride) { $serverNameOverride } else { 'agent-devcontainers-orchestrator-mcp' }
            [void]$targets.Add(@{
                Client = 'custom'
                Mode = 'config'
                Format = $tFmt
                Path = $targetPath
                PluginDir = $null
                ServerName = $sName
            })
        } elseif ($clients.Count -gt 0) {
            foreach ($cName in $clients) {
                $cDef = $registry[$cName]
                $effMode = if ($null -ne $modeOverride) { $modeOverride } else { $cDef.DefaultMode }
                if ($effMode -ceq 'plugin' -and (-not $cDef.SupportsPlugin)) {
                    throw "Client '$cName' does not support plugin mode."
                }
                $sName = if ($null -ne $serverNameOverride) {
                    $serverNameOverride
                } elseif ($effMode -ceq 'plugin' -and $cName -ceq 'antigravity') {
                    'mcp'
                } else {
                    'agent-devcontainers-orchestrator-mcp'
                }
                [void]$targets.Add(@{
                    Client = $cName
                    Mode = $effMode
                    Format = $cDef.ConfigFormat
                    Path = if ($effMode -ceq 'plugin') { $cDef.PluginDir } else { $cDef.ConfigPath }
                    PluginDir = $cDef.PluginDir
                    ServerName = $sName
                })
            }
        } else {
            $isAutoDetect = $true
            foreach ($cName in $registry.Keys) {
                $cDef = $registry[$cName]
                if (-not (Test-ClientDetected -ClientDef $cDef)) {
                    continue
                }
                $effMode = if ($null -ne $modeOverride) { $modeOverride } else { $cDef.DefaultMode }
                if ($effMode -ceq 'plugin' -and (-not $cDef.SupportsPlugin)) {
                    continue
                }
                $sName = if ($null -ne $serverNameOverride) {
                    $serverNameOverride
                } elseif ($effMode -ceq 'plugin' -and $cName -ceq 'antigravity') {
                    'mcp'
                } else {
                    'agent-devcontainers-orchestrator-mcp'
                }
                [void]$targets.Add(@{
                    Client = $cName
                    Mode = $effMode
                    Format = $cDef.ConfigFormat
                    Path = if ($effMode -ceq 'plugin') { $cDef.PluginDir } else { $cDef.ConfigPath }
                    PluginDir = $cDef.PluginDir
                    ServerName = $sName
                })
            }
            if ($targets.Count -eq 0) {
                if ($flagUninstall) {
                    Write-Output "No supported MCP clients detected; nothing to uninstall."
                    Exit-WithCode 0
                    return
                }
                throw "No supported MCP clients detected. Pass --client <name> or --target <path>."
            }
        }

        if ($isAutoDetect) {
            Write-Output "Detected MCP clients:"
            foreach ($t in $targets) {
                Write-Output ("  - {0} (mode: {1}, path: {2})" -f $t.Client, $t.Mode, $t.Path)
            }
        }

        # --- Plan & strictly validate all targets BEFORE any confirmation or disk writes ---
        $plannedActions = New-Object System.Collections.ArrayList

        foreach ($t in $targets) {
            if ($t.Mode -ceq 'plugin') {
                $pDir = $t.PluginDir
                if ($flagUninstall) {
                    $exists = Test-Path -LiteralPath $pDir -PathType Container
                    [void]$plannedActions.Add(@{
                        Kind = 'plugin_uninstall'
                        Client = $t.Client
                        PluginDir = $pDir
                        Exists = $exists
                    })
                } else {
                    if ($t.Client -ceq 'claude-code') {
                        $objs = Build-ClaudeCodePluginObjects -ServerName $t.ServerName -Command $payload.Command -ArgsList $payload.Args
                        $fileList = @(
                            @{ Rel = '.claude-plugin/plugin.json'; Full = (Join-Paths @($pDir, '.claude-plugin', 'plugin.json')); Content = (ConvertTo-CleanJson -Obj $objs['.claude-plugin/plugin.json']) },
                            @{ Rel = '.mcp.json'; Full = (Join-Path $pDir '.mcp.json'); Content = (ConvertTo-CleanJson -Obj $objs['.mcp.json']) }
                        )
                    } else {
                        $objs = Build-AntigravityPluginObjects -ServerName $t.ServerName -Command $payload.Command -ArgsList $payload.Args
                        $fileList = @(
                            @{ Rel = 'plugin.json'; Full = (Join-Path $pDir 'plugin.json'); Content = (ConvertTo-CleanJson -Obj $objs['plugin.json']) },
                            @{ Rel = 'mcp_config.json'; Full = (Join-Path $pDir 'mcp_config.json'); Content = (ConvertTo-CleanJson -Obj $objs['mcp_config.json']) }
                        )
                    }
                    foreach ($pf in $fileList) {
                        if (Test-Path -LiteralPath $pf.Full -PathType Leaf) {
                            $existingRaw = Read-Utf8Text -Path $pf.Full
                            [void](Parse-StrictJsonObject -RawText $existingRaw -DisplayPath $pf.Full)
                        }
                    }
                    [void]$plannedActions.Add(@{
                        Kind = 'plugin_install'
                        Client = $t.Client
                        PluginDir = $pDir
                        Files = $fileList
                    })
                }
            } else {
                # config / --target mode
                $cfgPath = $t.Path
                $fileExists = Test-Path -LiteralPath $cfgPath -PathType Leaf
                $rawText = if ($fileExists) { Read-Utf8Text -Path $cfgPath } else { '' }

                if ($t.Format -ceq 'toml') {
                    if ($flagUninstall -and (-not $fileExists)) {
                        [void]$plannedActions.Add(@{
                            Kind = 'config_noop'
                            Client = $t.Client
                            Path = $cfgPath
                            Reason = 'missing'
                        })
                    } else {
                        $editRes = Edit-TomlMcpServers -RawText $rawText -DisplayPath $cfgPath -ServerName $t.ServerName -Command $payload.Command -ArgsList $payload.Args -IsUninstall $flagUninstall -RemoveLegacy $flagRemoveLegacy
                        [void]$plannedActions.Add(@{
                            Kind = if ($flagUninstall) { 'config_uninstall' } else { 'config_install' }
                            Client = $t.Client
                            Path = $cfgPath
                            Format = 'toml'
                            FileExists = $fileExists
                            Changed = $editRes.Changed
                            Content = $editRes.Content
                        })
                    }
                } else {
                    # JSON (mcpServers or servers)
                    if ($flagUninstall -and (-not $fileExists)) {
                        [void]$plannedActions.Add(@{
                            Kind = 'config_noop'
                            Client = $t.Client
                            Path = $cfgPath
                            Reason = 'missing'
                        })
                    } else {
                        $rootObj = Parse-StrictJsonObject -RawText $rawText -DisplayPath $cfgPath
                        $rootKey = if ($t.Format -ceq 'servers') { 'servers' } else { 'mcpServers' }
                        if ($flagUninstall) {
                            $removed = $false
                            $prop = $rootObj.PSObject.Properties[$rootKey]
                            if ($null -ne $prop) {
                                $val = $prop.Value
                                if ($null -eq $val -or $val -is [array] -or $val -isnot [System.Management.Automation.PSCustomObject]) {
                                    throw "Invalid JSON property '$rootKey' in ${cfgPath}: expected JSON object."
                                }
                                if (Remove-JsonPropertyCaseExact -Obj $val -Key $t.ServerName) {
                                    $removed = $true
                                }
                                if ($flagRemoveLegacy -and ($t.ServerName -cne 'agent-mcp')) {
                                    if (Remove-JsonPropertyCaseExact -Obj $val -Key 'agent-mcp') {
                                        $removed = $true
                                    }
                                }
                            }
                            $newJson = if ($removed) { ConvertTo-CleanJson -Obj $rootObj } else { $rawText }
                            [void]$plannedActions.Add(@{
                                Kind = 'config_uninstall'
                                Client = $t.Client
                                Path = $cfgPath
                                Format = $t.Format
                                FileExists = $fileExists
                                Changed = $removed
                                Content = $newJson
                            })
                        } else {
                            $containerObj = Get-OrCreateJsonContainer -Root $rootObj -RootKey $rootKey -DisplayPath $cfgPath
                            if ($flagRemoveLegacy -and ($t.ServerName -cne 'agent-mcp')) {
                                [void](Remove-JsonPropertyCaseExact -Obj $containerObj -Key 'agent-mcp')
                            }
                            $entryObj = New-ServerEntryObj -Format $t.Format -Command $payload.Command -ArgsList $payload.Args
                            Set-JsonProperty -Obj $containerObj -Key $t.ServerName -Value $entryObj
                            $newJson = ConvertTo-CleanJson -Obj $rootObj
                            $changed = (-not $fileExists) -or ($newJson -cne (Normalize-LF -Text $rawText))
                            [void]$plannedActions.Add(@{
                                Kind = 'config_install'
                                Client = $t.Client
                                Path = $cfgPath
                                Format = $t.Format
                                FileExists = $fileExists
                                Changed = $changed
                                Content = $newJson
                            })
                        }
                    }
                }
            }
        }

        # --- --dry-run output ---
        if ($flagDryRun) {
            foreach ($act in $plannedActions) {
                switch ($act.Kind) {
                    'plugin_install' {
                        Write-Output ("[dry-run] Install plugin for {0} at {1}" -f $act.Client, $act.PluginDir)
                        foreach ($pf in $act.Files) {
                            Write-Output ("--- {0} ---" -f $pf.Full)
                            Write-Output $pf.Content.TrimEnd("`n")
                        }
                    }
                    'plugin_uninstall' {
                        if ($act.Exists) {
                            Write-Output ("[dry-run] Remove plugin directory for {0}: {1}" -f $act.Client, $act.PluginDir)
                        } else {
                            Write-Output ("[dry-run] Plugin directory already absent for {0}: {1}" -f $act.Client, $act.PluginDir)
                        }
                    }
                    'config_install' {
                        Write-Output ("[dry-run] Write {0} config: {1}" -f $act.Client, $act.Path)
                        Write-Output ("--- {0} ---" -f $act.Path)
                        Write-Output $act.Content.TrimEnd("`n")
                    }
                    'config_uninstall' {
                        if ($act.Changed) {
                            Write-Output ("[dry-run] Remove server entry from {0}: {1}" -f $act.Client, $act.Path)
                            Write-Output ("--- {0} ---" -f $act.Path)
                            Write-Output $act.Content.TrimEnd("`n")
                        } else {
                            Write-Output ("[dry-run] No matching entry to remove in {0}: {1}" -f $act.Client, $act.Path)
                        }
                    }
                    'config_noop' {
                        Write-Output ("[dry-run] Config file absent for {0}: {1}" -f $act.Client, $act.Path)
                    }
                }
            }
            if ($flagRemoveLegacy) {
                $hasPlugin = $false
                foreach ($t in $targets) {
                    if ($t.Mode -ceq 'plugin') { $hasPlugin = $true; break }
                }
                if ($hasPlugin) {
                    Write-Output "Note: plugin mode leaves global configs untouched. Run with --mode config --remove-legacy-name to remove legacy agent-mcp entries."
                }
            }
            Exit-WithCode 0
            return
        }

        # --- Confirmation prompt in auto-detect mode ---
        if ($isAutoDetect -and (-not $flagYes)) {
            $isInteractive = $false
            try {
                $isInteractive = (-not [Console]::IsInputRedirected) -and [Environment]::UserInteractive
            } catch {
                $isInteractive = $false
            }
            if (-not $isInteractive) {
                throw "Non-interactive session without --yes. Pass --yes (-y) or --client <name>."
            }
            $answer = Read-Host "Proceed? [y/N]"
            if ($answer -notin @('y', 'Y', 'yes', 'YES', 'Yes')) {
                Write-Err "Aborted."
                Exit-WithCode 1
                return
            }
        }

        # --- Execute writes / removals ---
        foreach ($act in $plannedActions) {
            switch ($act.Kind) {
                'plugin_install' {
                    foreach ($pf in $act.Files) {
                        $existingSame = $false
                        if (Test-Path -LiteralPath $pf.Full -PathType Leaf) {
                            $curContent = Read-Utf8Text -Path $pf.Full
                            if ($curContent -ceq $pf.Content) {
                                $existingSame = $true
                            }
                        }
                        if (-not $existingSame) {
                            Write-AtomicFile -Path $pf.Full -Content $pf.Content -CreateBackup $true
                        }
                    }
                    Write-Output ("Installed plugin for {0} at {1}" -f $act.Client, $act.PluginDir)
                }
                'plugin_uninstall' {
                    if ($act.Exists) {
                        Remove-Item -LiteralPath $act.PluginDir -Recurse -Force
                        Write-Output ("Removed plugin directory for {0}: {1}" -f $act.Client, $act.PluginDir)
                    } else {
                        Write-Output ("Plugin directory already absent for {0}: {1}" -f $act.Client, $act.PluginDir)
                    }
                }
                'config_install' {
                    if ($act.Changed) {
                        Write-AtomicFile -Path $act.Path -Content $act.Content -CreateBackup $true
                        Write-Output ("Updated {0} config: {1}" -f $act.Client, $act.Path)
                    } else {
                        Write-Output ("Config already up to date for {0}: {1}" -f $act.Client, $act.Path)
                    }
                }
                'config_uninstall' {
                    if ($act.Changed) {
                        Write-AtomicFile -Path $act.Path -Content $act.Content -CreateBackup $true
                        Write-Output ("Removed server entry from {0}: {1}" -f $act.Client, $act.Path)
                    } else {
                        Write-Output ("No matching entry found for {0}: {1}" -f $act.Client, $act.Path)
                    }
                }
                'config_noop' {
                    Write-Output ("Config file absent for {0}: {1}" -f $act.Client, $act.Path)
                }
            }
        }

        if ($flagRemoveLegacy) {
            $hasPlugin = $false
            foreach ($t in $targets) {
                if ($t.Mode -ceq 'plugin') { $hasPlugin = $true; break }
            }
            if ($hasPlugin) {
                Write-Output "Note: plugin mode leaves global configs untouched. Run with --mode config --remove-legacy-name to remove legacy agent-mcp entries."
            }
        }

        Exit-WithCode 0
    } catch {
        Write-Err ("ERROR: " + $_.Exception.Message)
        Exit-WithCode 1
    }
} @args
