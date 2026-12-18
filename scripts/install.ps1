#Requires -Version 5.1
<#
.SYNOPSIS
  One-time Native Messaging registration for Velox Download Manager (Windows).

.DESCRIPTION
  Registers (or uninstalls / reports status of) the Chrome / Brave native
  messaging host com.velox.dlm by invoking dist\dlm-windows-amd64.exe.

.PARAMETER Uninstall
  Remove the native messaging host registration.

.PARAMETER Status
  Print current registration status.

.PARAMETER ExtensionId
  Allow-list a custom extension ID or comma-separated IDs (forwarded as --extension-id).

.PARAMETER Binary
  Path to the dlm binary to register (forwarded as --binary).

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -ExtensionId jjdlcohoegcambfgdihjfgjkhlfejokk

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -Status

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -Uninstall
#>
[CmdletBinding()]
param(
    [switch]$Uninstall,
    [switch]$Status,
    [string]$ExtensionId,
    [string]$Binary
)

$ErrorActionPreference = "Stop"

if ($Uninstall -and $Status) {
    Write-Error "Cannot specify both -Uninstall and -Status."
    exit 1
}

$NormalizedExtensionId = $null
if ($PSBoundParameters.ContainsKey("ExtensionId")) {
    $validIds = @()
    foreach ($part in ($ExtensionId -split ",")) {
        $trimmed = $part.Trim()
        if ([string]::IsNullOrEmpty($trimmed)) {
            continue
        }
        if ($trimmed -cnotmatch '^[a-p]{32}$') {
            Write-Error "Invalid extension ID '$trimmed'. Expected a 32-character lowercase Chrome extension ID using characters a-p (or a comma-separated list of IDs)."
            exit 1
        }
        $validIds += $trimmed
    }
    if ($validIds.Count -eq 0) {
        Write-Error "Invalid -ExtensionId: expected at least one 32-character lowercase Chrome extension ID using characters a-p."
        exit 1
    }
    $NormalizedExtensionId = $validIds -join ","
}

$RootDir = Split-Path -Parent $PSScriptRoot
$DefaultBinary = Join-Path $RootDir "dist\dlm-windows-amd64.exe"

if ([string]::IsNullOrWhiteSpace($Binary)) {
    $BinaryPath = $DefaultBinary
    $BinaryExplicit = $false
} else {
    $BinaryPath = $Binary
    $BinaryExplicit = $true
}

if (-not (Test-Path -LiteralPath $BinaryPath -PathType Leaf)) {
    Write-Error @"
Binary not found: $BinaryPath

Download dlm-windows-amd64.exe from the release page and place it in dist:
  https://github.com/Geek-Cheth/Velox-Download-Manager/releases/latest

Or build from PowerShell (requires Go 1.22+):
  Push-Location "$RootDir\daemon"
  go build -trimpath -ldflags="-s -w" -o "..\dist\dlm-windows-amd64.exe" .\cmd\dlm
  Pop-Location

Then re-run:
  powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1
"@
    exit 1
}

$BinaryPath = (Resolve-Path -LiteralPath $BinaryPath).ProviderPath
$mode = "--install"
if ($Uninstall) {
    $mode = "--uninstall"
} elseif ($Status) {
    $mode = "--status"
}

$argsList = @($mode)
if ($null -ne $NormalizedExtensionId) {
    $argsList += @("--extension-id", $NormalizedExtensionId)
}
if ($BinaryExplicit) {
    $argsList += @("--binary", $BinaryPath)
}

Write-Host "Running: $BinaryPath $($argsList -join ' ')"
& $BinaryPath @argsList
if ($LASTEXITCODE -ne 0) {
    exit $LASTEXITCODE
}

if ($mode -eq "--install") {
    Write-Host @"

Native Messaging host registered (com.velox.dlm).

Next steps:
  1. Open chrome://extensions (Chrome) or brave://extensions (Brave).
  2. Enable Developer mode, then Load unpacked → select the extension\ folder
     (or reload the already-loaded Velox extension).
  3. Pin Velox Download Manager to your toolbar.

The daemon now starts automatically when Chrome/Brave launches or when you
click the Velox extension icon / open the popup or sidepanel.
"@
} elseif ($mode -eq "--uninstall") {
    Write-Host ""
    Write-Host "Native Messaging host unregistered. Reload or remove the extension if desired."
}
