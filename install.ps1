# Sets up gitsync: builds the exe (if Go is installed), creates config.json, adds `git ai`.
$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot
$exe  = Join-Path $root 'gitsync.exe'

if (Get-Command go -ErrorAction SilentlyContinue) {
    Write-Host 'Building gitsync.exe ...'
    Push-Location $root
    try { go build -o gitsync.exe . } finally { Pop-Location }
} elseif (-not (Test-Path $exe)) {
    throw 'gitsync.exe not found and Go is not installed (https://go.dev/dl/).'
}

if (-not (Test-Path (Join-Path $root 'config.json'))) {
    & $exe --init
}

$aliasPath = $exe -replace '\\', '/'
git config --global alias.ai "!'$aliasPath'"
Write-Host "Added alias: git ai -> $aliasPath" -ForegroundColor Green

if (-not $env:OPENROUTER_API_KEY) {
    Write-Host "Next: put your OpenRouter key (https://openrouter.ai/keys) in $root\config.json -> api_key" -ForegroundColor Yellow
}
