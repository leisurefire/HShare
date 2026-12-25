param([string]$OutDir, [string]$MakeNSIS)
$ErrorActionPreference='Stop'
$root=Split-Path -Parent $PSScriptRoot
$version=(Get-Content -LiteralPath "$root\desktop\frontend\package.json" -Raw | ConvertFrom-Json).version
if (!$OutDir) { $OutDir=Join-Path $root "release\HShare-$version-windows-amd64" }
if (!$MakeNSIS) {
 $MakeNSIS=(Get-Command makensis.exe -ErrorAction SilentlyContinue).Source
 if (!$MakeNSIS) { $MakeNSIS=Join-Path $env:LOCALAPPDATA 'tauri\NSIS\makensis.exe' }
}
if (!(Test-Path -LiteralPath $MakeNSIS -PathType Leaf)) {
 throw 'NSIS 3 is required. Supply its installed makensis.exe path with -MakeNSIS.'
}
[IO.Directory]::CreateDirectory($OutDir) | Out-Null
$OutDir=(Resolve-Path -LiteralPath $OutDir).Path
Push-Location "$root\native\lan"
try {
 cargo build --locked --offline --release
 if ($LASTEXITCODE){throw 'HShare LAN build failed'}
 Copy-Item -LiteralPath 'target\release\hshare_lan.dll' -Destination $OutDir
}finally{Pop-Location}
Copy-Item -LiteralPath "$root\LICENSE" -Destination "$OutDir\GPL-3.0.txt"
Copy-Item -LiteralPath "$root\docs\HuaweiShare-NOTICE.txt" -Destination $OutDir
& "$root\scripts\build.ps1" -OutDir $OutDir -BridgeOnly
Push-Location "$root\desktop\frontend"
try {
 if (!(Test-Path 'node_modules\.bin\vite.cmd')) {
   pnpm install --frozen-lockfile
   if($LASTEXITCODE){throw 'pnpm install failed'}
 }
 & .\node_modules\.bin\svelte-check.cmd --tsconfig ./tsconfig.json
 if($LASTEXITCODE){throw 'svelte-check failed'}
 & .\node_modules\.bin\vite.cmd build
 if($LASTEXITCODE){throw 'vite build failed'}
 Set-Location ..
 go build -mod=readonly -tags production -ldflags "-s -w -H windowsgui" -o "$OutDir\HShare.exe" .
 if($LASTEXITCODE){throw 'Go build failed'}
 & "$root\scripts\embed-icon.ps1" -Exe "$OutDir\HShare.exe" -Icon 'icon.ico'
 Copy-Item -LiteralPath 'icon.ico' -Destination $OutDir
 Copy-Item -LiteralPath "$root\docs\DESKTOP.md" -Destination "$OutDir\README.md"
}finally{Pop-Location}

# Package only build inputs, excluding generated output, caches and profiles.
Add-Type -AssemblyName System.IO.Compression.FileSystem
Add-Type -AssemblyName System.IO.Compression
$inputs=@('go.mod','LICENSE','README.md','README.zh-CN.md','desktop\go.mod','desktop\go.sum','desktop\icon.png','desktop\icon-source.png','desktop\folder.png','desktop\folder-source.png','desktop\transfer.png','desktop\folder.ico','desktop\icon.ico','native\lan\Cargo.toml','native\lan\Cargo.lock')
$inputs+=Get-ChildItem -LiteralPath "$root\cmd","$root\internal","$root\native\lan\src" -Recurse -File |
 Where-Object {$_.Extension -in '.go','.cs','.rs'} | ForEach-Object {$_.FullName.Substring($root.Length+1)}
$inputs+=Get-ChildItem -LiteralPath "$root\desktop","$root\desktop\frontend","$root\scripts","$root\docs" -File |
 Where-Object {$_.Extension -in '.go','.svelte','.html','.ts','.css','.js','.ps1','.nsi','.md','.txt' -or $_.Name -in 'package.json','tsconfig.json','pnpm-lock.yaml','pnpm-workspace.yaml'} |
 ForEach-Object {$_.FullName.Substring($root.Length+1)}
$stream=[IO.File]::Create("$OutDir\HShare-source.zip")
try {
 $zip=[IO.Compression.ZipArchive]::new($stream,[IO.Compression.ZipArchiveMode]::Create)
 try {
   foreach($file in $inputs) {
    [void][IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip,"$root\$file",$file.Replace('\','/'))
   }
 }finally{$zip.Dispose()}
}finally{$stream.Dispose()}

$setup=Join-Path (Split-Path -Parent $OutDir) "HShare-$version-windows-amd64-setup.exe"
& $MakeNSIS /INPUTCHARSET UTF8 "/DVERSION=$version" "/DPAYLOAD=$OutDir" "/DSETUP_FILE=$setup" "$PSScriptRoot\HShare.nsi"
if ($LASTEXITCODE) {throw 'HShare installer build failed'}
Write-Output "Installer: $setup"
