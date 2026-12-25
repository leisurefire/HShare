param([string]$OutDir)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
if (!$OutDir) { $OutDir = $root }
[IO.Directory]::CreateDirectory($OutDir) | Out-Null
$OutDir = (Resolve-Path -LiteralPath $OutDir).Path

Push-Location $root
try {
    cargo build --manifest-path native/Cargo.toml --locked --offline --release --package hshare --bin honshare
    if ($LASTEXITCODE) { throw 'HShare CLI build failed' }
    Copy-Item -LiteralPath 'native\lan\target\release\honshare.exe' -Destination $OutDir
    Write-Output "CLI: $OutDir\honshare.exe"
} finally {
    Pop-Location
}
