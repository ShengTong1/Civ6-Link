$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$script = Join-Path $PSScriptRoot 'civlink-firewall.ps1'
$checks = 0
function Assert-That([bool]$OK, [string]$Context) {
    $script:checks++
    if (!$OK) { throw "FAIL: $Context" }
}
function Assert-Throws([scriptblock]$Operation, [string]$Pattern) {
    $message = ''
    try { & $Operation } catch { $message = $_.Exception.Message }
    Assert-That ($message -like $Pattern) "expected $Pattern, received $message"
}

$programPath = "C:\Games\O'Brien\CivilizationVI_DX12.exe"
$scopeArgs = @{ Feature = 'Game'; Program = $programPath; Scope = 'home'; Profile = 'Private'
    InterfaceAlias = 'Ethernet 2'; LocalAddress = @('192.0.2.4','192.0.2.255')
    RemoteAddress = @('192.0.2.10'); DiscoveryPort = @(62901,62900,62901) }
$plan = (& $script -Action Plan @scopeArgs) | ConvertFrom-Json
Assert-That ($plan.state -eq 'Planned') 'plan succeeds without access to firewall'
Assert-That (($plan.rule.localPort -join ',') -eq '62056,62900,62901') 'only selected game ports'
Assert-That ($plan.installCommand.Contains("O''Brien")) 'PowerShell quoted program path'
Assert-That ($plan.removeCommand.EndsWith((("'$programPath'").Replace("O'Brien", "O''Brien")))) 'exact remove command'
$again = (& $script -Action Plan @scopeArgs) | ConvertFrom-Json
Assert-That ($again.ruleName -eq $plan.ruleName) 'rule ID is stable'
$invalid = $scopeArgs.Clone()
$invalid.DiscoveryPort = @(80)
Assert-That (((& $script -Action Plan @invalid) | ConvertFrom-Json).state -eq 'Error') 'reject unrelated discovery port'
$invalid = $scopeArgs.Clone()
$invalid.RemoteAddress = @('Any')
Assert-That (((& $script -Action Plan @invalid) | ConvertFrom-Json).state -eq 'Error') 'reject wildcard peer'
$invalid = $scopeArgs.Clone()
$invalid.InterfaceAlias = 'Any'
Assert-That (((& $script -Action Plan @invalid) | ConvertFrom-Json).state -eq 'Error') 'reject wildcard interface'

# Load the production functions into this test scope. No calls reach NetSecurity.
$tokens = $errors = $null
$ast = [Management.Automation.Language.Parser]::ParseFile($script, [ref]$tokens, [ref]$errors)
Assert-That ($errors.Count -eq 0) 'PowerShell syntax'
$functions = $ast.FindAll({ param($node) $node -is [Management.Automation.Language.FunctionDefinitionAst] }, $false)
foreach ($definition in $functions) { . ([scriptblock]::Create($definition.Extent.Text)) }

$ruleName = $plan.ruleName
$group = 'CivLink.Inbound.v1'
$owner = 'CivLink ingress v1 mock-id'
$Profile = $scopeArgs.Profile
$InterfaceAlias = $scopeArgs.InterfaceAlias
$ports = $plan.rule.localPort
$localIPs = $scopeArgs.LocalAddress
$remoteIPs = $scopeArgs.RemoteAddress
$removeCommand = $plan.removeCommand
$store = [System.Collections.Generic.List[object]]::new()
$createCount = $removeCount = 0
$breakReadBack = $false

