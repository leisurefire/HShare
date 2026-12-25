param(
    [string]$OutDir,
    [string]$MakeNSIS,
    [switch]$IncludeCLI,
    [switch]$Test
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$version = (Get-Content -LiteralPath "$root\desktop\frontend\package.json" -Raw | ConvertFrom-Json).version
if ($version -notmatch '^[0-9]+\.[0-9]+\.[0-9]+$') { throw "Invalid installer version $version" }
if (!$OutDir) { $OutDir = Join-Path $root "release\HShare-$version-windows-amd64" }
if (!$MakeNSIS) {
    $MakeNSIS = (Get-Command makensis.exe -ErrorAction SilentlyContinue).Source
    if (!$MakeNSIS) { $MakeNSIS = Join-Path $env:LOCALAPPDATA 'tauri\NSIS\makensis.exe' }
}
if (!(Test-Path -LiteralPath $MakeNSIS -PathType Leaf)) {
    throw 'NSIS 3 is required. Supply its installed makensis.exe path with -MakeNSIS.'
}
[IO.Directory]::CreateDirectory($OutDir) | Out-Null
$OutDir = (Resolve-Path -LiteralPath $OutDir).Path
$release = Split-Path -Parent $OutDir

Push-Location $root
try {
    $manifest = 'native/Cargo.toml'
    $metadata = cargo metadata --manifest-path $manifest --locked --offline --no-deps --format-version 1
    if ($LASTEXITCODE) { throw 'Cannot read the Rust workspace' }
    $workspace = $metadata | ConvertFrom-Json
    $app = $workspace.packages | Where-Object name -eq 'hshare'
    if ($app.version -ne $version) { throw "Rust version $($app.version) does not match frontend $version" }

    # Tauri embeds the production bundle at compile time, including for tests.
    Push-Location 'desktop\frontend'
    try {
        if (!(Test-Path -LiteralPath 'node_modules\.bin\vite.cmd')) {
            pnpm install --frozen-lockfile
            if ($LASTEXITCODE) { throw 'pnpm install failed' }
        }
        & .\node_modules\.bin\svelte-check.cmd --tsconfig ./tsconfig.json
        if ($LASTEXITCODE) { throw 'svelte-check failed' }
        & .\node_modules\.bin\vite.cmd build
        if ($LASTEXITCODE) { throw 'vite build failed' }
    } finally { Pop-Location }

    if ($Test) {
        cargo test --manifest-path $manifest --workspace --locked --offline --release
        if ($LASTEXITCODE) { throw 'Rust tests failed' }
    }
    $bins = @('--bin', 'HShare')
    if ($IncludeCLI) { $bins += @('--bin', 'honshare') }
    cargo build --manifest-path $manifest --package hshare --locked --offline --release @bins
    if ($LASTEXITCODE) { throw 'HShare build failed' }
    $built = Join-Path $workspace.target_directory 'release'
    Copy-Item -LiteralPath "$built\HShare.exe", 'desktop\icon.ico', 'docs\HuaweiShare-NOTICE.txt' -Destination $OutDir
    Copy-Item -LiteralPath 'LICENSE' -Destination "$OutDir\GPL-3.0.txt"
    Copy-Item -LiteralPath 'docs\DESKTOP.md' -Destination "$OutDir\README.md"

    # Gather only build inputs. This must also work from an extracted source
    # archive, without Git, target/, app/gen/, dist/, or local profiles.
    $inputs = @('LICENSE', 'README.md', 'README.zh-CN.md', '.cargo\config.toml',
        'native\Cargo.toml', 'native\Cargo.lock', 'native\app\tauri.conf.json')
    foreach ($package in $workspace.packages) {
        $crate = Split-Path -Parent $package.manifest_path
        $inputs += $package.manifest_path.Substring($root.Length + 1)
        if (Test-Path -LiteralPath "$crate\build.rs") {
            $inputs += "$crate\build.rs".Substring($root.Length + 1)
        }
        foreach ($tree in 'src', 'tests', 'capabilities') {
            if (!(Test-Path -LiteralPath "$crate\$tree" -PathType Container)) { continue }
            $inputs += Get-ChildItem -LiteralPath "$crate\$tree" -Recurse -File |
                Where-Object { $_.Extension -in '.rs', '.html', '.css', '.js', '.json' } |
                ForEach-Object { $_.FullName.Substring($root.Length + 1) }
        }
    }
    $inputs += Get-ChildItem -LiteralPath 'desktop', 'desktop\frontend', 'scripts', 'docs' -File |
        Where-Object {
            $_.Extension -in '.ico', '.png', '.svelte', '.html', '.ts', '.css', '.js', '.ps1', '.nsi', '.md', '.txt' -or
            $_.Name -in 'package.json', 'tsconfig.json', 'pnpm-lock.yaml', 'pnpm-workspace.yaml'
        } | ForEach-Object { $_.FullName.Substring($root.Length + 1) }
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    Add-Type -AssemblyName System.IO.Compression
    $stream = [IO.File]::Create("$OutDir\HShare-source.zip")
    try {
        $zip = [IO.Compression.ZipArchive]::new($stream, [IO.Compression.ZipArchiveMode]::Create)
        try {
            foreach ($file in ($inputs | Sort-Object -Unique)) {
                [void][IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip, "$root\$file", $file.Replace('\','/'))
            }
        } finally { $zip.Dispose() }
    } finally { $stream.Dispose() }

    if ($IncludeCLI) {
        $cli = Join-Path $release "honshare-$version-windows-amd64"
        [IO.Directory]::CreateDirectory($cli) | Out-Null
        Copy-Item -LiteralPath "$built\honshare.exe", "$OutDir\GPL-3.0.txt", "$OutDir\HShare-source.zip",
            'docs\HuaweiShare-NOTICE.txt', 'README.md', 'README.zh-CN.md' -Destination $cli
        Write-Output "CLI: $cli"
    }
    $setup = Join-Path $release "HShare-$version-windows-amd64-setup.exe"
    & $MakeNSIS /INPUTCHARSET UTF8 "/DVERSION=$version" "/DPAYLOAD=$OutDir" "/DSETUP_FILE=$setup" "$PSScriptRoot\HShare.nsi"
    if ($LASTEXITCODE) { throw 'HShare installer build failed' }
    Write-Output "Installer: $setup"
} finally { Pop-Location }
