[CmdletBinding(SupportsShouldProcess = $true)]
param(
    [string]$PublicSourceDirectory = "dist/public-source",
    [switch]$IncludeDependencies
)

$ErrorActionPreference = "Stop"
Set-StrictMode -Version Latest

$projectRoot = [System.IO.Path]::GetFullPath((Resolve-Path -LiteralPath (Join-Path $PSScriptRoot "..")).Path).TrimEnd([System.IO.Path]::DirectorySeparatorChar)

function Resolve-ProjectPath([string]$Path) {
    if ([System.IO.Path]::IsPathRooted($Path)) {
        return [System.IO.Path]::GetFullPath($Path)
    }
    return [System.IO.Path]::GetFullPath((Join-Path $projectRoot $Path))
}

function Assert-ProjectChildPath([string]$Path) {
    $resolved = [System.IO.Path]::GetFullPath($Path).TrimEnd([System.IO.Path]::DirectorySeparatorChar)
    if (-not $resolved.StartsWith($projectRoot + [System.IO.Path]::DirectorySeparatorChar, [System.StringComparison]::OrdinalIgnoreCase)) {
        throw "Refusing to clean a path outside the project workspace: $resolved"
    }
    $ancestor = $resolved
    while ($ancestor -ne $projectRoot) {
        if ((Test-Path -LiteralPath $ancestor) -and
            ((Get-Item -Force -LiteralPath $ancestor).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
            throw "Refusing to traverse a link during cleanup: $ancestor"
        }
        $ancestor = Split-Path -LiteralPath $ancestor
    }
    return $resolved
}

function Get-DirectoryBytes([string]$Path) {
    $measurement = Get-ChildItem -LiteralPath $Path -Recurse -Force -File -ErrorAction SilentlyContinue |
        Measure-Object -Property Length -Sum
    if ($null -eq $measurement) { return [int64]0 }
    if ($null -eq $measurement.Sum) { return [int64]0 }
    return [int64]$measurement.Sum
}

$targets = [System.Collections.Generic.List[string]]::new()
foreach ($relativePath in @(
    ".next",
    ".npm-cache",
    "coverage",
    "out",
    ".vinext"
)) {
    $targets.Add((Resolve-ProjectPath $relativePath))
}

$publicSourceRoot = Assert-ProjectChildPath (Resolve-ProjectPath $PublicSourceDirectory)
if (Test-Path -LiteralPath $publicSourceRoot -PathType Container) {
    $snapshots = Get-ChildItem -LiteralPath $publicSourceRoot -Directory |
        Where-Object Name -Match '^(xroute|sb-gateway)-\d+\.\d+\.\d+(-rc\.[1-9]\d*)?-source$'
    foreach ($repository in $snapshots) {
        foreach ($generatedName in @("node_modules", ".next", "out", ".vinext", ".npm-cache")) {
            $targets.Add((Join-Path $repository.FullName $generatedName))
        }
    }
}

if ($IncludeDependencies) {
    $targets.Add((Resolve-ProjectPath "node_modules"))
}

$removedBytes = [int64]0
$removedCount = 0
foreach ($candidate in $targets | Sort-Object -Unique) {
    $target = Assert-ProjectChildPath $candidate
    if (-not (Test-Path -LiteralPath $target)) { continue }
    if (-not (Test-Path -LiteralPath $target -PathType Container)) {
        throw "Expected a generated directory at: $target"
    }
    if (Get-ChildItem -LiteralPath $target -Recurse -Force -Attributes ReparsePoint | Select-Object -First 1) {
        throw "Refusing to clean a directory containing links: $target"
    }

    $bytes = Get-DirectoryBytes $target
    if ($PSCmdlet.ShouldProcess($target, "Remove reproducible build artifacts")) {
        Remove-Item -LiteralPath $target -Recurse -Force
        $removedBytes += $bytes
        $removedCount++
        Write-Output "CLEANED=$target"
    }
}

Write-Output "CLEANED_PATHS=$removedCount"
Write-Output "CLEANED_BYTES=$removedBytes"
