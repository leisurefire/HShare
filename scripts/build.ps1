param(
    [string]$OutDir = "",
    [switch]$BridgeOnly
)

$ErrorActionPreference = "Stop"
$RepoRoot = Split-Path -Parent $PSScriptRoot
if ([string]::IsNullOrEmpty($OutDir)) {
    $OutDir = $RepoRoot
}

$Csc = "C:\Windows\Microsoft.NET\Framework64\v4.0.30319\csc.exe"
if (-not (Test-Path $Csc)) {
    throw "csc.exe not found at $Csc"
}

$WinMD = "C:\Windows\System32\WinMetadata"
$Net4  = "C:\Windows\Microsoft.NET\Framework64\v4.0.30319"
$BridgeSrc = Join-Path $RepoRoot "cmd\winrtbridge\Program.cs"
$BridgeExe = Join-Path $OutDir "honshare-winrt.exe"

Write-Host "[1/2] Building honshare-winrt.exe..."
& $Csc /nologo /optimize+ /target:exe /platform:x64 `
    /out:$BridgeExe `
    /r:"$Net4\System.Runtime.dll" `
    /r:"$Net4\System.Runtime.InteropServices.WindowsRuntime.dll" `
    /r:"$Net4\System.Web.Extensions.dll" `
    /r:"$WinMD\Windows.Foundation.winmd" `
    /r:"$WinMD\Windows.UI.winmd" `
    /r:"$WinMD\Windows.Devices.winmd" `
    /r:"$WinMD\Windows.Networking.winmd" `
    /r:"$WinMD\Windows.Storage.winmd" `
    /r:"$WinMD\Windows.Security.winmd" `
    $BridgeSrc
if ($LASTEXITCODE -ne 0) {
    throw "csc.exe failed with exit code $LASTEXITCODE"
}
Write-Host "  -> $BridgeExe"

if ($BridgeOnly) {return}
Write-Host "[2/2] Building honshare.exe..."
Push-Location $RepoRoot
try {
    $HonExe = Join-Path $OutDir "honshare.exe"
    & go build -o $HonExe ./cmd/honshare
    if ($LASTEXITCODE -ne 0) {
        throw "go build failed with exit code $LASTEXITCODE"
    }
    Write-Host "  -> $HonExe"
} finally {
    Pop-Location
}
