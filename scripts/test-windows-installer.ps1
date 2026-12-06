# Run only the installer ownership policy; never touch the real startup entries.
$ErrorActionPreference='Stop'
$src=[IO.File]::ReadAllText((Join-Path $PSScriptRoot '../internal/gateway/windows_install.ps1')).Replace('@DOWNLOAD@','').Replace('@GATEWAY@','$false')
$tokens=$null; $errors=$null
$ast=[Management.Automation.Language.Parser]::ParseInput($src,[ref]$tokens,[ref]$errors)
if($errors.Count -ne 0){throw ($errors | Out-String)}
$fn=$ast.Find({param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq 'Test-MagtermLegacyEndpoint'},$true)
if(!$fn){throw 'Missing installer ownership policy'}
. ([scriptblock]::Create($fn.Extent.Text))
$path='C:\Users\Test User\AppData\Local\Magterm\bin\magterm.exe'
$agent=[pscustomobject]@{CommandLine=('"'+$path+'" agent')}
$controller=[pscustomobject]@{CommandLine=('"'+$path+'" serve')}
$task=[pscustomobject]@{Actions=@([pscustomobject]@{Execute=$path;Arguments='agent'})}
$run='"'+$path+'" agent'
function Assert-Case($name,[bool]$actual,[bool]$expected){
  if($actual -ne $expected){throw "$name expected $expected got $actual"}
  Write-Host "PASS $name"
}
Assert-Case 'orphan legacy endpoint after unbind with database' (Test-MagtermLegacyEndpoint $null @($agent) $null $null $path $true) $true
Assert-Case 'legacy task evidence' (Test-MagtermLegacyEndpoint $null @() $task $null $path $true) $true
Assert-Case 'legacy Run evidence' (Test-MagtermLegacyEndpoint $null @() $null $run $path $true) $true
Assert-Case 'old endpoint pairing' (Test-MagtermLegacyEndpoint ([pscustomobject]@{r='terminal'}) @() $null $null $path $true) $true
Assert-Case 'protect independent controller' (Test-MagtermLegacyEndpoint $null @($controller) $null $null $path $true) $false
Assert-Case 'protect active controller with orphan agent' (Test-MagtermLegacyEndpoint $null @($agent,$controller) $null $null $path $true) $false
Assert-Case 'protect gateway binding' (Test-MagtermLegacyEndpoint ([pscustomobject]@{r='gateway'}) @($agent) $null $null $path $true) $false
Assert-Case 'ambiguous dormant controller with DB' (Test-MagtermLegacyEndpoint $null @() $null $null $path $true) $false
Assert-Case 'orphan executable without DB' (Test-MagtermLegacyEndpoint $null @() $null $null $path $false) $true
