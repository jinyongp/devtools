param([Parameter(Mandatory)] [string]$Installer)

$ErrorActionPreference = 'Stop'
$fixture = Join-Path $env:RUNNER_TEMP ('check-setup-checksum.' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $fixture | Out-Null

# Replace only transport so the setup script sees a valid checksum record and corrupt bytes.
function curl.exe {
    $url = $args[-3]
    $destination = $args[-1]
    if ($url.EndsWith('.sha256')) {
        $archive = [IO.Path]::GetFileNameWithoutExtension($url)
        ('0' * 64 + "  $archive") | Set-Content -LiteralPath $destination
    } else {
        'corrupted download' | Set-Content -LiteralPath $destination
    }
    $global:LASTEXITCODE = 0
}

$env:RUNNER_TEMP = $fixture
$env:GITHUB_PATH = Join-Path $fixture path
$env:GITHUB_OUTPUT = Join-Path $fixture output
$env:DEVTOOLS_SETUP_ARCH = 'X64'
$env:DEVTOOLS_SETUP_VERSION = '0.50.3'
try {
    $failure = $null
    try { & $Installer } catch { $failure = $_ }
    if ($null -eq $failure -or $failure.Exception.Message -notmatch 'SHA-256 mismatch') {
        throw "Expected a SHA-256 mismatch, got: $failure"
    }
    if (@(Get-ChildItem -LiteralPath $fixture -Force).Count -ne 0) {
        throw 'Failed setup published outputs or left an installation behind.'
    }
    Write-Host $failure.Exception.Message
} finally {
    Remove-Item -LiteralPath $fixture -Recurse -Force
}
