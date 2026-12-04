$ErrorActionPreference = 'Stop'

function Receive-ReleaseFile([string]$Url, [string]$Destination, [string]$Failure) {
    & curl.exe -q --fail --silent --show-error --location --proto '=https' --proto-redir '=https' `
        --connect-timeout 15 --max-time 120 --retry 2 --retry-max-time 120 $Url --output $Destination
    if ($LASTEXITCODE -ne 0) { throw $Failure }
}

$arch = switch ($env:DEVTOOLS_SETUP_ARCH) {
    'X64' { 'amd64' }
    'ARM64' { 'arm64' }
    default { throw 'Unsupported runner architecture. Use X64 or ARM64.' }
}
$releaseBase = 'https://github.com/jinyongp/devtools/releases'
$stablePattern = '(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)'
$work = Join-Path $env:RUNNER_TEMP ('devtools-setup.' + [Guid]::NewGuid().ToString('N'))
$ready = $false
New-Item -ItemType Directory -Path $work | Out-Null
try {
    if ($env:DEVTOOLS_SETUP_VERSION -ceq 'latest') {
        $metadata = Join-Path $work version.txt
        Receive-ReleaseFile "$releaseBase/latest/download/version.txt" $metadata 'Cannot resolve the latest stable release.'
        $version = [IO.File]::ReadAllText($metadata).TrimEnd([char[]]"`n`r")
        Remove-Item -LiteralPath $metadata
        if ($version -cnotmatch "\A$stablePattern\z") { throw 'The latest stable release returned an invalid version.' }
    } else {
        $version = $env:DEVTOOLS_SETUP_VERSION -creplace '^v', ''
        if ($version -cnotmatch "\A$stablePattern(-[0-9A-Za-z]+([.-][0-9A-Za-z]+)*)?\z") {
            throw 'Use an exact release version such as 0.50.3, or latest.'
        }
    }

    $archive = "devtools_${version}_windows_${arch}.zip"
    $release = "$releaseBase/download/v$version"
    $checksumPath = Join-Path $work checksum
    $packagePath = Join-Path $work package.zip
    Receive-ReleaseFile "$release/$archive.sha256" $checksumPath "Cannot download checksum for $archive. Check the release version and runner platform."
    Receive-ReleaseFile "$release/$archive" $packagePath "Cannot download $archive. Check the release version and runner platform."
    $fields = [IO.File]::ReadAllText($checksumPath).Trim() -split '\s+'
    if ($fields.Count -ne 2 -or $fields[0] -notmatch '\A[0-9a-fA-F]{64}\z' -or $fields[1] -cne $archive) {
        throw "Invalid SHA-256 record for $archive."
    }
    if ((Get-FileHash -LiteralPath $packagePath -Algorithm SHA256).Hash -ne $fields[0]) {
        throw "SHA-256 mismatch for $archive. Retry the setup step to download a fresh copy."
    }

    $bin = Join-Path $work bin
    New-Item -ItemType Directory -Path $bin | Out-Null
    $executable = Join-Path $bin devtools.exe
    $package = [IO.Compression.ZipFile]::OpenRead($packagePath)
    try {
        if ($package.Entries.Count -ne 1) { throw "$archive must contain one regular devtools.exe." }
        $entry = $package.Entries[0]
        $unixType = ($entry.ExternalAttributes -shr 16) -band 61440
        if ($entry.FullName -cne 'devtools.exe' -or $entry.Length -le 0 -or $unixType -ne 32768) {
            throw "$archive must contain one regular devtools.exe."
        }
        [IO.Compression.ZipFileExtensions]::ExtractToFile($entry, $executable)
    } finally {
        $package.Dispose()
    }

    $response = & $executable --format json version
    if ($LASTEXITCODE -ne 0) { throw "Cannot run the Devtools executable from $archive." }
    $reported = $response | ConvertFrom-Json
    if (-not $reported.ok -or $reported.data.version -cne $version) {
        throw "The downloaded executable did not report Devtools $version."
    }
    Copy-Item -LiteralPath $executable -Destination (Join-Path $bin dvt.exe)
    Remove-Item -LiteralPath $checksumPath, $packagePath

    "version=$version" >> $env:GITHUB_OUTPUT
    $bin >> $env:GITHUB_PATH
    $ready = $true
    Write-Host "Devtools $version ready (windows/$arch)."
} finally {
    if (-not $ready) { Remove-Item -LiteralPath $work -Recurse -Force }
}
