# An on-demand task, never a periodic service restart.
[CmdletBinding()]
param(
 [Parameter(Mandatory)][ValidateSet("akshare-service","scheduler-service","content-service","gateway-web","auth-service","wechat-service","crawler-service","analysis-service","nlp-service","release-service")][string]$Service,
 [Parameter(Mandatory)][string]$Day,
 [Parameter(Mandatory)][string]$Digest,
 [Parameter(Mandatory)][string]$GoRoot,
 [switch]$Probe,
 [switch]$RestoreOnBoot,
 [switch]$PreMigratedContent,
 [string]$PythonPath
)
$ErrorActionPreference="Stop"
$now=[TimeZoneInfo]::ConvertTimeBySystemTimeZoneId([datetime]::UtcNow,'China Standard Time')
$stamp=$now.ToString("HH:mm:ss")
$ports=@{'akshare-service'=8087;'scheduler-service'=8086;'content-service'=8082;'gateway-web'=8079}
$regular=$ports.ContainsKey($Service) -and (($stamp -ge '09:10:00' -and $stamp -lt '09:42:00') -or ($stamp -ge '12:50:00' -and $stamp -lt '13:45:00'))
$ports+=@{'auth-service'=8081;'wechat-service'=8088;'crawler-service'=8083;'analysis-service'=8084;'nlp-service'=8085;'release-service'=8099}
$exe=Join-Path $GoRoot "bin\$Service.exe"
function Write-WatchRecovery([string]$Message,[int]$Id){
 $type=if($Id -eq 923){'Error'}else{'Information'}
 Write-EventLog -LogName Application -Source YuqingAStockWatch -EntryType $type -EventId $Id -Message "$Service $Message"
}
try {
 if(!$Probe){
  if($now.ToString("yyyy-MM-dd") -ne $Day -or $stamp -ge '13:45:00'){exit 0}
  if(!$regular){
   if(!$RestoreOnBoot){exit 0}
   if($stamp -lt '09:04:00' -or $stamp -ge '09:10:00'){
    $boot=(Get-CimInstance Win32_OperatingSystem).LastBootUpTime
    if(!$boot -or $boot.Date -ne $now.Date -or $now -lt $boot -or $now -gt $boot.AddMinutes(15)){exit 0}
   }
  }
 }
 if ((Get-FileHash -LiteralPath $exe -Algorithm SHA256).Hash -ne $Digest){throw 'binary changed'}
 if (Get-Process -Name $Service -ErrorAction SilentlyContinue){Write-WatchRecovery 'process exists, no action' 922;exit 0}
 $listeners=[Net.NetworkInformation.IPGlobalProperties]::GetIPGlobalProperties().GetActiveTcpListeners()
 if ($listeners.Port -contains $ports[$Service]){throw 'occupied port'}
 if ($Service -eq 'gateway-web' -and $listeners.Port -contains 80){throw 'occupied HTTP port'}
 if ($Probe){throw 'no process, probe will not start one'}
 $env:YUQING_GATEWAY_HTTP_ADDRS=':8079,:80'
 $env:YUQING_GATEWAY_ADDR=':8079'
 $env:YUQING_GATEWAY_URL='http://127.0.0.1:8079'
 $env:YUQING_DB_CONFIG_PATH=Join-Path $GoRoot 'data\database-config.json'
 if($PreMigratedContent -and $Service -eq 'content-service'){$env:YUQING_POSTGRES_PREMIGRATED='1'}
 $env:YUQING_SCHEDULER_URL='http://127.0.0.1:8086'
 $env:YUQING_ASTOCK_AUCTION_URL='http://127.0.0.1:8087'
 $env:YUQING_ASTOCK_HOLDING_URL='http://127.0.0.1:8087'
 $env:YUQING_JIN10_FULL_ENABLED='true'
 if(!$env:YUQING_RELEASE_DIR){$env:YUQING_RELEASE_DIR=Join-Path (Split-Path $GoRoot -Parent) 'release'}
 if(!$env:YUQING_RELEASE_URL){$env:YUQING_RELEASE_URL='http://10.15.0.7:8099'}
 if(!$env:YUQING_STOCK_RESEARCH_URL){$env:YUQING_STOCK_RESEARCH_URL='http://127.0.0.1:8087'}
 $opts=@{FilePath=$exe;WorkingDirectory=$GoRoot;WindowStyle='Hidden';PassThru=$true}
 if ($Service -eq 'akshare-service'){
  $py=if($PythonPath){(Resolve-Path -LiteralPath $PythonPath).Path}else{(Get-Command python.exe -CommandType Application -ErrorAction Stop | Select-Object -First 1).Source}
  $opts.ArgumentList=@('--host','127.0.0.1','--port','8087','--python',('"'+$py+'"'))
 }
 $name="$Service-$(Get-Date -Format yyyyMMdd-HHmmss)"
 $opts.RedirectStandardOutput=Join-Path $PSScriptRoot "$name.out.log"
 $opts.RedirectStandardError=Join-Path $PSScriptRoot "$name.err.log"
 $process=Start-Process @opts
 Write-WatchRecovery "started PID $($process.Id), waiting for health check" 922
 # Dedicated task stays with the recovered service. It has no execution time limit.
 $process.WaitForExit()
 exit $process.ExitCode
} catch {
 Write-WatchRecovery "recovery blocked or failed ($($_.Exception.GetType().Name))" 923
 exit 1
}
