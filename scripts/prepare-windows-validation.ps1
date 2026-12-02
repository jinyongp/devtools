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
# Go's temporary executable images must not inherit writable drive-root grants.
$sid = [Security.Principal.WindowsIdentity]::GetCurrent().User
$security = [Security.AccessControl.DirectorySecurity]::new()
$security.SetOwner($sid)
$security.SetAccessRuleProtection($true, $false)
foreach ($principal in @($sid, [Security.Principal.SecurityIdentifier]::new('S-1-5-18'))) {
    $rule = [Security.AccessControl.FileSystemAccessRule]::new($principal, 'FullControl', 'ContainerInherit,ObjectInherit', 'None', 'Allow')
    $security.AddAccessRule($rule)
}
if ($PSVersionTable.PSVersion.Major -ge 6) {
    [IO.FileSystemAclExtensions]::Create([IO.DirectoryInfo]::new($root), $security) | Out-Null
} else {
    [IO.Directory]::CreateDirectory($root, $security) | Out-Null
}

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
