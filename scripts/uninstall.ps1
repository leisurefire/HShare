$ErrorActionPreference='Stop'
$dir=Join-Path $env:LOCALAPPDATA 'Programs\HShare'
if($PSScriptRoot -ne $dir -or ((Get-Item -LiteralPath $dir).Attributes -band [IO.FileAttributes]::ReparsePoint)){throw 'Unexpected install path'}
if(Get-Process -Name HShare -ErrorAction SilentlyContinue){throw 'Please quit HShare from the tray first.'}
$hashes=Get-Content -LiteralPath "$dir\HShare.install.json" -Raw|ConvertFrom-Json
$files='HShare.exe','honshare-winrt.exe','icon.ico','uninstall.ps1','hshare_lan.dll','HShare-source.zip','GPL-3.0.txt','HuaweiShare-NOTICE.txt'
foreach($file in $files){
 if((Get-FileHash -LiteralPath "$dir\$file").Hash -ne $hashes.$file){throw "Modified file: $file"}
}
$link=Join-Path ([Environment]::GetFolderPath('Programs')) 'HShare.lnk'
if((Test-Path -LiteralPath $link) -and ((New-Object -ComObject WScript.Shell).CreateShortcut($link).TargetPath -eq "$dir\HShare.exe")){Remove-Item -LiteralPath $link}
Remove-Item -LiteralPath 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\HShare'
foreach($file in $files){Remove-Item -LiteralPath "$dir\$file"}
Remove-Item -LiteralPath "$dir\HShare.install.json"
if(!(Get-ChildItem -LiteralPath $dir -Force)){Remove-Item -LiteralPath $dir}
