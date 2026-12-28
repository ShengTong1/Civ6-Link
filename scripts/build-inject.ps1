param([string]$Zig='zig',[string]$Configuration='release')
$ErrorActionPreference='Continue'
Set-StrictMode -Version Latest
$root=Split-Path -Parent $PSScriptRoot
Push-Location -LiteralPath $root
try {
    $inc='native/injciv6/inc'
    $mhinc='native/injciv6/minhook/include'
    $mhsrc='native/injciv6/minhook/src'
    $obj=Join-Path $root 'build/inject-obj'
    $out=Join-Path $root 'build'
    foreach($p in @($obj,$out)){ if(!(Test-Path -LiteralPath $p)){ New-Item -ItemType Directory -Path $p | Out-Null } }
    $target='-target','x86_64-windows-gnu'
    # Zig's mingw target already defines _WIN32_WINNT (0x0603); do not override it.
    $common=@('-O2')
    $cc=@($target)+$common+@("-I$mhinc","-I$mhsrc")
    $cxx=@($target)+$common+@('-std=gnu++17',"-I$inc","-I$mhinc")

    # MinHook (C sources)
    $mh=@(
        @("$mhsrc/buffer.c",'buffer.o'),
        @("$mhsrc/hook.c",'hook.o'),
        @("$mhsrc/trampoline.c",'trampoline.o'),
        @("$mhsrc/hde/hde32.c",'hde32.o'),
        @("$mhsrc/hde/hde64.c",'hde64.o')
    )
    $mhobjs=@()
    foreach($item in $mh){
        $o=Join-Path $obj $item[1]
        & $Zig cc @cc -c $item[0] -o $o
        if($LASTEXITCODE -ne 0){ throw "minhook compile failed: $($item[0])" }
        $mhobjs+=$o
    }

    # Hook DLL (C++ sources)
    $dllsrc=@(
        'native/injciv6/hookdll/hookdll.cpp',
        'native/injciv6/src/fkhook.cpp',
        'native/injciv6/src/icv6_log.cpp',
        'native/injciv6/src/icv6_config.cpp',
        'native/injciv6/src/icv6_ipc.cpp',
        'native/injciv6/src/overlay_engine.cpp',
        'native/injciv6/src/enginepatch.cpp',
        'native/injciv6/src/nic_policy.cpp',
        'native/injciv6/src/relay_transport.cpp'
    )
    $dllobjs=@()
    foreach($s in $dllsrc){
        $name=[System.IO.Path]::GetFileNameWithoutExtension($s)
        $o=Join-Path $obj "dll_$name.o"
        & $Zig c++ @cxx -c $s -o $o
        if($LASTEXITCODE -ne 0){ throw "hook compile failed: $s" }
        $dllobjs+=$o
    }
    $dll=Join-Path $out 'hookdll64.dll'
    $advapi='-l' + 'advapi32'
    & $Zig c++ @target -shared -o $dll @dllobjs @mhobjs -lws2_32 -liphlpapi $advapi
    if($LASTEXITCODE -ne 0){ throw 'hook dll link failed' }

    # Injector CLI
    $cliobjs=@()
    $cliIndex=0
    foreach($s in @('native/injciv6/cli/inject.cpp','native/injciv6/src/inject.cpp')){
        $name=[System.IO.Path]::GetFileNameWithoutExtension($s)
        $o=Join-Path $obj "cli${cliIndex}_$name.o"
        $cliIndex++
        & $Zig c++ @cxx -c $s -o $o
        if($LASTEXITCODE -ne 0){ throw "injector compile failed: $s" }
        $cliobjs+=$o
    }
    $exe=Join-Path $out 'CivLinkInject.exe'
    & $Zig c++ @target -o $exe @cliobjs -static -lshell32
    if($LASTEXITCODE -ne 0){ throw 'injector link failed' }

    foreach($f in @($dll,$exe)){
        $h=(Get-FileHash -LiteralPath $f -Algorithm SHA256).Hash
        "{0}  {1}" -f $h,(Split-Path -Leaf $f)
    }

    # Build-time hash manifest for the two binaries the desktop app arms with
    # elevated rights. package.ps1 reads this file and pins the values into
    # CivLink.exe via -ldflags -X civlink/core/inject.dllSHA / toolSHA.
    $manifestLines=foreach($f in @($dll,$exe)){
        $h=(Get-FileHash -LiteralPath $f -Algorithm SHA256).Hash.ToLowerInvariant()
        "{0}  {1}" -f $h,(Split-Path -Leaf $f)
    }
    $manifest=Join-Path $out 'inject-sha256.txt'
    Set-Content -LiteralPath $manifest -Value $manifestLines -Encoding ascii
    Write-Host "wrote $manifest"
} finally { Pop-Location }
