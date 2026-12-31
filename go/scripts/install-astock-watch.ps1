# Run as an administrator on the existing application host.
[CmdletBinding()]
param(
 [Parameter(Mandatory)][ValidatePattern('^\d{4}-\d{2}-\d{2}$')][string]$Day,
 [Parameter(Mandatory)][string]$GoRoot,
 [Parameter(Mandatory)][string]$WatchExe,
 [PSCredential]$TaskCredential,
 [switch]$TrackOpening,
 [switch]$PreMigratedContent,
 [switch]$RestoreOnBoot
)
$ErrorActionPreference='Stop'
$dayStart=[datetime]::ParseExact($Day,'yyyy-MM-dd',[Globalization.CultureInfo]::InvariantCulture)
if((Get-TimeZone).Id -ne 'China Standard Time'){throw 'Expected China Standard Time'}
if($dayStart.AddHours(14) -lt (Get-Date)){throw 'Date is in the past'}
$GoRoot=(Resolve-Path -LiteralPath $GoRoot).Path
$dest=Join-Path $GoRoot "runtime-logs\astock-watch-$Day"
$identity=[Security.Principal.WindowsIdentity]::GetCurrent().Name
if($TaskCredential){
 if(($TaskCredential.UserName -split '\\')[-1] -ne $env:USERNAME){throw 'Only the existing deployment identity may own these tasks'}
 $owner=@{User=$identity;Password=$TaskCredential.GetNetworkCredential().Password;RunLevel='Limited'}
}else{
 $owner=@{Principal=(New-ScheduledTaskPrincipal -UserId $identity -LogonType Interactive -RunLevel Limited)}
}
$prefix="Yuqing-AStock-$Day"
$ps=Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
$services=@('akshare-service','scheduler-service','content-service','gateway-web')
$periods=@('morning','afternoon')
if($RestoreOnBoot){
 if(!$TaskCredential){throw 'Boot recovery requires a batch logon credential'}
 if((Get-Date) -ge $dayStart.AddHours(13).AddMinutes(45)){throw 'Watch has ended'}
 $services+=@('auth-service','wechat-service','crawler-service','analysis-service','nlp-service','release-service')
 $periods+='boot'
}elseif(Get-ScheduledTask -TaskName "$prefix-boot" -ErrorAction SilentlyContinue){
 throw 'Existing boot plan requires -RestoreOnBoot'
}
$digests=@{}
foreach($service in $services){
 $digests[$service]=(Get-FileHash -LiteralPath (Join-Path $GoRoot "bin\$service.exe") -Algorithm SHA256).Hash
}
$python=(Get-Command python.exe -CommandType Application -ErrorAction Stop | Select-Object -First 1).Source
foreach($name in ($services+$periods)){
 $old=Get-ScheduledTask -TaskName "$prefix-$name" -ErrorAction SilentlyContinue
 if($old -and ($old.State -eq 'Running' -or $old.Description -ne "Yuqing stock watch $Day")){throw "Unexpected or busy task $name"}
}
if(![Diagnostics.EventLog]::SourceExists('YuqingAStockWatch')){New-EventLog -LogName Application -Source YuqingAStockWatch}
New-Item -ItemType Directory -Path $dest -Force |Out-Null
$binary=Join-Path $dest 'astock-watch.exe'
$restore=Join-Path $dest 'restore-astock-service.ps1'
Copy-Item -LiteralPath $WatchExe -Destination $binary -Force
Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'restore-astock-service.ps1') -Destination $restore -Force
if((Get-FileHash -LiteralPath $binary).Hash -ne (Get-FileHash -LiteralPath $WatchExe).Hash){throw 'watch copy verification failed'}
$settings=New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -ExecutionTimeLimit ([TimeSpan]::Zero) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
foreach ($service in $services) {
 $arg='-NoProfile -NonInteractive -WindowStyle Hidden -File "{0}" -Service {1} -Day {2} -Digest {3} -GoRoot "{4}"' -f $restore,$service,$Day,$digests[$service],$GoRoot
 if($RestoreOnBoot){$arg+=' -RestoreOnBoot'}
 if($PreMigratedContent -and $service -eq 'content-service'){$arg+=' -PreMigratedContent'}
 if($service -eq 'akshare-service'){$arg+=' -PythonPath "'+$python+'"'}
 $action=New-ScheduledTaskAction -Execute $ps -Argument $arg -WorkingDirectory $GoRoot
 Register-ScheduledTask -TaskName "$prefix-$service" -Action $action -Settings $settings @owner -Description "Yuqing stock watch $Day" -Force|Out-Null
}
$settings=New-ScheduledTaskSettingsSet -StartWhenAvailable -WakeToRun -MultipleInstances IgnoreNew -ExecutionTimeLimit (New-TimeSpan -Minutes 70) -RestartCount 2 -RestartInterval (New-TimeSpan -Minutes 1) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
foreach ($period in @('morning','afternoon')) {
 $start=if($period -eq 'morning'){$dayStart.AddHours(9).AddMinutes(10)}else{$dayStart.AddHours(12).AddMinutes(50)}
 $minutes=if($period -eq 'morning'){32}else{55}
 $trigger=New-ScheduledTaskTrigger -Once -At $start -RepetitionInterval (New-TimeSpan -Minutes 1) -RepetitionDuration (New-TimeSpan -Minutes $minutes)
 $arg='-date {0} -period {1} -dir "{2}"' -f $Day,$period,$dest
 if($period -eq 'morning' -and (Get-Date) -ge $start.AddMinutes($minutes)){$arg+=' -review-morning'}
 elseif($period -eq 'morning' -and $TrackOpening){$arg+=' -reference-python "'+$python+'"'}
 $action=New-ScheduledTaskAction -Execute $binary -Argument $arg -WorkingDirectory $GoRoot
 Register-ScheduledTask -TaskName "$prefix-$period" -Action $action -Trigger $trigger @owner -Settings $settings -Description "Yuqing stock watch $Day" -Force|Out-Null
}
if($RestoreOnBoot){
 $trigger=New-ScheduledTaskTrigger -AtStartup
 $trigger.StartBoundary=$dayStart.ToString('s')
 $trigger.EndBoundary=$dayStart.AddHours(13).AddMinutes(45).ToString('s')
 $arg='-date {0} -period boot -dir "{1}"' -f $Day,$dest
 $action=New-ScheduledTaskAction -Execute $binary -Argument $arg -WorkingDirectory $GoRoot
 $bootSettings=New-ScheduledTaskSettingsSet -StartWhenAvailable -MultipleInstances IgnoreNew -ExecutionTimeLimit (New-TimeSpan -Minutes 6) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
 $triggers=@($trigger)
 if($TrackOpening){
  $early=New-ScheduledTaskTrigger -Once -At $dayStart.AddHours(9).AddMinutes(4)
  $early.EndBoundary=$dayStart.AddHours(9).AddMinutes(10).ToString('s')
  $triggers+=$early
 }
 Register-ScheduledTask -TaskName "$prefix-boot" -Action $action -Trigger $triggers @owner -Settings $bootSettings -Description "Yuqing stock watch $Day" -Force|Out-Null
}
Write-Output "Installed $prefix at $dest"