function New-NetFirewallRule($PolicyStore, $Name, $DisplayName, $Group, $Description, $Enabled, $Direction,
                             $Action, $Program, $Protocol, $LocalPort, $LocalAddress, $RemoteAddress,
                             $Profile, $InterfaceAlias, $EdgeTraversalPolicy) {
    $script:createCount++
    Assert-That ($PolicyStore -eq 'PersistentStore') 'writes to the local persistent store'
    $rule = [pscustomobject]@{ Name = $Name; DisplayName = $DisplayName; Group = $Group; Description = $Description
        Enabled = $Enabled; Direction = $Direction; Action = $Action; Program = $Program; Protocol = $Protocol
        LocalPort = $LocalPort; RemotePort = 'Any'; LocalAddress = $LocalAddress; RemoteAddress = $RemoteAddress
        Profile = $Profile; InterfaceAlias = $InterfaceAlias; EdgeTraversalPolicy = $EdgeTraversalPolicy
        PolicyStoreSource = $PolicyStore; Package = '' }
    if ($breakReadBack) { $rule.RemotePort = '62056' }
    $store.Add($rule)
    $rule
}
function Remove-NetFirewallRule {
    param([Parameter(ValueFromPipeline)]$InputObject)
    process {
        $script:removeCount++
        if (!$store.Remove($InputObject)) { throw 'Unexpected deletion' }
    }
}
function Get-NetFirewallApplicationFilter { process { $_ } }
function Get-NetFirewallPortFilter { process { $_ } }
function Get-NetFirewallAddressFilter { process { $_ } }
function Get-NetFirewallInterfaceFilter { process { $_ } }
function Get-NetFirewallServiceFilter { process { @{ Service = 'Any' } } }
function Get-NetFirewallInterfaceTypeFilter { process { @{ InterfaceType = 'Any' } } }
function Get-NetFirewallSecurityFilter {
    process {
        @{ Authentication = 'NotRequired'; Encryption = 'NotRequired'; LocalUser = 'Any'
            RemoteUser = 'Any'; RemoteMachine = 'Any'; OverrideBlockRules = 'False' }
    }
}

$Action = 'Install'
$result = @{}
Invoke-FirewallChange @($store.ToArray()) $result
Assert-That ($result.state -eq 'Installed' -and $store.Count -eq 1) 'install'
Invoke-FirewallChange @($store.ToArray()) $result
Assert-That ($result.state -eq 'AlreadyInstalled' -and $createCount -eq 1) 'identical install is idempotent'
$store[0].Group = 'Unrelated group'
Assert-Throws { Invoke-FirewallChange @($store.ToArray()) $result } '*Existing rule differs*'
$Action = 'Remove'
Assert-Throws { Invoke-FirewallChange @($store.ToArray()) $result } '*ambiguous ownership*'
$store[0].Group = $group
Assert-That ($removeCount -eq 0) 'never remove other owner'
Invoke-FirewallChange @($store.ToArray()) $result
Assert-That ($result.state -eq 'Removed' -and $store.Count -eq 0) 'remove exact rule'
Invoke-FirewallChange @($store.ToArray()) $result
Assert-That ($result.state -eq 'Absent' -and $removeCount -eq 1) 'remove is idempotent'

$Action = 'Install'
$breakReadBack = $true
Assert-Throws { Invoke-FirewallChange @($store.ToArray()) $result } '*Created rule does not match*'
Assert-That ($store.Count -eq 0 -and $removeCount -eq 2) 'read-back failure rolls back'
$block = [pscustomobject]@{ Name = 'example-block'; DisplayName = 'CivilizationVI_DX12'; Program = $programPath
    Profile = 'Private, Public'; Protocol = '17'; LocalPort = '62900-62999'; RemotePort = 'Any'
    LocalAddress = 'Any'; RemoteAddress = 'Any'; InterfaceAlias = 'Any'; PolicyStoreSource = 'GPO' }
Assert-That (@(Find-PotentialBlock @($block)).Count -eq 1) 'query recognizes same-program overlapping block'
$block.LocalPort = '8080'
Assert-That (@(Find-PotentialBlock @($block)).Count -eq 0) 'filter unrelated port'

# Verify the real privilege gate on ordinary hosts before any NetSecurity write.
$principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
if (!$principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    $denied = (& $script -Action Install @scopeArgs) | ConvertFrom-Json
    Assert-That ($LASTEXITCODE -eq 2 -and $denied.state -eq 'ElevationRequired') 'non-admin exit and diagnosis'
    Assert-That ($denied.installCommand -eq $plan.installCommand) 'non-admin receives the precise command'
}
"Firewall regression passed ($checks checks)"
