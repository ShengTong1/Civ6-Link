[CmdletBinding()]
param(
    [Parameter(Mandatory)][ValidateSet('Status','Plan','Install','Remove')][string]$Action,
    [Parameter(Mandatory)][ValidateSet('Responder','Lan','Game','Relay')][string]$Feature,
    [Parameter(Mandatory)][string]$Program,
    [ValidatePattern('^[a-zA-Z0-9_-]{1,32}$')][string]$Scope = 'default',
    [ValidateSet('Private','Public','Domain')][string]$Profile = 'Private',
    [string]$InterfaceAlias,
    [string[]]$LocalAddress,
    [string[]]$RemoteAddress,
    [ValidateRange(1,65535)][int]$GamePort = 62056,
    [ValidateRange(1,65436)][int]$DiscoveryBase = 62900,
    [ValidateRange(1,65436)][int]$DiscoveryOverrideBase,
    [ValidateRange(1,65535)][int[]]$DiscoveryPort,
    [ValidateRange(1,65535)][int]$RelayPort = 34800
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

function Quote-Argument([string]$Value) {
    "'" + $Value.Replace("'", "''") + "'"
}

function Get-AddressList([string[]]$Addresses) {
    if (!$Addresses -or !$Addresses.Count) { throw 'Supply exact IP addresses for both LocalAddress and RemoteAddress.' }
    @($Addresses | ForEach-Object {
        $ip = $null
        if ($_ -notmatch '[:.]' -or $_ -match '[/%,]' -or
            ![Net.IPAddress]::TryParse($_, [ref]$ip) -or $ip.IsIPv4MappedToIPv6 -or
            $ip.Equals([Net.IPAddress]::Any) -or $ip.Equals([Net.IPAddress]::IPv6Any)) {
            throw "Expected a literal non-wildcard IP address: $_"
        }
        $ip.ToString()
    } | Sort-Object -Unique)
}

function Test-List($Actual, $Expected) {
    (($Actual | Sort-Object -Unique) -join ',') -eq (($Expected | Sort-Object -Unique) -join ',')
}

function Test-Owned($Rule) {
    $Rule.Name -eq $ruleName -and $Rule.Group -eq $group -and $Rule.Description -eq $owner
}

function Test-Exact($Rule) {
    if (!(Test-Owned $Rule) -or $Rule.DisplayName -ne $ruleName -or
        $Rule.Enabled -ne 'True' -or $Rule.Profile -ne $Profile -or $Rule.Direction -ne 'Inbound' -or
        $Rule.Action -ne 'Allow' -or $Rule.EdgeTraversalPolicy -ne 'Block') { return $false }
    $app = $Rule | Get-NetFirewallApplicationFilter
    $port = $Rule | Get-NetFirewallPortFilter
    $address = $Rule | Get-NetFirewallAddressFilter
    $interface = $Rule | Get-NetFirewallInterfaceFilter
    $service = $Rule | Get-NetFirewallServiceFilter
    $interfaceType = $Rule | Get-NetFirewallInterfaceTypeFilter
    $security = $Rule | Get-NetFirewallSecurityFilter
    $app.Program -eq $programPath -and $app.Package -in @('Any','', $null) -and
        $port.Protocol -in @('UDP','17') -and (Test-List $port.LocalPort $ports) -and
        $port.RemotePort -eq 'Any' -and (Test-List ($address.LocalAddress -replace '/(?:32|128)$') $localIPs) -and
        (Test-List ($address.RemoteAddress -replace '/(?:32|128)$') $remoteIPs) -and (Test-List $interface.InterfaceAlias $InterfaceAlias) -and
        $service.Service -eq 'Any' -and $interfaceType.InterfaceType -eq 'Any' -and
        $security.Authentication -eq 'NotRequired' -and $security.Encryption -eq 'NotRequired' -and
        $security.LocalUser -eq 'Any' -and $security.RemoteUser -eq 'Any' -and $security.RemoteMachine -eq 'Any' -and
        $security.OverrideBlockRules -eq 'False'
}

function Find-PotentialBlock($Rules) {
    foreach ($rule in $Rules) {
        $app = $rule | Get-NetFirewallApplicationFilter
        $appPath = [Environment]::ExpandEnvironmentVariables([string]$app.Program)
        if ($rule.DisplayName -notin @($ruleName, [IO.Path]::GetFileNameWithoutExtension($programPath),
                                      [IO.Path]::GetFileName($programPath)) -and
            $appPath -notin @('Any', $programPath)) { continue }
        $port = $rule | Get-NetFirewallPortFilter
        if ($port.Protocol -notin @('Any','256','UDP','17')) { continue }
        $matchesPort = $false
        foreach ($range in $port.LocalPort) {
            if ($range -eq 'Any') { $matchesPort = $true }
            elseif ($range -match '^(\d+)(?:-(\d+))?$') {
                $lo = [int]$Matches[1]
                $hi = $lo
                if ($Matches[2]) { $hi = [int]$Matches[2] }
                if (@($ports | Where-Object { $_ -ge $lo -and $_ -le $hi }).Count) { $matchesPort = $true }
            } else {
                # Firewall keywords and dynamic ports require policy inspection.
                $matchesPort = $true
            }
        }
        if (!$matchesPort -or ($rule.Profile -ne 'Any' -and $Profile -notin ("$($rule.Profile)" -split ',\s*'))) {
            continue
        }
        $addr = $rule | Get-NetFirewallAddressFilter
        $iface = $rule | Get-NetFirewallInterfaceFilter
        [ordered]@{
            name = $rule.Name; displayName = $rule.DisplayName; program = $appPath
            profile = "$($rule.Profile)"; localPort = @($port.LocalPort); remotePort = @($port.RemotePort)
            localAddress = @($addr.LocalAddress); remoteAddress = @($addr.RemoteAddress)
            interfaceAlias = @($iface.InterfaceAlias); source = $rule.PolicyStoreSource
        }
    }
}

function Invoke-FirewallChange($Local, $Result) {
    if ($Action -eq 'Install') {
        if ($local.Count -gt 1 -or ($local.Count -eq 1 -and !(Test-Exact $local[0]))) {
            throw "Existing rule differs or has another owner. Inspect it before changing anything. $removeCommand"
        }
        if ($local.Count -eq 0) {
            $created = $null
            try {
                $created = New-NetFirewallRule -PolicyStore PersistentStore -Name $ruleName -DisplayName $ruleName `
                    -Group $group -Description $owner -Enabled True -Direction Inbound -Action Allow -Program $programPath `
                    -Protocol UDP -LocalPort $ports -LocalAddress $localIPs -RemoteAddress $remoteIPs `
                    -Profile $Profile -InterfaceAlias $InterfaceAlias -EdgeTraversalPolicy Block
                if (!(Test-Exact $created)) { throw 'Created rule does not match the requested scope.' }
                $result.state = 'Installed'
            } catch {
                if ($created -and (Test-Owned $created)) { $created | Remove-NetFirewallRule }
                throw
            }
        } else { $result.state = 'AlreadyInstalled' }
    } elseif ($Action -eq 'Remove') {
        if ($local.Count -gt 1 -or ($local.Count -eq 1 -and !(Test-Owned $local[0]))) {
            throw 'Refusing to remove a rule with ambiguous ownership.'
        }
        if ($local.Count -eq 1) {
            $local[0] | Remove-NetFirewallRule
            $result.state = 'Removed'
        } else { $result.state = 'Absent' }
    }
}

try {
    if ($Program -notmatch '^[a-zA-Z]:[\\/]') { throw 'Program must be an absolute local EXE path.' }
    $programPath = [IO.Path]::GetFullPath($Program)
    $fileName = [IO.Path]::GetFileName($programPath)
    $allowed = switch ($Feature) {
        Responder { 'CivLink.exe' }
        Lan { 'CivLink.exe'; 'lancheck.exe' }
        Game { 'CivilizationVI.exe'; 'CivilizationVI_DX12.exe' }
        Relay { 'civlink-relay.exe' }
    }
    if ($fileName -notin $allowed) { throw "Unexpected executable for $Feature. Expected: $($allowed -join ', ')." }

    $group = 'CivLink.Inbound.v1'
    $sha = [Security.Cryptography.SHA256]::Create()
    try {
        $key = "$Feature|$($Scope.ToLowerInvariant())|$($programPath.ToLowerInvariant())"
        $id = [BitConverter]::ToString($sha.ComputeHash([Text.Encoding]::UTF8.GetBytes($key))).Replace('-', '').ToLowerInvariant()
    } finally { $sha.Dispose() }
    $ruleName = "$group.$Feature.$id"
    $owner = "CivLink ingress v1 $id"

    $baseCommand = "& $(Quote-Argument $PSCommandPath)"
    $identityArgs = "-Feature $Feature -Scope $(Quote-Argument $Scope) -Program $(Quote-Argument $programPath)"
    $removeCommand = "$baseCommand -Action Remove $identityArgs"
    $installCommand = $null
    if ($Action -ne 'Remove') {
        if ([string]::IsNullOrWhiteSpace($InterfaceAlias) -or ($InterfaceAlias -eq 'Any' -or $InterfaceAlias -match '[*?\[\],]')) {
            throw 'Supply one exact InterfaceAlias from Get-NetAdapter.'
        }
        $localIPs = @(Get-AddressList $LocalAddress)
        $remoteIPs = @(Get-AddressList $RemoteAddress)
        if (@($remoteIPs -match '^(?:ff[0-9a-f]{2}:|255\.255\.255\.255$|(?:22[4-9]|23[0-9])\.)').Count) {
            throw 'RemoteAddress must identify unicast peers.'
        }
        $featurePorts = switch ($Feature) {
            Responder { 62056; 62900 }
            Lan { 46286 }
            Game {
                if (!$DiscoveryPort -or !$DiscoveryPort.Count) { throw 'Supply the observed game discovery ports as DiscoveryPort.' }
                foreach ($port in $DiscoveryPort) {
                    $normal = $port -ge $DiscoveryBase -and $port -lt ($DiscoveryBase + 100)
                    $override = $DiscoveryOverrideBase -and $port -ge $DiscoveryOverrideBase -and $port -lt ($DiscoveryOverrideBase + 100)
                    if (!$normal -and !$override) { throw "Discovery port $port is outside the configured discovery ranges." }
                }
                $GamePort
                $DiscoveryPort
            }
            Relay { $RelayPort }
        }
        $ports = @($featurePorts | Sort-Object -Unique)
        $installCommand = "$baseCommand -Action Install $identityArgs -Profile $Profile -InterfaceAlias $(Quote-Argument $InterfaceAlias)"
        $installCommand += " -LocalAddress $(($localIPs | ForEach-Object { Quote-Argument $_ }) -join ',')"
        $installCommand += " -RemoteAddress $(($remoteIPs | ForEach-Object { Quote-Argument $_ }) -join ',')"
        if ($Feature -eq 'Game') {
            $installCommand += " -GamePort $GamePort -DiscoveryBase $DiscoveryBase -DiscoveryPort $($DiscoveryPort -join ',')"
            if ($DiscoveryOverrideBase) { $installCommand += " -DiscoveryOverrideBase $DiscoveryOverrideBase" }
        }
        if ($Feature -eq 'Relay') { $installCommand += " -RelayPort $RelayPort" }
    }

    $result = [ordered]@{
        schemaVersion = 1; action = $Action; feature = $Feature; ruleName = $ruleName
        program = $programPath; installCommand = $installCommand; removeCommand = $removeCommand
    }
    if ($Action -ne 'Remove') {
        $result.rule = [ordered]@{ direction = 'Inbound'; protocol = 'UDP'; localPort = $ports; remotePort = 'Any'
            program = $programPath; profile = $Profile; interfaceAlias = $InterfaceAlias
            localAddress = $localIPs; remoteAddress = $remoteIPs }
    }
    if ($Action -eq 'Plan') {
        $result.state = 'Planned'
    } else {
        $principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
        $result.isAdministrator = $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
        if ($Action -in @('Install','Remove') -and !$result.isAdministrator) {
            $result.state = 'ElevationRequired'
            $result.message = 'Run the appropriate command in an administrator PowerShell.'
            $result | ConvertTo-Json -Depth 6
            exit 2
        }
        if ($Action -eq 'Install' -and !(Test-Path -LiteralPath $programPath -PathType Leaf)) {
            throw "Install requires the actual EXE on disk: $programPath"
        }
        if ($Action -eq 'Install' -and !(Get-NetAdapter -IncludeHidden | Where-Object Name -eq $InterfaceAlias)) {
            throw "No local adapter has the specified InterfaceAlias: $InterfaceAlias"
        }
        # Enumerate successfully or report the query failure. Name matching is literal.
        if ($Action -in @('Install','Remove')) {
            $mutex = [Threading.Mutex]::new($false, "Global\$ruleName")
            $locked = $false
            try {
                try { $locked = $mutex.WaitOne(10000) }
                catch [Threading.AbandonedMutexException] { $locked = $true }
                if (!$locked) { throw 'Another CivLink firewall operation is in progress for this rule.' }
                $local = @(Get-NetFirewallRule -PolicyStore PersistentStore | Where-Object Name -eq $ruleName)
                Invoke-FirewallChange $local $result
            } finally {
                if ($locked) { $mutex.ReleaseMutex() }
                $mutex.Dispose()
            }
        } else {
            $local = @(Get-NetFirewallRule -PolicyStore PersistentStore | Where-Object Name -eq $ruleName)
            $result.state = 'Inspected'
            $result.localRule = if (!$local.Count) { 'Absent' } elseif ($local.Count -eq 1 -and (Test-Exact $local[0])) { 'Exact' } else { 'Mismatch' }
            $active = @(Get-NetFirewallRule -PolicyStore ActiveStore -TracePolicyStore)
            $own = @($active | Where-Object Name -eq $ruleName)
            $result.activeRule = if (!$own.Count) { 'Absent' } elseif ($own.Count -eq 1 -and (Test-Exact $own[0])) { 'Exact' } else { 'Mismatch' }
            $result.profiles = @(Get-NetFirewallProfile -PolicyStore ActiveStore | ForEach-Object {
                [ordered]@{ name = $_.Name; enabled = "$($_.Enabled)"; defaultInbound = "$($_.DefaultInboundAction)"
                    allowInboundRules = "$($_.AllowInboundRules)"; allowLocalFirewallRules = "$($_.AllowLocalFirewallRules)"
                    notifyOnListen = "$($_.NotifyOnListen)" }
            })
            $result.connections = @(Get-NetConnectionProfile | ForEach-Object {
                [ordered]@{ interfaceAlias = $_.InterfaceAlias; interfaceIndex = $_.InterfaceIndex
                    networkCategory = "$($_.NetworkCategory)" }
            })
            $result.profileMatchesInterface = @($result.connections | Where-Object {
                $_.interfaceAlias -eq $InterfaceAlias -and
                ($_.networkCategory -eq $Profile -or ($Profile -eq 'Domain' -and $_.networkCategory -eq 'DomainAuthenticated'))
            }).Count -gt 0
            $result.potentialBlocks = @(Find-PotentialBlock ($active | Where-Object {
                $_.Enabled -eq 'True' -and $_.Action -eq 'Block' -and $_.Direction -eq 'Inbound'
            }))
            $current = $result.profiles | Where-Object name -eq $Profile
            $result.inboundRulesDisabled = $current.allowInboundRules -eq 'False'
            $result.localRuleMergeDisabled = $current.allowLocalFirewallRules -eq 'False'
            $result.queryUserRisk = $current.enabled -ne 'False' -and $current.defaultInbound -ne 'Allow' -and $result.activeRule -ne 'Exact'
        }
    }
    $result | ConvertTo-Json -Depth 6
} catch {
    [ordered]@{ schemaVersion = 1; action = $Action; state = 'Error'; message = $_.Exception.Message } | ConvertTo-Json
    exit 1
}
