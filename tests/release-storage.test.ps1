$ErrorActionPreference = 'Stop'
$projectRoot = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$tempRoot = Join-Path $projectRoot '.cache-release'
New-Item -ItemType Directory -Force -Path $tempRoot | Out-Null
$tempRoot = (Resolve-Path -LiteralPath $tempRoot).Path
if ((Get-Item -LiteralPath $tempRoot -Force).Attributes -band [IO.FileAttributes]::ReparsePoint) {
    throw 'The release test requires a local .cache-release directory'
}
$fixture = Join-Path $tempRoot "xroute-release-storage-$([guid]::NewGuid().ToString('N'))"

function Write-FixtureFile([string]$Path, [string]$Content = 'fixture') {
    $target = Join-Path $fixture $Path
    New-Item -ItemType Directory -Force -Path (Split-Path -Parent $target) | Out-Null
    [IO.File]::WriteAllText($target, $Content)
}

function Assert-FixturePath([string]$Path, [bool]$Exists) {
    if ((Test-Path -LiteralPath (Join-Path $fixture $Path)) -ne $Exists) {
        throw "Unexpected fixture path state: $Path"
    }
}

New-Item -ItemType Directory -Path $fixture | Out-Null
try {
    $cleanup = 'scripts/clean-local-build-artifacts.ps1'
    $packaging = 'scripts/package-github-release.ps1'
    foreach ($script in @($cleanup, $packaging, 'scripts/release-checksums.ps1')) {
        Write-FixtureFile $script (Get-Content -Raw -LiteralPath (Join-Path $projectRoot $script))
    }
    $generated = @(
        '.next/cache/file',
        'dist/public-source/xroute-1.7.8-source/node_modules/package/file',
        'dist/public-source/sb-gateway-1.6.96-rc.9-source/.next/cache/file'
    )
    $keep = @(
        'output/qa.log',
        '.tmp/private-test.log',
        '.playwright-cli/trace.zip',
        '.cache-release/recovery/backup.tar',
        '.lab/disks/router.qcow2',
        'dist/public-source/xroute-1.7.8-source/.tmp/notes.log'
    )
    foreach ($file in $generated + $keep) { Write-FixtureFile $file }
    & (Join-Path $fixture $cleanup) -WhatIf | Out-Null
    foreach ($file in $generated + $keep) { Assert-FixturePath $file $true }
    & (Join-Path $fixture $cleanup) | Out-Null
    foreach ($file in $generated) { Assert-FixturePath $file $false }
    foreach ($file in $keep) { Assert-FixturePath $file $true }

    Write-FixtureFile 'package.json' '{"version":"1.7.8"}'
    Write-FixtureFile 'routeros/preflight.rsc'
    Write-FixtureFile 'dist/routeros/routeros/preflight.rsc'
    Write-FixtureFile 'docs/INSTALL.md'
    Write-FixtureFile 'docs/INSTALL-RU.md'
    Write-FixtureFile 'docs/releases/1.7.8.md'
    Write-FixtureFile 'LICENSE'
    Write-FixtureFile 'dist/public-source/xroute-1.7.8-source.zip'
    $image = 'dist/routeros/xroute-1.7.8-linux-arm64.tar'
    Write-FixtureFile $image
    $imageItem = Get-Item -LiteralPath (Join-Path $fixture $image)
    $digest = (Get-FileHash -LiteralPath $imageItem.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
    Write-FixtureFile "$image.sha256" $digest
    Write-FixtureFile 'dist/routeros/xroute-1.7.8-linux-arm64.manifest.json' (
        @{version='1.7.8'; platform='linux/arm64'; sha256=$digest; bytes=$imageItem.Length} | ConvertTo-Json
    )
    Write-FixtureFile 'dist/routeros/xroute-1.7.8-install-arm64.rsc' (
        @(
            ':local releaseVersion "1.7.8"'
            ':local releaseArch "arm64"'
            (':local imageSHA256 "{0}"' -f $digest)
            ":local imageBytes $($imageItem.Length)"
        ) -join [Environment]::NewLine
    )
    Write-FixtureFile 'dist/github-release/.bundle-staging-other/keep'
    & git -C $fixture init --quiet
    if ($LASTEXITCODE -ne 0) { throw 'Could not initialize fixture repository' }
    & git -C $fixture -c user.name=Fixture -c user.email=fixture@example.invalid -c commit.gpgsign=false commit --quiet --allow-empty -m Fixture
    if ($LASTEXITCODE -ne 0) { throw 'Could not commit fixture' }

    & {
        function Compress-Archive([string]$Path, [string]$DestinationPath, [string]$CompressionLevel) {
            [IO.File]::WriteAllText($DestinationPath, 'incomplete ZIP')
            throw 'Simulated archive failure'
        }
        try {
            & (Join-Path $fixture $packaging) -SkipWorkspaceCleanup | Out-Null
        } catch {
            if ($_.Exception.Message -ne 'Simulated archive failure') { throw }
            return
        }
        throw 'Packaging unexpectedly succeeded'
    }
    foreach ($stage in Get-ChildItem -Force -LiteralPath (Join-Path $fixture 'dist/github-release') -Directory -Filter '.bundle-staging-*') {
        if ($stage.Name -ne '.bundle-staging-other') { throw 'Failed packaging leaked a staging directory' }
    }
    Assert-FixturePath 'dist/github-release/.bundle-staging-other/keep' $true
    Assert-FixturePath 'dist/github-release/xroute-1.7.8-routeros-bundle.zip' $false

    & (Join-Path $fixture $packaging) | Out-Null
    Assert-FixturePath 'dist/github-release/SHA256SUMS' $true
    Assert-FixturePath 'dist/github-release/xroute-1.7.8-routeros-bundle.zip' $true
    Assert-FixturePath 'dist/github-release/.bundle-staging-other/keep' $true
    foreach ($file in $keep) { Assert-FixturePath $file $true }
    Write-Output 'Release storage checks passed.'
} finally {
    if ((Resolve-Path -LiteralPath $fixture).Path -eq $fixture) {
        Remove-Item -LiteralPath $fixture -Recurse -Force
    }
}
