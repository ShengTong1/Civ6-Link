param([string]$Go="go",[switch]$RefreshResources,[string]$Zig='zig')
$ErrorActionPreference="Stop"
Set-StrictMode -Version Latest
$root=Split-Path -Parent $PSScriptRoot
Push-Location -LiteralPath $root
try {
    $env:CGO_ENABLED='0'
    $env:GOOS='windows'
    $env:GOARCH='amd64'
    $env:GOTOOLCHAIN="local"
    $env:GOWORK='off'
    $dist=Join-Path $root 'release/2.0.3'
    $package='CivLink-2.0.3-windows-x64'
    $dest=Join-Path $dist $package
    foreach($path in @('build',$dist,$dest)){
        if(!(Test-Path -LiteralPath $path)){New-Item -ItemType Directory -Path $path | Out-Null}
    }
    if ($RefreshResources -or !(Test-Path -LiteralPath 'rsrc_windows_amd64.syso') -or !(Test-Path -LiteralPath 'cmd/launcher/rsrc_windows_amd64.syso')){
        $res=Join-Path $root 'build/go-winres.exe'
        if(!(Test-Path -LiteralPath $res)){ $res='go-winres' }
        & $res make --arch amd64
        if($LASTEXITCODE -ne 0){throw 'resources failed'}
        & $res make --arch amd64 --in winres/launcher.json --out cmd/launcher/rsrc
        if($LASTEXITCODE -ne 0){throw 'launcher resources failed'}
    }
    & $Go vet -mod=vendor ./...
    if($LASTEXITCODE -ne 0){throw 'vet failed'}
    & $Go test -short -mod=vendor ./... -count=1
    if($LASTEXITCODE -ne 0){throw 'tests failed'}
    $overlay=Join-Path $root 'build/CivLink-OverlayTest.exe'
    & $Zig c++ -target x86_64-windows-gnu -std=c++17 -O2 -s -DNOMINMAX -Inative/overlay -Inative/injciv6/inc native/overlay/suite.cpp native/injciv6/src/overlay_engine.cpp -lws2_32 -o $overlay
    if($LASTEXITCODE -ne 0){throw 'overlay build failed'}
    Copy-Item -LiteralPath $overlay -Destination $dest -Force
    $digest=(Get-FileHash -LiteralPath $overlay -Algorithm SHA256).Hash
    $overlayLog=Join-Path $dest 'overlay.txt'
    & $overlay | Set-Content -Encoding ascii -LiteralPath $overlayLog
    if($LASTEXITCODE -ne 0){throw 'overlay suite failed'}
    & (Join-Path $root 'scripts/build-inject.ps1') -Zig $Zig
    if($LASTEXITCODE -ne 0){throw 'inject build failed'}
    Copy-Item -LiteralPath (Join-Path $root 'build/hookdll64.dll'),(Join-Path $root 'build/CivLinkInject.exe') -Destination $dest -Force
    # Runtime SHA-256 guard: pin the just-built helper hashes into CivLink.exe
    # and reject any mismatch before hookdll64.dll is loaded into a process.
    $injectManifest=Join-Path $root 'build/inject-sha256.txt'
    if(!(Test-Path -LiteralPath $injectManifest)){throw 'missing inject hash manifest'}
    Copy-Item -LiteralPath $injectManifest -Destination $dest -Force
    $injectSums=@{}
    foreach($line in (Get-Content -LiteralPath $injectManifest)){
        if($line -match '^([0-9a-fA-F]{64})  (\S+)$'){ $injectSums[$Matches[2]]=$Matches[1].ToLowerInvariant() }
    }
    foreach($name in 'hookdll64.dll','CivLinkInject.exe'){
        if(-not $injectSums.ContainsKey($name)){throw "inject hash manifest missing $name"}
    }
    $injectLd="-X civlink/core/inject.dllSHA=$($injectSums['hookdll64.dll']) -X civlink/core/inject.toolSHA=$($injectSums['CivLinkInject.exe'])"
    $launcher=Join-Path $dest 'CivLinkLauncher.exe'
    & $Go build -mod=vendor -buildvcs=false -trimpath -ldflags '-s -w -H windowsgui' -o $launcher ./cmd/launcher
    if($LASTEXITCODE -ne 0){throw 'launcher build failed'}
    Copy-Item -LiteralPath 'scripts/Open-CivLink.cmd' -Destination $dest -Force
    # Run automated checks directly so the launcher never prompts for UAC here.
    $exe=Join-Path $dest 'CivLink.exe'
    & $Go build -mod=vendor -buildvcs=false -trimpath -ldflags "-s -w -H windowsgui -X civlink/core/sim.overlaySHA=$digest $injectLd" -o $exe .
    if($LASTEXITCODE -ne 0){throw 'build failed'}
    $previousRelease=$env:CIVLINK_TEST_RELEASE
    try {
        $env:CIVLINK_TEST_RELEASE=$dest
        & $Go test -mod=vendor -count=1 -ldflags $injectLd -run '^TestReleaseBinding$' ./core/inject
        if($LASTEXITCODE -ne 0){throw 'inject hash binding test failed'}
    } finally { $env:CIVLINK_TEST_RELEASE=$previousRelease }
    if((Get-Item -LiteralPath $exe).VersionInfo.ProductVersion -ne '2.0.3.0'){throw 'version mismatch'}
    $docs=@('TESTING.md','CLOUD_UI.md','CLOUD_TRANSPORT_NATIVE.md','CLOUDLAB.md','CVLR_V2.md','NIC_POLICY.md','SERVER_DEPLOY.md','OVERLAY-LICENSES.txt')
    $files=@('CivLinkLauncher.exe','Open-CivLink.cmd','CivLink.exe','CivLink-OverlayTest.exe','hookdll64.dll','CivLinkInject.exe','inject-sha256.txt','overlay.txt','README.md','NOTICE.txt','smoke.txt','selftest.txt','civlink-firewall.ps1')+$docs
    $docPaths=$docs | ForEach-Object { Join-Path 'docs' $_ }
    Copy-Item -LiteralPath (@('README.md','NOTICE.txt','scripts/civlink-firewall.ps1')+$docPaths) -Destination $dest -Force
    foreach($test in 'smoke','selftest'){
        $mode="--$test"
        $err=Join-Path $root "build/$test.err"
        $log=Join-Path $dest "$test.txt"
        $p=Start-Process -FilePath $exe -ArgumentList $mode -WindowStyle Hidden -Wait -PassThru -RedirectStandardError $err -RedirectStandardOutput $log
        if($p.ExitCode -ne 0 -or (Get-Item -LiteralPath $log).Length -eq 0){throw "$test failed (see $err)"}
    }
    $manifest=foreach($item in $files){
        $sha=(Get-FileHash -LiteralPath (Join-Path $dest $item) -Algorithm SHA256).Hash
        "$sha  $item"
    }
    $manifest|Set-Content -Encoding ascii (Join-Path $dest 'SHA256SUMS.txt')
    $sources=@('main.go','go.mod','go.sum','cmd','core','native','ui','scripts','winres','vendor','docs','README.md','NOTICE.txt','rsrc_windows_amd64.syso','.gitignore','build/inject-sha256.txt')
    $zip=Join-Path $dist "$package.zip"
    $codezip=Join-Path $dist 'CivLink-2.0.3-source.zip'
    $paths=($files+@('SHA256SUMS.txt'))|ForEach-Object {Join-Path $dest $_}
    Compress-Archive -LiteralPath $paths -DestinationPath $zip -Force
    Compress-Archive -LiteralPath $sources -DestinationPath $codezip -Force
    $sums=foreach($archive in $zip,$codezip){
        $sha=(Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash
        "$sha  $(Split-Path -Leaf $archive)"
    }
    $sums|Set-Content -Encoding ascii (Join-Path $dist 'SHA256SUMS.txt')
    $sums
} finally {Pop-Location}
