param([string]$Commit)

$ErrorActionPreference = 'Stop'

# The Actions checkout and RUNNER_TEMP can be on a ReFS Dev Drive. Native
# CLI execution and protected fixtures exercise Devtools' local NTFS contract.
$windows = [Environment]::GetFolderPath([Environment+SpecialFolder]::Windows)
$drive = [IO.Path]::GetPathRoot($windows)
$volume = Get-Volume -FilePath $drive
if (-not $volume -or $volume.FileSystem -ne 'NTFS' -or $volume.DriveType -ne 'Fixed') {
    throw 'Native Devtools validation needs the Windows system volume to be fixed and NTFS.'
}
$checkoutVolume = Get-Volume -FilePath $env:GITHUB_WORKSPACE
Write-Host "GitHub checkout filesystem: $($checkoutVolume.FileSystem); native validation filesystem: $($volume.FileSystem)"

# Leave room for nested fixtures and long logical receipt names even when
# legacy Windows path limits apply to the host's test tools.
$root = Join-Path $drive ('dvt-' + [Guid]::NewGuid().ToString('N').Substring(0, 8))
New-Item -ItemType Directory -Path $root | Out-Null

if ($Commit) {
    $workspace = Join-Path $root 'src'
    & git -C $env:GITHUB_WORKSPACE worktree add --detach -- $workspace $Commit
    if ($LASTEXITCODE -ne 0) { throw 'Cannot prepare the native validation checkout.' }
    $actual = (& git -C $workspace rev-parse HEAD).Trim()
    if ($LASTEXITCODE -ne 0 -or $actual -cne $Commit) { throw 'Native validation checkout/source commit mismatch.' }
    "workspace=$workspace" >> $env:GITHUB_OUTPUT
}
"checkout_filesystem=$($checkoutVolume.FileSystem)" >> $env:GITHUB_OUTPUT
@("TEMP=$root", "TMP=$root") >> $env:GITHUB_ENV
