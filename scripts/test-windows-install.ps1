param(
    [Parameter(Mandatory=$true)][string]$Arch,
    [Parameter(Mandatory=$true)][string]$Commit,
    [ValidateSet('all', 'ps5', 'ps7', 'x64')][string]$Engine = 'all',
    [ValidateRange(1, 20)][int]$Repeat = 1,
    [ValidateRange(0, 1000)][int]$StartupProbes = 0,
    [ValidateRange(0, 2000)][int]$StdioProbes = 0,
    [ValidatePattern('^(|[0-9a-f]{40})$')][string]$PackageCommit = ''
)
$ErrorActionPreference = 'Stop'
$temporaryBase = [IO.Path]::GetTempPath()
$root = Join-Path $temporaryBase ('devtools-install-check-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $root | Out-Null
$releases = Join-Path $root 'release files 한글'
$installer = Join-Path $PWD 'scripts/install.ps1'
$oldVersion = $env:VERSION; $oldCommit = $env:COMMIT; $oldOutput = $env:OUTPUT_DIR; $oldOS = $env:TARGET_OS; $oldArch = $env:TARGET_ARCH
$originalUserPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$originalMachinePath = [Environment]::GetEnvironmentVariable('Path', 'Machine')
$oldInstallerFixture = $env:DEVTOOLS_INSTALLER_FIXTURE
$bootstrapBin = Join-Path ([Environment]::GetFolderPath('LocalApplicationData')) 'Programs\devtools\bin'
$bootstrapOwned = $false
$completionFile = Join-Path ([Environment]::GetFolderPath('LocalApplicationData')) 'Programs\devtools\completion\powershell.ps1'
$completionProfiles = @('WindowsPowerShell', 'PowerShell') | ForEach-Object { Join-Path ([Environment]::GetFolderPath('MyDocuments')) ($_ + '\profile.ps1') }
$completionBackup = @(@($completionFile) + $completionProfiles | ForEach-Object {
    @{ path = $_; existed = [IO.File]::Exists($_); bytes = $(if ([IO.File]::Exists($_)) { [IO.File]::ReadAllBytes($_) } else { $null }) }
})
$completionSnapshot = $completionBackup
function Require([bool]$Condition, [string]$Message) { if (-not $Condition) { throw $Message } }
function Require-Completion([string]$Shell, [string]$Directory) {
    foreach ($entry in $completionSnapshot) {
        Require ([IO.File]::Exists($entry.path) -eq $entry.existed) 'Installer/update created or deleted completion settings.'
        if ($entry.existed) {
            Require ([Convert]::ToBase64String([IO.File]::ReadAllBytes($entry.path)) -ceq [Convert]::ToBase64String($entry.bytes)) 'Installer/update modified completion settings.'
        }
    }
    $savedPath = $env:PATH
    try {
        $env:PATH = $Directory + ';' + $savedPath
        $probe = Invoke-Json $Shell @('-NoLogo', '-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-Command', '$generated=devtools completion powershell | Out-String; $generationExit=$LASTEXITCODE; $generated | Invoke-Expression; $line="devtools command "; $timer=[Diagnostics.Stopwatch]::StartNew(); $names=@([Management.Automation.CommandCompletion]::CompleteInput($line,$line.Length,$null).CompletionMatches | ForEach-Object { $_.ListItemText }); $timer.Stop(); [pscustomobject]@{registered=($names -contains "list");generation_exit=$generationExit;script_loaded=($null -ne (Get-Command __DevtoolsComplete -ErrorAction SilentlyContinue));completion_ms=$timer.ElapsedMilliseconds;candidates=$names;command_path=(Get-Command devtools -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source} | ConvertTo-Json -Depth 3 -Compress')
        if (-not $probe.registered) {
            [IO.File]::WriteAllText((Join-Path $PWD 'windows-install-completion.json'), ($probe | ConvertTo-Json -Depth 3), [Text.UTF8Encoding]::new($false))
        }
        Require ($probe.registered) 'Explicit PowerShell completion setup did not load completion.'
    } finally { $env:PATH = $savedPath }
}
function Save-InvocationFailure([string]$Executable, [string[]]$Arguments, [int]$ExitCode, [datetime]$Started, [string]$Output) {
    $caller = Get-PSCallStack | Select-Object -Skip 2 -First 1
    $diagnostic = Join-Path $root 'diagnostic.txt'
    $bytes = if (Test-Path -LiteralPath $diagnostic) { (Get-Item -LiteralPath $diagnostic).Length } else { 0 }
    $context = [ordered]@{
        engine = [IO.Path]::GetFileName($Executable)
        exit_code = $ExitCode
        exit_hex = ('0x{0:X8}' -f $ExitCode)
        started = $Started.ToUniversalTime().ToString('o')
        script_line = $caller.ScriptLineNumber
        iteration = $iteration
        startup_probe = $probe
        probe_kind = $probeKind
        argument_flags = @($Arguments | Where-Object { $_ -match '^--?[A-Za-z][A-Za-z0-9-]*$' } | Select-Object -First 16)
        stderr_bytes = $bytes
    }
    [IO.File]::WriteAllText((Join-Path $PWD 'windows-install-context.json'), ($context | ConvertTo-Json -Depth 3), [Text.UTF8Encoding]::new($false))
    [IO.File]::WriteAllText((Join-Path $PWD 'windows-install-stdout.txt'), $Output, [Text.UTF8Encoding]::new($false))
    try {
        $events = @(Get-WinEvent -FilterHashtable @{ LogName = 'Application'; Id = @(1000, 1001, 1023, 1026); StartTime = $Started } -ErrorAction Stop |
            Select-Object -First 20 TimeCreated, Id, ProviderName, Message)
        ConvertTo-Json -InputObject $events -Depth 4 | Set-Content -Encoding utf8 windows-install-events.json
    } catch {
        $_.Exception.Message | Set-Content -Encoding utf8 windows-install-event-error.txt
    }
    try {
        $cache = Join-Path ([Environment]::GetFolderPath('LocalApplicationData')) 'Microsoft\PowerShell\StartupProfileData-NonInteractive'
        if ((Test-Path -LiteralPath $cache) -and (Get-Item -LiteralPath $cache).Length -le 4MB) {
            Copy-Item -LiteralPath $cache -Destination windows-install-startup-cache.bin
        }
    } catch {
        $_.Exception.Message | Set-Content -Encoding utf8 windows-install-cache-error.txt
    }
}
# Which processes the journey waited for, and how long.
function Add-Timing([string]$Executable, [string[]]$Arguments, [datetime]$Started) {
    $file = @($Arguments | Where-Object { $_ -like '*.ps1' } | ForEach-Object { [IO.Path]::GetFileName($_) }) -join ' '
    $line = '{0,7:n1}s {1} {2} (line {3})' -f ((Get-Date) - $Started).TotalSeconds, [IO.Path]::GetFileName($Executable), $file, (Get-PSCallStack | Select-Object -Skip 2 -First 1).ScriptLineNumber
    [IO.File]::AppendAllText((Join-Path $PWD 'windows-install-timings.txt'), $line + "`n")
}
function Invoke-Json([string]$Executable, [string[]]$Arguments) {
    $started = Get-Date
    $text = & $Executable @Arguments 2> (Join-Path $root 'diagnostic.txt')
    $exitCode = $LASTEXITCODE
    Add-Timing $Executable $Arguments $started
    if ($exitCode -ne 0) { Save-InvocationFailure $Executable $Arguments $exitCode $started ($text -join "`n") }
    Require ($exitCode -eq 0) ('Command failed; see disposable diagnostic file: ' + $Executable)
    if ($Arguments -contains '-Json') {
        Require (-not (Get-Content -LiteralPath (Join-Path $root 'diagnostic.txt') -Raw)) 'Successful JSON installer wrote human text to stderr.'
    }
    return ($text -join "`n" | ConvertFrom-Json)
}
function Invoke-Text([string]$Executable, [string[]]$Arguments) {
    $started = Get-Date
    $text = & $Executable @Arguments 2> (Join-Path $root 'diagnostic.txt')
    $exitCode = $LASTEXITCODE
    Add-Timing $Executable $Arguments $started
    if ($exitCode -ne 0) { Save-InvocationFailure $Executable $Arguments $exitCode $started ($text -join "`n") }
    Require ($exitCode -eq 0) ('Human installer failed; see disposable diagnostic file: ' + $Executable)
    Require (-not (Get-Content -LiteralPath (Join-Path $root 'diagnostic.txt') -Raw)) 'Successful human installer wrote its guidance to stderr.'
    return ($text -join "`n")
}
function Remove-Installation([string]$Directory) {
    # Another program, such as a virus scanner, can hold an executable for a
    # moment after it ran. One that is still held after ten seconds is a failure.
    $deadline = (Get-Date).AddSeconds(10)
    while ($true) {
        try { Remove-Item -LiteralPath $Directory -Recurse -Force -ErrorAction Stop; return }
        catch [IO.IOException] { if ((Get-Date) -ge $deadline) { throw } }
        Start-Sleep -Milliseconds 200
    }
}
function Require-HumanGuidance([string]$Text, [string]$Directory) {
    Require ($Text -notmatch '"schema_version"\s*:') 'Default installer exposed a JSON envelope.'
    Require ($Text.Contains($Directory)) 'Installer guidance omitted the actual install directory.'
    Require ($Text.Contains('--help')) 'Installer guidance omitted an executable next step.'
}
try {
    $packageRoot = $PWD.Path
    if ($PackageCommit) {
        $packageOrigin = (& git remote get-url origin).Trim()
        Require ($LASTEXITCODE -eq 0) 'Cannot resolve the original package repository.'
        $packageRoot = Join-Path $root 'package-source'
        & git init --quiet $packageRoot
        Require ($LASTEXITCODE -eq 0) 'Cannot prepare the original package checkout.'
        & git -C $packageRoot fetch --no-tags --depth=1 $packageOrigin $PackageCommit
        Require ($LASTEXITCODE -eq 0) 'Cannot fetch the original package source.'
        & git -C $packageRoot checkout --quiet --detach $PackageCommit
        Require ($LASTEXITCODE -eq 0) 'Cannot select the original package commit.'
        Require ((& git -C $packageRoot rev-parse HEAD).Trim() -ceq $PackageCommit) 'Original package source identity mismatch.'
        $Commit = $PackageCommit
    }
    @{ package_commit = $Commit; workflow_commit = $env:DEVTOOLS_SOURCE_COMMIT } | ConvertTo-Json | Set-Content -Encoding utf8 windows-install-package-source.json
    # The ARM64 runner image has no module cache for Windows PowerShell, and only
    # a process that stays saves one. Without it each process below looks through
    # every installed module for 22 seconds.
    $moduleCache = $null
    if ($Arch -eq 'arm64' -and $Engine -in @('all', 'ps5')) {
        # A direct call gets the module path of Windows PowerShell, as the calls
        # below do; Start-Process would pass on the one of this shell.
        $moduleCache = Start-ThreadJob { & powershell.exe -NoProfile -NonInteractive -Command '$null = 1 | ConvertTo-Json; Start-Sleep 15'; if ($LASTEXITCODE -ne 0) { throw 'Windows PowerShell could not fill its module cache.' } }
    }
    $env:OUTPUT_DIR = $releases; $env:COMMIT = $Commit; $env:TARGET_OS = 'windows'; $env:TARGET_ARCH = $Arch
    Push-Location $packageRoot
    try {
        foreach ($version in @('0.0.0-test.1', '0.0.0-test.2')) {
            $env:VERSION = $version
            & python -B scripts/package.py
            Require ($LASTEXITCODE -eq 0) 'Cannot prepare native install release.'
        }
    } finally { Pop-Location }
    if ($moduleCache) { Receive-Job $moduleCache -Wait -AutoRemoveJob -ErrorAction Stop }
    $shells = @()
    if ($Engine -in @('all', 'ps5')) { $shells += (Get-Command powershell.exe).Source }
    if ($Engine -in @('all', 'ps7')) { $shells += (Get-Command pwsh.exe).Source }
    if ($Engine -eq 'x64' -and $Arch -ne 'arm64') { throw 'x64 emulation requires an ARM64 runner.' }
    $emulatedShell = $null
    if ($Arch -eq 'arm64' -and $Engine -in @('all', 'x64')) {
        # Pinned official portable test fixture; no system installation or PATH change.
        $archive = Join-Path $root 'PowerShell-7.6.11-win-x64.zip'
        Invoke-WebRequest -UseBasicParsing -Uri 'https://github.com/PowerShell/PowerShell/releases/download/v7.6.11/PowerShell-7.6.11-win-x64.zip' -OutFile $archive -TimeoutSec 120
        Require ((Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash.ToLowerInvariant() -ceq '6be9b24d7675e053209e4c7a388f01524d95c8eb083523b45ee40523d91a463a') 'Official x64 PowerShell fixture checksum mismatch.'
        $portable = Join-Path $root 'powershell-x64'
        Expand-Archive -LiteralPath $archive -DestinationPath $portable
        $emulatedShell = Join-Path $portable 'pwsh.exe'
        $actual = Invoke-Json $emulatedShell @('-NoProfile', '-NonInteractive', '-Command', '[pscustomobject]@{process=[Runtime.InteropServices.RuntimeInformation]::ProcessArchitecture.ToString();os=[Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString();framework=[Runtime.InteropServices.RuntimeInformation]::FrameworkDescription;version=$PSVersionTable.PSVersion.ToString()} | ConvertTo-Json')
        Require ($actual.process -eq 'X64' -and $actual.os -eq 'Arm64') 'ARM64 fixture did not run actual x64 emulation.'
        $actual | ConvertTo-Json | Set-Content -Encoding utf8 windows-install-emulated-runtime.json
        $shells += $emulatedShell
    }
    if (-not $PackageCommit) {
        $legacyBin = Join-Path $root 'v0.43.0 self-update'
        $legacy = Invoke-Json $shells[0] @('-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', $installer, '-Json', '-NoPath', '-Version', '0.43.0', '-BinDir', $legacyBin)
        Require ($legacy.ok -and $legacy.data.alias.status -ceq 'created') 'Cannot prepare the released v0.43.0 alias updater.'
        $legacyAlias = Join-Path $legacyBin 'dvt.exe'
        $beforeUpgrade = Invoke-Json $legacyAlias @('--format', 'json', 'version')
        Require ($beforeUpgrade.data.version -ceq '0.43.0' -and $beforeUpgrade.data.commit -ceq '79ac7153f24f1993bbedfd9d70b3d9789fc4fb11') 'Legacy updater identity mismatch.'
        $legacySelfUpdate = Invoke-Json $legacyAlias @('--format', 'json', 'update', '--version', '0.0.0-test.2', '--source', $releases)
        Require ($legacySelfUpdate.ok -and $legacySelfUpdate.data.binary_changed -and $legacySelfUpdate.data.storage.ready) 'Released v0.43.0 failed to acknowledge the candidate update.'
        foreach ($name in @('devtools.exe', 'dvt.exe')) {
            $afterUpgrade = Invoke-Json (Join-Path $legacyBin $name) @('--format', 'json', 'version')
            Require ($afterUpgrade.data.version -ceq '0.0.0-test.2' -and $afterUpgrade.data.commit -ceq $Commit) 'Legacy self-update did not publish the candidate executable.'
        }
        Remove-Installation $legacyBin
    }
    if ($StartupProbes -gt 0) {
        $interopProbe = @'
Add-Type -TypeDefinition @"
using System;
using System.Runtime.InteropServices;
public static class NativeArchitectureControl {
    [DllImport("kernel32.dll", SetLastError = true)]
    public static extern bool IsWow64Process2(IntPtr process, out ushort processMachine, out ushort nativeMachine);
    [DllImport("kernel32.dll")]
    public static extern IntPtr GetCurrentProcess();
}
"@
[UInt16]$processMachine = 0
[UInt16]$nativeMachine = 0
if (-not [NativeArchitectureControl]::IsWow64Process2([NativeArchitectureControl]::GetCurrentProcess(), [ref]$processMachine, [ref]$nativeMachine)) { throw 'Native architecture control failed.' }
[pscustomobject]@{native_machine=$nativeMachine;process_machine=$processMachine} | ConvertTo-Json -Compress
'@
        $startupResults = @()
        foreach ($shell in $shells) {
            for ($probe = 1; $probe -le $StartupProbes; $probe++) {
                # No installer or devtools process runs in this control.
                $probeKind = 'startup'
                $control = Invoke-Json $shell @('-NoProfile', '-NonInteractive', '-Command', '[pscustomobject]@{value=[Math]::Sqrt(144);version=$PSVersionTable.PSVersion.ToString()} | ConvertTo-Json -Compress')
                Require ($control.value -eq 12 -and $control.version) 'Minimal PowerShell startup control failed.'
                $probeKind = 'native_interop'
                $control = Invoke-Json $shell @('-NoProfile', '-NonInteractive', '-Command', $interopProbe)
                Require ($control.native_machine -eq @{ amd64 = 34404; arm64 = 43620 }[$Arch]) 'Native architecture control returned the wrong OS architecture.'
                if ($probe % 25 -eq 0) { Write-Output ('PowerShell startup controls: ' + $probe + '/' + $StartupProbes + ' (' + $shell + ')') }
            }
            $startupResults += @{ shell = $shell; probes = $StartupProbes; native_interop_probes = $StartupProbes; result = 'pass' }
        }
        $probe = $null
        $probeKind = $null
        ConvertTo-Json -InputObject $startupResults -Depth 3 | Set-Content -Encoding utf8 windows-powershell-startup-results.json
    }
    if ($StdioProbes -gt 0) {
        $stdioDirectory = Join-Path $root 'stdio-candidate'
        Expand-Archive -LiteralPath (Join-Path $releases ('devtools_0.0.0-test.1_windows_' + $Arch + '.zip')) -DestinationPath $stdioDirectory
        $stdioResults = @()
        foreach ($shell in $shells) {
            $probeKind = 'installer_stdio'
            $control = Invoke-Json $shell @('-NoProfile', '-NonInteractive', '-File', (Join-Path $PWD 'verify/probes/powershell_stdio.ps1'), '-Installer', $installer, '-Binary', (Join-Path $stdioDirectory 'devtools.exe'), '-Commit', $Commit, '-Count', [string]$StdioProbes)
            Require ($control.result -eq 'pass' -and $control.probes -eq $StdioProbes) 'Installer subprocess control failed.'
            $stdioResults += $control
        }
        $probeKind = $null
        ConvertTo-Json -InputObject $stdioResults -Depth 3 | Set-Content -Encoding utf8 windows-powershell-stdio-results.json
    }
    $results = @()
    Require (-not (Test-Path -LiteralPath $bootstrapBin)) 'Inline bootstrap fixture requires an unused default installation directory.'
    # Serve the candidate installer text at the documented download boundary.
    # Artifact metadata and packages still come from the public latest stable release.
    $env:DEVTOOLS_INSTALLER_FIXTURE = $installer
    $bootstrapCommand = @'
$ErrorActionPreference = 'Stop'
function Invoke-RestMethod([string]$Uri) {
    if ($Uri -cne 'https://jinyongp.dev/devtools/install.ps1') { throw 'Unexpected bootstrap URL.' }
    return [IO.File]::ReadAllText($env:DEVTOOLS_INSTALLER_FIXTURE)
}
irm https://jinyongp.dev/devtools/install.ps1 | iex
'@
    foreach ($iteration in 1..$Repeat) {
      foreach ($shell in $shells) {
        Write-Output ('Testing installer engine: ' + $shell + ' (iteration ' + $iteration + '/' + $Repeat + ')')
        $shellVersion = Invoke-Json $shell @('-NoProfile', '-NonInteractive', '-Command', '$PSVersionTable.PSVersion.ToString() | ConvertTo-Json')
        $bin = Join-Path $root ('설치 경로 ' + [Guid]::NewGuid().ToString('N') + '/bin')
        $beforePath = [Environment]::GetEnvironmentVariable('Path', 'User')
        $beforeProcessPath = $env:PATH
        $installed = Invoke-Json $shell @('-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', $installer, '-Json', '-Version', '0.0.0-test.1', '-Source', $releases, '-BinDir', $bin)
        Require ($installed.ok -and $installed.data.action -eq 'install') 'Bootstrap install response mismatch.'
        Require-Completion $shell $bin
        $registeredPath = [Environment]::GetEnvironmentVariable('Path', 'User')
        $entries = @($registeredPath -split ';' | Where-Object { $_ })
        Require (@($entries | Where-Object { $_.TrimEnd('\') -ieq $bin.TrimEnd('\') }).Count -eq 1) 'Default installation did not add its directory exactly once.'
        foreach ($entry in @($beforePath -split ';' | Where-Object { $_ })) {
            Require ($entries -ccontains $entry) 'Default installation removed an existing user PATH entry.'
        }
        $registeredBin = Join-Path $root ('already on PATH ' + [Guid]::NewGuid().ToString('N'))
        $registeredPath += ';' + $registeredBin + '\'
        [Environment]::SetEnvironmentVariable('Path', $registeredPath, 'User')
        $registered = Invoke-Json $shell @('-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', $installer, '-Json', '-Version', '0.0.0-test.1', '-Source', $releases, '-BinDir', $registeredBin)
        Require ($registered.ok) 'Installation into an already registered PATH directory failed.'
        Require ([Environment]::GetEnvironmentVariable('Path', 'User') -ceq $registeredPath) 'Installation duplicated or rewrote an existing user PATH entry.'
        $optOutBin = Join-Path $root ('no PATH 한글 ' + [Guid]::NewGuid().ToString('N'))
        $optOut = Invoke-Text $shell @('-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', $installer, '-Version', '0.0.0-test.1', '-Source', $releases, '-BinDir', $optOutBin, '-AddToPath', '-NoPath')
        Require-HumanGuidance $optOut $optOutBin
        Require ($optOut.Contains((Join-Path $optOutBin 'devtools.exe'))) 'NoPath guidance omitted the direct executable path.'
        Require ([Environment]::GetEnvironmentVariable('Path', 'User') -ceq $registeredPath) 'NoPath changed user PATH or did not override AddToPath.'
        Require ($env:PATH -ceq $beforeProcessPath) 'Installer changed the parent process PATH.'
        Require ([Environment]::GetEnvironmentVariable('Path', 'Machine') -ceq $originalMachinePath) 'Installer changed system PATH.'
        $failureOutput = & $shell '-NoProfile' '-NonInteractive' '-ExecutionPolicy' 'Bypass' '-File' $installer '-Version' 'invalid' '-Source' $releases '-Json' 2> (Join-Path $root 'diagnostic.txt')
        Require ($LASTEXITCODE -ne 0) 'Invalid JSON-mode installation exited successfully.'
        Require (-not ($failureOutput -join '').Trim()) 'JSON-mode failure wrote progress to stdout.'
        $failure = Get-Content -LiteralPath (Join-Path $root 'diagnostic.txt') -Raw | ConvertFrom-Json
        Require ($failure.schema_version -eq 1 -and -not $failure.ok -and $failure.error.code -eq 'install_failed') 'JSON-mode error response mismatch.'
        $humanFailureOutput = & $shell '-NoProfile' '-NonInteractive' '-ExecutionPolicy' 'Bypass' '-File' $installer '-Version' 'invalid' '-Source' $releases 2> (Join-Path $root 'diagnostic.txt')
        Require ($LASTEXITCODE -ne 0) 'Invalid human-mode installation exited successfully.'
        $humanFailure = Get-Content -LiteralPath (Join-Path $root 'diagnostic.txt') -Raw
        Require ($humanFailure -and $humanFailure -notmatch '"schema_version"\s*:') 'Human failure was missing or exposed JSON.'
        $main = Join-Path $bin 'devtools.exe'; $alias = Join-Path $bin 'dvt.exe'
        Require ([IO.File]::Exists($main) -and [IO.File]::Exists($alias)) 'Installer did not publish both executable copies.'
        Require ((Get-FileHash -Algorithm SHA256 -LiteralPath $main).Hash -ceq (Get-FileHash -Algorithm SHA256 -LiteralPath $alias).Hash) 'Alias copy differs.'
        Require (-not ((Get-Item -LiteralPath $alias).Attributes -band [IO.FileAttributes]::ReparsePoint)) 'Alias requires a symlink.'
        $manifest = Get-Content -LiteralPath (Join-Path $bin '.devtools-install.json') -Raw | ConvertFrom-Json
        Require ($manifest.main.index_low -ne $manifest.alias.index_low -or $manifest.main.index_high -ne $manifest.alias.index_high) 'Alias shares the main file identity.'
        $bootstrapUpdate = Invoke-Text $shell @('-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', $installer, '-Version', '0.0.0-test.2', '-Source', $releases, '-BinDir', $bin)
        Require-HumanGuidance $bootstrapUpdate $bin
        Require ($bootstrapUpdate.Contains('Updated devtools ')) 'Repeated installer did not explain the update.'
        $reported = Invoke-Json $main @('version')
        Require ($reported.data.version -ceq '0.0.0-test.2' -and $reported.data.commit -ceq $Commit) 'Repeated installer did not update the installed executable.'
        $repeated = Invoke-Json $shell @('-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', $installer, '-Json', '-Version', '0.0.0-test.2', '-Source', $releases, '-BinDir', $bin)
        Require ($repeated.ok -and $repeated.data.action -eq 'update' -and $repeated.data.version -ceq '0.0.0-test.2' -and $repeated.data.alias.status -eq 'unchanged') 'Same-version installer rerun failed or changed its owned alias.'
        Require ([Environment]::GetEnvironmentVariable('Path', 'User') -ceq $registeredPath) 'Repeated installer duplicated or rewrote user PATH.'
        Require ((Get-FileHash -Algorithm SHA256 -LiteralPath $main).Hash -ceq (Get-FileHash -Algorithm SHA256 -LiteralPath $alias).Hash) 'Repeated installer left different main and alias versions.'
        # Both invocations replace an image that is currently running.
        $updated = Invoke-Json $alias @('update', '--version', '0.0.0-test.1', '--source', $releases)
        Require ($updated.ok -and $updated.data.version -ceq '0.0.0-test.1' -and $updated.data.alias.status -eq 'unchanged') 'Alias-invoked native update failed.'
        Require-Completion $shell $bin
        $reported = Invoke-Json $main @('version')
        Require ($reported.data.version -ceq '0.0.0-test.1' -and $reported.data.commit -ceq $Commit) 'Updated main identity mismatch.'
        $reported = Invoke-Json $alias @('version')
        Require ($reported.data.version -ceq '0.0.0-test.1' -and $reported.data.commit -ceq $Commit) 'Updated alias identity mismatch.'
        $updated = Invoke-Json $main @('update', '--version', '0.0.0-test.2', '--source', $releases)
        Require ($updated.ok -and $updated.data.version -ceq '0.0.0-test.2') 'Main-invoked running-image update failed.'
        Require-Completion $shell $bin
        # No runtime package manager or Unix shell is needed.
        $savedPath = $env:PATH
        try { $env:PATH = ''; $reported = Invoke-Json $alias @('version') } finally { $env:PATH = $savedPath }
        Require ($reported.ok -and $reported.data.version -ceq '0.0.0-test.2') 'Standalone alias requires PATH dependencies.'
        Require (-not [IO.File]::Exists((Join-Path $bin '.devtools-install-journal.json'))) 'Successful update left incomplete journal.'
        Require ([IO.File]::Exists((Join-Path $bin '.devtools-install.lock'))) 'Stable empty install lock was removed.'
        $bootstrapOwned = $true
        $inline = Invoke-Text $shell @('-NoProfile', '-NonInteractive', '-Command', $bootstrapCommand)
        Require-HumanGuidance $inline $bootstrapBin
        $inlineVersion = Invoke-Json (Join-Path $bootstrapBin 'devtools.exe') @('version')
        Require ($inlineVersion.ok -and $inline.Contains($inlineVersion.data.version)) 'Human bootstrap did not describe the installed release.'
        # Upgrade an actual public stable installation with the candidate engine.
        # A released installer may still register completion. The candidate
        # upgrade must leave that existing user configuration untouched.
        $completionSnapshot = @(@($completionFile) + $completionProfiles | ForEach-Object {
            @{ path = $_; existed = [IO.File]::Exists($_); bytes = $(if ([IO.File]::Exists($_)) { [IO.File]::ReadAllBytes($_) } else { $null }) }
        })
        $legacyUpdate = Invoke-Text $shell @('-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', $installer, '-Version', '0.0.0-test.2', '-Source', $releases)
        Require-HumanGuidance $legacyUpdate $bootstrapBin
        Require ($legacyUpdate.Contains('Updated devtools ')) 'Installer rejected or misreported an existing public stable installation.'
        $legacyVersion = Invoke-Json (Join-Path $bootstrapBin 'devtools.exe') @('version')
        Require ($legacyVersion.data.version -ceq '0.0.0-test.2' -and $legacyVersion.data.commit -ceq $Commit) 'Installer did not replace the public stable installation with the candidate.'
        Require-Completion $shell $bootstrapBin
        $inlineEntries = [Environment]::GetEnvironmentVariable('Path', 'User') -split ';'
        Require (@($inlineEntries | Where-Object { $_.TrimEnd('\') -ieq $bootstrapBin.TrimEnd('\') }).Count -eq 1) 'Inline bootstrap did not register its default directory.'
        Remove-Installation $bootstrapBin
        $bootstrapOwned = $false
        [Environment]::SetEnvironmentVariable('Path', $beforePath, 'User')
        $results += @{ shell = $shell; shell_version = $shellVersion; arch = $Arch; emulated_x64 = ($shell -eq $emulatedShell); install = 'pass'; alias_update = 'pass'; main_update = 'pass'; default_user_path = 'pass'; path_idempotency = 'pass'; no_path_opt_out = 'pass'; inline_bootstrap = 'pass'; inline_release = $inlineVersion.data.version; human_output = $inline; no_path_output = $optOut; human_error = 'pass'; json_error = 'pass'; json_success = 'pass'; human_failure_output = $humanFailure; inline_installer_source = 'candidate download fixture'; inline_artifacts = 'public latest stable'; runtime_path_empty = 'pass'; bootstrap_update = 'pass'; same_version_reinstall = 'pass'; legacy_install_update = 'pass'; bootstrap_update_output = $bootstrapUpdate; legacy_update_output = $legacyUpdate }
      }
    }
    $pathBefore = [Environment]::GetEnvironmentVariable('Path', 'User')
    $pathBin = Join-Path $root 'explicit PATH install/bin'
    try {
        $pathShell = if ($Engine -eq 'all') { $shells[1] } else { $shells[0] }
        $installed = Invoke-Json $pathShell @('-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', $installer, '-Json', '-Version', '0.0.0-test.1', '-Source', $releases, '-BinDir', $pathBin, '-AddToPath')
        Require ($installed.ok) 'Explicit PATH installation failed.'
        $entries = [Environment]::GetEnvironmentVariable('Path', 'User') -split ';'
        Require ([bool]($entries | Where-Object { $_ -ieq $pathBin })) 'Explicit AddToPath was not applied.'
    } finally { [Environment]::SetEnvironmentVariable('Path', $pathBefore, 'User') }
    ConvertTo-Json -InputObject @($results) -Depth 6 | Set-Content -Encoding utf8 windows-install-results.json
} catch {
    $diagnostic = Join-Path $root 'diagnostic.txt'
    if (Test-Path -LiteralPath $diagnostic) { Copy-Item -LiteralPath $diagnostic -Destination windows-install-diagnostic.txt -Force }
    throw
} finally {
    foreach ($entry in $completionBackup) {
        if ($entry.existed) { [IO.File]::WriteAllBytes($entry.path, $entry.bytes) }
        elseif ([IO.File]::Exists($entry.path)) { Remove-Item -LiteralPath $entry.path -Force }
    }
    [Environment]::SetEnvironmentVariable('Path', $originalUserPath, 'User')
    $env:DEVTOOLS_INSTALLER_FIXTURE = $oldInstallerFixture
    if ($bootstrapOwned -and (Test-Path -LiteralPath $bootstrapBin)) { Remove-Item -LiteralPath $bootstrapBin -Recurse -Force -ErrorAction SilentlyContinue }
    $env:VERSION = $oldVersion; $env:COMMIT = $oldCommit; $env:OUTPUT_DIR = $oldOutput; $env:TARGET_OS = $oldOS; $env:TARGET_ARCH = $oldArch
    if (Test-Path -LiteralPath $root) { Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue }
}
