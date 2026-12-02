param(
    [string]$OutFile = "magic-brain-arm64",
    [string]$PiTarget = ""
)

$ErrorActionPreference = "Stop"

Write-Host "==> Running Go tests..."
go test -v ./...

Write-Host "==> Cross-compiling for Raspberry Pi (linux/arm64)..."
$env:GOOS = "linux"
$env:GOARCH = "arm64"
$env:CGO_ENABLED = "0"
go build -ldflags="-s -w" -o $OutFile .
Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED -ErrorAction SilentlyContinue

Write-Host "==> Built $OutFile successfully!"

if ($PiTarget -ne "") {
    Write-Host "==> Copying $OutFile to $PiTarget..."
    scp $OutFile "${PiTarget}:/opt/magic-coloring-machine/magic-brain"
}
