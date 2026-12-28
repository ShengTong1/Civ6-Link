param([switch]$WindowsHost,[string]$Distro='Ubuntu')
$ErrorActionPreference='Stop'
Set-Location (Split-Path -Parent $PSScriptRoot)
$windows=(Resolve-Path 'build\lancheck.exe').Path
$linux='./build/lancheck-linux'
if($Distro -notmatch '^[a-zA-Z0-9._-]+$'){throw 'Invalid WSL distro'}
$assign=@(wsl.exe -d $Distro --exec ip -o -4 address show eth0)
if(($assign -join ' ') -notmatch 'inet ([0-9.]+)/'){throw 'No WSL IPv4'}
$guest=$Matches[1]
$routes=@(wsl.exe -d $Distro --exec ip -4 route show default)
if(($routes -join ' ') -notmatch 'default via ([0-9.]+)'){throw 'No WSL private gateway'}
$gateway=$Matches[1]
$nic=Get-NetIPAddress -AddressFamily IPv4 -IPAddress $gateway
if($nic.InterfaceAlias -notlike 'vEthernet (WSL*'){throw 'Only isolated WSL NAT networks are supported'}
function New-LabEndpoint([bool]$win,[string]$flags){
    $p=New-Object System.Diagnostics.Process
    $cfg=$p.StartInfo
    $cfg.UseShellExecute=$false
    $cfg.CreateNoWindow=$true
    $cfg.RedirectStandardInput=$true
    $cfg.RedirectStandardOutput=$true
    $cfg.StandardOutputEncoding=[Text.Encoding]::UTF8
    $cfg.WorkingDirectory=(Get-Location).Path
    if($win){$cfg.FileName=$windows;$cfg.Arguments=$flags}
    else{$cfg.FileName='wsl.exe';$cfg.Arguments="-d $Distro --exec $linux $flags"}
    if(!$p.Start()){throw 'Failed to start lab fixture'}
    return $p
}
$ip=if($WindowsHost){$gateway}else{$guest}
$server=New-LabEndpoint $WindowsHost.IsPresent "-host $ip"
try{
    $line=$server.StandardOutput.ReadLineAsync()
    if(!$line.Wait(8000) -or $line.Result -notmatch '^CLAN1-[\w-]{28}$'){throw 'Missing temporary code'}
    $client=New-LabEndpoint (!$WindowsHost.IsPresent) '-broadcast'
    try {
        $client.StandardInput.WriteLine($line.Result)
        $client.StandardInput.Close()
        if(!$client.WaitForExit(22000)){throw 'Peer timeout'}
        $client.StandardOutput.ReadToEnd()
        if($client.ExitCode -ne 0){throw "Peer result $($client.ExitCode)"}
    } finally { $client.Dispose() }
} finally {
    if(!$server.HasExited){$server.StandardInput.Close()}
    if(!$server.WaitForExit(4000)){throw "Host did not stop"}
    $server.StandardOutput.ReadToEnd()
    if($server.ExitCode -ne 0){throw "Host did not finish normally"}
    $server.Dispose()
}