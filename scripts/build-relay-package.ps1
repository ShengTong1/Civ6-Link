# Requires Go and bsdtar (tar.exe on Windows). No module downloads.
param(
    [string]$Version = 'v2.0.3',
    [string]$Go = 'go',
    [string]$Tar = 'tar'
)

$ErrorActionPreference = 'Stop'
if ($Version -cnotmatch '^v[0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9.-]+)?$') {
    throw 'Version must look like v2.0.3 or v2.0.3-rc.1.'
}

function Write-LfFile([string]$Path, [string]$Contents) {
    [IO.File]::WriteAllText($Path, $Contents.Replace("`r`n", "`n"), [Text.UTF8Encoding]::new($false))
}

function Write-Checksums([string]$Directory, [string[]]$Names) {
    $lines = foreach ($name in $Names) {
        $digest = (Get-FileHash -LiteralPath (Join-Path $Directory $name) -Algorithm SHA256).Hash.ToLowerInvariant()
        "$digest  $name"
    }
    Write-LfFile (Join-Path $Directory 'SHA256SUMS') (($lines -join "`n") + "`n")
}

$root = Split-Path -Parent $PSScriptRoot
$dist = Join-Path $root 'dist/relay-server'
$stage = Join-Path $dist ('.stage-' + [Guid]::NewGuid().ToString('N'))
[void][IO.Directory]::CreateDirectory($stage)
$files = @('ARCH', 'civlink-relay', 'relay-install.sh', 'civlink-relay.service', 'README.md', 'CVLR_V2.md')
$archives = @()
$envKeys = @('GOOS', 'GOARCH', 'GOFLAGS', 'GOPROXY', 'GOSUMDB', 'GOTOOLCHAIN', 'CGO_ENABLED', 'GOAMD64', 'GOARM64')
$savedEnvironment = @{}
foreach ($key in $envKeys) {
    $savedEnvironment[$key] = [Environment]::GetEnvironmentVariable($key, 'Process')
}

Push-Location -LiteralPath $root
try {
    $env:GOOS = 'linux'
    $env:GOFLAGS = '-mod=vendor'
    $env:GOPROXY = 'off'
    $env:GOSUMDB = 'off'
    $env:GOTOOLCHAIN = 'local'
    $env:CGO_ENABLED = '0'
    $env:GOAMD64 = 'v1'
    $env:GOARM64 = 'v8.0'

    Write-LfFile (Join-Path $stage 'relay-install.sh') ([IO.File]::ReadAllText((Join-Path $PSScriptRoot 'relay-install.sh')))
    Write-LfFile (Join-Path $stage 'civlink-relay.service') ([IO.File]::ReadAllText((Join-Path $PSScriptRoot 'civlink-relay.service')))
    Write-LfFile (Join-Path $stage 'README.md') ([IO.File]::ReadAllText((Join-Path $root 'docs/SERVER_DEPLOY.md')))
    Write-LfFile (Join-Path $stage 'CVLR_V2.md') ([IO.File]::ReadAllText((Join-Path $root 'docs/CVLR_V2.md')))
    $entries = foreach ($name in ($files + 'SHA256SUMS')) {
        $mode = '0644'
        if ($name -in @('civlink-relay', 'relay-install.sh')) { $mode = '0755' }
        "$name type=file mode=$mode uid=0 gid=0 time=0 contents=$name"
    }
    Write-LfFile (Join-Path $stage 'archive.mtree') ("#mtree`n" + ($entries -join "`n") + "`n")

    foreach ($arch in @('amd64', 'arm64')) {
        $env:GOARCH = $arch
        & $Go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$Version" -o (Join-Path $stage 'civlink-relay') ./cmd/civlink-relay
        if ($LASTEXITCODE -ne 0) { throw "Cross-build failed for linux/$arch (exit $LASTEXITCODE)." }
        Write-Host "linux/$arch CGO_ENABLED=0 build exit 0"
        Write-LfFile (Join-Path $stage 'ARCH') "$arch`n"
        Write-Checksums $stage $files
        $archive = "civlink-relay-server-$Version-linux-$arch.tar.gz"
        Push-Location -LiteralPath $stage
        try {
            & $Tar -czf $archive '@archive.mtree'
            if ($LASTEXITCODE -ne 0) { throw "Could not create $archive. Use bsdtar with mtree support." }
        } finally {
            Pop-Location
        }
        $archives += $archive
    }

    Write-Checksums $stage $archives
    foreach ($name in ($archives + 'SHA256SUMS')) {
        Move-Item -LiteralPath (Join-Path $stage $name) -Destination (Join-Path $dist $name) -Force
    }
    Get-Content -LiteralPath (Join-Path $dist 'SHA256SUMS')
} finally {
    foreach ($key in $envKeys) {
        [Environment]::SetEnvironmentVariable($key, $savedEnvironment[$key], 'Process')
    }
    Pop-Location
    foreach ($file in (Get-ChildItem -LiteralPath $stage -File)) {
        Remove-Item -LiteralPath $file.FullName
    }
    Remove-Item -LiteralPath $stage
}
