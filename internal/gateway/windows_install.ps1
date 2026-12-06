$ErrorActionPreference='Stop'
$mtJoin='@BUNDLE@'
$version='@VERSION@'
$release='@RELEASE@'
[Net.ServicePointManager]::SecurityProtocol=[Net.SecurityProtocolType]::Tls12
$arch=if($env:PROCESSOR_ARCHITECTURE -eq 'ARM64' -or $env:PROCESSOR_ARCHITEW6432 -eq 'ARM64'){'arm64'}else{'amd64'}
$asset="@PREFIX@-windows-$arch.zip"
$exeName='@EXE@'
$gatewayRole=@GATEWAY@
$dir=Join-Path $env:LOCALAPPDATA 'Magterm\bin'
$target=Join-Path $dir $exeName
$legacy=Join-Path $dir 'magterm.exe'
$legacyState=Join-Path $env:USERPROFILE '.magterm\joined_relay.json'
$homeDir=if($gatewayRole){Join-Path $env:USERPROFILE '.magterm'}else{Join-Path $env:APPDATA 'Magterm'}
if($env:MAGTERM_HOME -and [IO.Path]::GetFullPath($env:MAGTERM_HOME) -ine [IO.Path]::GetFullPath($homeDir)){throw 'Custom MAGTERM_HOME: use the explicit installation workflow'}
if(!$gatewayRole -and (Test-Path (Join-Path $homeDir 'magterm.db'))){throw 'The endpoint home contains an independent controller database; refusing to overwrite it.'}
$stage=Join-Path $env:TEMP ('magterm-'+[guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $stage | Out-Null
$zip=Join-Path $stage $asset
$manifest=Join-Path $stage 'SHA256SUMS.txt'
$sig=Join-Path $stage 'SHA256SUMS.sig'
$backup=$null
$oldTask=$null
$oldReg=$null
$swapped=$false
$joined=$false
$mutating=$false
$stopped=@()
$next=$null
$rk='HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
$state=Join-Path $homeDir 'joined_relay.json'
$oldState=$null
function Get-MagtermRelease([string]$base) {
  foreach($f in @('SHA256SUMS.txt','SHA256SUMS.sig',$asset)){
    Invoke-WebRequest -UseBasicParsing -TimeoutSec 60 -Uri ($base+'/'+$f) -OutFile (Join-Path $stage $f)
  }
  $bytes=[IO.File]::ReadAllBytes($manifest)
  $rsa=New-Object Security.Cryptography.RSACryptoServiceProvider
  try {
    $rsa.FromXmlString('@KEY@')
    if(!$rsa.VerifyData($bytes,'SHA256',[IO.File]::ReadAllBytes($sig))){throw 'Release signature invalid'}
  } finally {$rsa.Dispose()}
  $lines=[IO.File]::ReadAllLines($manifest)
  if($lines[0] -cne "# magterm release v$release"){throw 'Release version mismatch'}
  $row=@($lines | Where-Object {$_ -match ('^[0-9a-fA-F]{64}\s+\*?'+[regex]::Escape($asset)+'$')})
  if($row.Count -ne 1 -or (Get-FileHash -Algorithm SHA256 -LiteralPath $zip).Hash -ine $row[0].Substring(0,64)){throw 'Release archive SHA256 mismatch'}
}
try {
  @DOWNLOAD@
  $ext=Join-Path $stage 'unpacked'
  Expand-Archive -LiteralPath $zip -DestinationPath $ext
  $files=@(Get-ChildItem -LiteralPath $ext -Recurse -File -Filter $exeName)
  if($files.Count -ne 1){throw 'Unexpected release archive contents'}
  $candidate=$files[0].FullName
  $reported=(& $candidate version | Out-String).Trim()
  if($LASTEXITCODE -ne 0 -or $reported -ne $version){throw 'Installed candidate version mismatch'}
  # Stop only known managed agent executables, never arbitrary PATH programs.
  $owned=@($target)
  if(!$gatewayRole -and (Test-Path -LiteralPath $legacyState)){
    $legacyBinding=Get-Content -LiteralPath $legacyState -Raw | ConvertFrom-Json
    if($legacyBinding.r -ne 'gateway' -and $legacyBinding.role -ne 'gateway'){$owned+= $legacy}
  }
  $procs=@(Get-CimInstance Win32_Process | Where-Object {$_.ExecutablePath -and $owned -contains $_.ExecutablePath})
  foreach($p in $procs){
    if($p.CommandLine -notmatch '^\s*(?:"[^"]+"|\S+)\s+agent\s*$'){throw 'A managed executable is running a non-agent process; refusing to replace it'}
  }
  $task=Get-ScheduledTask -TaskName Magterm -ErrorAction SilentlyContinue
  if($task){
    $actions=@($task.Actions)
    if($actions.Count -ne 1 -or $actions[0].Arguments -ne 'agent' -or $owned -notcontains $actions[0].Execute.Trim('"')){throw 'An unrelated Magterm startup task exists; refusing to replace it'}
    $oldTask=Export-ScheduledTask -TaskName Magterm
  }
  $reg=(Get-ItemProperty $rk -Name Magterm -ErrorAction SilentlyContinue).Magterm
  if($reg){
    if(!(@($owned | ForEach-Object {'"'+$_+'" agent'}) -contains $reg)){throw 'An unrelated Magterm startup entry exists'}
    $oldReg=$reg
  }
  if(Test-Path -LiteralPath $target){
    $previous=(& $target version | Out-String).Trim()
    if($LASTEXITCODE -ne 0 -or $previous -notmatch '^\d+\.\d+\.\d+$'){throw 'Cannot identify existing managed binary'}
    if([version]$previous -gt [version]$version){throw 'Refusing to downgrade newer installed version'}
  }
  if(Test-Path -LiteralPath $state){$oldState=[IO.File]::ReadAllBytes($state)}
  $mutating=$true
  if($oldTask){Unregister-ScheduledTask -TaskName Magterm -Confirm:$false}
  if($oldReg){Remove-ItemProperty $rk -Name Magterm}
  foreach($p in $procs){Stop-Process -Id $p.ProcessId -Force -ErrorAction Stop; $stopped+= $p; Wait-Process -Id $p.ProcessId -Timeout 10 -ErrorAction SilentlyContinue}
  New-Item -ItemType Directory -Force -Path $dir | Out-Null
  $next=$target+'.next-'+[guid]::NewGuid().ToString('N')
  Copy-Item -LiteralPath $candidate -Destination $next
  if(Test-Path -LiteralPath $target){
    $backup=$target+'.rollback-'+[guid]::NewGuid().ToString('N')
    [IO.File]::Replace($next,$target,$backup)
  }else{[IO.File]::Move($next,$target)}
  $swapped=$true
  $uPath=[Environment]::GetEnvironmentVariable('Path','User')
  if(-not ($uPath -split ';' | Where-Object {$_ -eq $dir})){
    [Environment]::SetEnvironmentVariable('Path',(([string]$uPath).TrimEnd(';')+';'+$dir).TrimStart(';'),'User')
  }
  $env:Path+=';'+$dir
  & $target join --autostart $mtJoin
  if($LASTEXITCODE -ne 0){throw 'Endpoint join/startup failed; see service.log'}
  $joined=$true
  if(!$gatewayRole -and $owned -contains $legacy -and $legacy -ine $target){
    # Old full-gateway installations may contain independent state; preserve
    # the database and executable if it is not an owned legacy endpoint.
    if(Test-Path -LiteralPath $legacyState){Remove-Item -LiteralPath $legacyState -Force}
    if((Test-Path -LiteralPath $legacy) -and !(Test-Path (Join-Path $env:USERPROFILE '.magterm\magterm.db'))){Remove-Item -LiteralPath $legacy -Force}
  }
  if($backup){Remove-Item -LiteralPath $backup -Force}
  Write-Host "Magterm $version installed; check controller for online registration."
} catch {
  if($mutating -and !$joined){
    # Do not erase a new pairing or replace a running candidate blindly.
    $running=if($swapped){@(Get-CimInstance Win32_Process | Where-Object {$_.ExecutablePath -ieq $target})}else{@()}
    foreach($p in $running){if($p.CommandLine -match '^\s*(?:"[^"]+"|\S+)\s+agent\s*$'){Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue}}
    if($swapped){
      if($backup -and (Test-Path -LiteralPath $backup)){[IO.File]::Replace($backup,$target,$null)}
      elseif(Test-Path -LiteralPath $target){Remove-Item -LiteralPath $target -Force}
    }
    if($swapped){
      if($null -ne $oldState){[IO.File]::WriteAllBytes($state,$oldState)}elseif(Test-Path -LiteralPath $state){Remove-Item -LiteralPath $state -Force}
      $newTask=Get-ScheduledTask -TaskName Magterm -ErrorAction SilentlyContinue
      if($newTask -and @($newTask.Actions).Count -eq 1 -and $newTask.Actions[0].Execute.Trim('"') -ieq $target -and $newTask.Actions[0].Arguments -eq 'agent'){Unregister-ScheduledTask -TaskName Magterm -Confirm:$false}
    }
    $newReg=(Get-ItemProperty $rk -Name Magterm -ErrorAction SilentlyContinue).Magterm
    if($swapped -and $newReg -ieq ('"'+$target+'" agent')){Remove-ItemProperty $rk -Name Magterm -ErrorAction SilentlyContinue}
    if($oldTask){Register-ScheduledTask -TaskName Magterm -Xml $oldTask -Force | Out-Null}
    if($oldReg){Set-ItemProperty $rk -Name Magterm -Value $oldReg}
    foreach($p in $stopped){if(Test-Path -LiteralPath $p.ExecutablePath){Start-Process -FilePath $p.ExecutablePath -ArgumentList 'agent' -WindowStyle Hidden}}
  }
  throw
} finally {if($next -and (Test-Path -LiteralPath $next)){Remove-Item -LiteralPath $next -Force -ErrorAction SilentlyContinue}; Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue}
