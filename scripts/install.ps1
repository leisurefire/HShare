$ErrorActionPreference='Stop'
$dir=Join-Path $env:LOCALAPPDATA 'Programs\HShare'
$key='HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\HShare'
$link=Join-Path ([Environment]::GetFolderPath('Programs')) 'HShare.lnk'
if((Test-Path -LiteralPath "$dir\HShare.exe") -and (Get-Process -Name HShare -ErrorAction SilentlyContinue)){throw 'Please quit HShare from the tray first.'}
if((Test-Path -LiteralPath $dir) -and (!(Test-Path -LiteralPath "$dir\HShare.install.json") -or ((Get-Item -LiteralPath $dir).Attributes -band [IO.FileAttributes]::ReparsePoint))){throw 'Existing target is not a managed HShare installation'}
if((Test-Path -LiteralPath $link) -and !(Test-Path -LiteralPath "$dir\HShare.install.json")){throw 'Start shortcut already exists'}
$files='HShare.exe','icon.ico','uninstall.ps1','HShare-source.zip','GPL-3.0.txt','HuaweiShare-NOTICE.txt'
$previous=$null
if(Test-Path -LiteralPath "$dir\HShare.install.json"){
 $previous=Get-Content -LiteralPath "$dir\HShare.install.json" -Raw|ConvertFrom-Json
 if(Get-Process -Name nekodrop-huaweishare,honshare-winrt -ErrorAction SilentlyContinue|Where-Object {$_.Path -and (Split-Path -Parent $_.Path) -eq $dir}){throw 'HShare helper still running'}
}
$hashes=@{}
foreach($file in $files){$hashes[$file]=(Get-FileHash -LiteralPath "$PSScriptRoot\$file").Hash}
[IO.Directory]::CreateDirectory($dir)|Out-Null
foreach($file in $files){
 Copy-Item -LiteralPath "$PSScriptRoot\$file" -Destination "$dir\$file" -Force
 if((Get-FileHash -LiteralPath "$dir\$file").Hash -ne $hashes[$file]){throw "Copy mismatch $file"}
}
if($previous){
 foreach($legacy in 'nekodrop-huaweishare.exe','HuaweiShare-source.zip','honshare-winrt.exe','hshare_lan.dll'){
  $old=Join-Path $dir $legacy
  if(!$previous.$legacy -or !(Test-Path -LiteralPath $old -PathType Leaf)){continue}
  if(((Get-Item -LiteralPath $old).Attributes -band [IO.FileAttributes]::ReparsePoint) -or (Get-FileHash -LiteralPath $old).Hash -ne $previous.$legacy){continue}
  $backup=Join-Path $dir 'Rollback-0.1'
  [IO.Directory]::CreateDirectory($backup)|Out-Null
  if(((Get-Item -LiteralPath $backup).Attributes -band [IO.FileAttributes]::ReparsePoint) -or (Test-Path -LiteralPath "$backup\$legacy")){continue}
  Move-Item -LiteralPath $old -Destination "$backup\$legacy"
 }
}
$hashes | ConvertTo-Json | Set-Content -LiteralPath "$dir\HShare.install.json"
$shortcut=(New-Object -ComObject WScript.Shell).CreateShortcut($link)
$shortcut.TargetPath="$dir\HShare.exe"
$shortcut.WorkingDirectory=$dir
$shortcut.IconLocation="$dir\icon.ico,0"
$shortcut.Save()
New-Item -Path $key -Force|Out-Null
$version=(Get-Item -LiteralPath "$dir\HShare.exe").VersionInfo.ProductVersion
$props=@{DisplayName='HShare';DisplayVersion=$version;DisplayIcon="$dir\icon.ico";InstallLocation=$dir;UninstallString=('powershell.exe -NoProfile -File "'+$dir+'\uninstall.ps1"')}
foreach($name in $props.Keys){Set-ItemProperty -LiteralPath $key -Name $name -Value $props[$name]}
Write-Output "Installed HShare in $dir"
