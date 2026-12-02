param([string]$Commit)

$ErrorActionPreference = 'Stop'

# The Actions checkout and RUNNER_TEMP can be on a ReFS Dev Drive. Native
# CLI execution and protected fixtures exercise Devtools' local NTFS contract.
$local = [Environment]::GetFolderPath([Environment+SpecialFolder]::LocalApplicationData)
$volume = Get-Volume -FilePath $local
if (-not $volume -or $volume.FileSystem -ne 'NTFS' -or $volume.DriveType -ne 'Fixed') {
    throw 'Native Devtools validation needs LocalApplicationData on a fixed NTFS volume.'
}
$checkoutVolume = Get-Volume -FilePath $env:GITHUB_WORKSPACE
Write-Host "GitHub checkout filesystem: $($checkoutVolume.FileSystem); native validation filesystem: $($volume.FileSystem)"

$root = Join-Path $local ('dvt-ci-' + [Guid]::NewGuid().ToString('N').Substring(0, 12))
$temp = Join-Path $root 'tmp'
New-Item -ItemType Directory -Path $root, $temp | Out-Null

if ($Commit) {
    $workspace = Join-Path $root 'src'
    & git -C $env:GITHUB_WORKSPACE worktree add --detach -- $workspace $Commit
    if ($LASTEXITCODE -ne 0) { throw 'Cannot prepare the native validation checkout.' }
    $actual = (& git -C $workspace rev-parse HEAD).Trim()
    if ($LASTEXITCODE -ne 0 -or $actual -cne $Commit) { throw 'Native validation checkout/source commit mismatch.' }
    "workspace=$workspace" >> $env:GITHUB_OUTPUT
}
"checkout_filesystem=$($checkoutVolume.FileSystem)" >> $env:GITHUB_OUTPUT
@("TEMP=$temp", "TMP=$temp") >> $env:GITHUB_ENV
