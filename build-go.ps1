<#
.SYNOPSIS
    AI-Tool Go 插件化版本跨平台零 CGO 一键静态发布脚本。
.DESCRIPTION
    默认产出 full 全量版（Windows amd64 + Linux amd64/arm64），支持裁剪极简网关版（-BuildMinimal）、
    单文件内嵌前端（-EmbedFrontend）及纯 Go Wasm 沙箱（-IncludeWasm）。所有构建强制 CGO_ENABLED=0。
.EXAMPLE
    .\build-go.ps1
    .\build-go.ps1 -EmbedFrontend -BuildMinimal -IncludeWasm
#>
param(
    [string]$Version = "",
    [switch]$BumpPatch,
    [string]$OutputDir = "dist",
    [switch]$EmbedFrontend,
    [switch]$IncludeWasm,
    [switch]$BuildMinimal,
    [switch]$SkipFrontend,
    [string]$GoBin = ""
)

$ErrorActionPreference = "Stop"
$RepoRoot = $PSScriptRoot
$GoDir = Join-Path $RepoRoot "go"
$FrontendDir = Join-Path $RepoRoot "frontend"
$EmbedTargetDir = Join-Path $GoDir "internal\web\embedded_wwwroot"
$DistRoot = if ([System.IO.Path]::IsPathRooted($OutputDir)) { $OutputDir } else { Join-Path $RepoRoot $OutputDir }

if ([string]::IsNullOrWhiteSpace($GoBin)) {
    if (Test-Path "C:\go\bin\go.exe") {
        $GoBin = "C:\go\bin\go.exe"
    } else {
        $GoBin = "go"
    }
}

$verFile = Join-Path $GoDir "internal\config\version.go"
if ([string]::IsNullOrWhiteSpace($Version)) {
    if (Test-Path $verFile) {
        $m = Select-String -Path $verFile -Pattern '(?:DefaultVersion|Version)\s*=\s*"([^"]+)"' | Select-Object -First 1
        if ($m -and $m.Matches.Count -gt 0) {
            $Version = $m.Matches[0].Groups[1].Value.Trim()
        }
    }
    if ([string]::IsNullOrWhiteSpace($Version)) {
        $Version = "2.0.0"
    }
}
if ($BumpPatch) {
    $parts = $Version.TrimStart('v') -split '\.'
    if ($parts.Length -ge 2 -and ($parts[-1] -match '^\d+$')) {
        $parts[-1] = ([int]$parts[-1] + 1).ToString()
        $Version = ($parts -join '.')
        if (Test-Path $verFile) {
            $verContent = Get-Content -Raw -Encoding UTF8 $verFile
            $updatedContent = [regex]::Replace($verContent, '((?:DefaultVersion|Version)\s*=\s*")([^"]+)(")', { param($mm) $mm.Groups[1].Value + $Version + $mm.Groups[3].Value }, 1)
            if ($updatedContent -ne $verContent) {
                [System.IO.File]::WriteAllText($verFile, $updatedContent, [System.Text.UTF8Encoding]::new($false))
                Write-Host "[version] 已自动递增版本号并同步至 version.go -> $Version" -ForegroundColor Cyan
            }
        }
    } else {
        throw "无法递增版本号 '$Version'，请使用数字点分格式（如 2.2.4）"
    }
}
$BuildTime = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
$LdFlags = "-s -w -X github.com/kaixin1995/AITool/go/internal/config.Version=$Version -X github.com/kaixin1995/AITool/go/internal/config.BuildTime=$BuildTime"

function Sync-FrontendDist {
    param([bool]$Build)
    if ($Build) {
        if (-not (Test-Path $FrontendDir)) {
            throw "未找到 frontend 目录: $FrontendDir"
        }
        Push-Location $FrontendDir
        try {
            if (-not (Test-Path (Join-Path $FrontendDir "node_modules"))) {
                Write-Host "[frontend] 安装 npm 依赖..." -ForegroundColor Cyan
                npm ci
            }
            Write-Host "[frontend] 构建前端静态产物..." -ForegroundColor Cyan
            npm run build
            if ($LASTEXITCODE -ne 0) { throw "frontend build 失败" }
        } finally {
            Pop-Location
        }
    }
    $goWwwDir = Join-Path $GoDir "wwwroot"
    if (Test-Path (Join-Path $goWwwDir "index.html")) {
        return $goWwwDir
    }
    $distDir = Join-Path $FrontendDir "dist"
    if (Test-Path (Join-Path $distDir "index.html")) {
        return $distDir
    }
    throw "未找到前端构建产物 $goWwwDir\index.html 或 $distDir\index.html"
}

function Clean-EmbedDir {
    if (Test-Path $EmbedTargetDir) {
        Get-ChildItem -Force $EmbedTargetDir | Where-Object { $_.Name -ne ".gitkeep" } | Remove-Item -Recurse -Force
    }
}

$Targets = @(
    @{ OS = "windows"; Arch = "amd64"; Ext = ".exe" },
    @{ OS = "linux"; Arch = "amd64"; Ext = "" },
    @{ OS = "linux"; Arch = "arm64"; Ext = "" }
)

New-Item -ItemType Directory -Force -Path $DistRoot | Out-Null
Clean-EmbedDir

try {
    $FrontendDist = $null
    if ($EmbedFrontend -or (Test-Path (Join-Path $FrontendDir "package.json"))) {
        if (-not $SkipFrontend) {
            $FrontendDist = Sync-FrontendDist -Build $true
        } else {
            $FrontendDist = Sync-FrontendDist -Build $false
        }
    }

    if ($EmbedFrontend) {
        if (-not $FrontendDist) {
            throw "启用了 -EmbedFrontend 但找不到有效的 frontend/dist 产物"
        }
        Copy-Item -Path (Join-Path $FrontendDist "*") -Destination $EmbedTargetDir -Recurse -Force
    }

    $Checksums = New-Object System.Collections.Generic.List[string]
    Push-Location $GoDir
    try {
        foreach ($tgt in $Targets) {
            $goos = $tgt.OS
            $goarch = $tgt.Arch
            $ext = $tgt.Ext
            $platDir = Join-Path $DistRoot "$goos-$goarch"
            New-Item -ItemType Directory -Force -Path $platDir | Out-Null

            $env:CGO_ENABLED = "0"
            $env:GOOS = $goos
            $env:GOARCH = $goarch

            $tags = @()
            if ($EmbedFrontend) { $tags += "embed_frontend" }
            if ($IncludeWasm) { $tags += "wasm_plugins" }
            $tagArg = if ($tags.Count -gt 0) { $tags -join "," } else { "" }

            $srvOut = Join-Path $platDir "aitool-server$ext"
            Write-Host "[go build] full ($tagArg) -> $goos/$goarch" -ForegroundColor Green
            if ($tagArg) {
                & $GoBin build -trimpath -tags $tagArg -ldflags $LdFlags -o $srvOut ./cmd/aitool-server
            } else {
                & $GoBin build -trimpath -ldflags $LdFlags -o $srvOut ./cmd/aitool-server
            }
            if ($LASTEXITCODE -ne 0) { throw "构建 aitool-server ($goos/$goarch) 失败" }

            $migOut = Join-Path $platDir "aitool-migrate$ext"
            & $GoBin build -trimpath -ldflags $LdFlags -o $migOut ./cmd/aitool-migrate
            if ($LASTEXITCODE -ne 0) { throw "构建 aitool-migrate ($goos/$goarch) 失败" }

            if ($BuildMinimal) {
                $minTags = @("minimal_gateway")
                if ($EmbedFrontend) { $minTags += "embed_frontend" }
                $minOut = Join-Path $platDir "aitool-server-minimal$ext"
                Write-Host "[go build] minimal ($($minTags -join ',')) -> $goos/$goarch" -ForegroundColor Yellow
                & $GoBin build -trimpath -tags ($minTags -join ",") -ldflags $LdFlags -o $minOut ./cmd/aitool-server
                if ($LASTEXITCODE -ne 0) { throw "构建 aitool-server-minimal ($goos/$goarch) 失败" }
            }

            if ($FrontendDist -and -not $EmbedFrontend) {
                $wwwOut = Join-Path $platDir "wwwroot"
                if (Test-Path $wwwOut) { Remove-Item -Recurse -Force $wwwOut }
                New-Item -ItemType Directory -Force -Path $wwwOut | Out-Null
                Copy-Item -Path (Join-Path $FrontendDist "*") -Destination $wwwOut -Recurse -Force
            }

            Copy-Item -Path (Join-Path $RepoRoot "deploy\aitool-go.service.example") -Destination (Join-Path $platDir "aitool-go.service.example") -Force
            if (Test-Path (Join-Path $GoDir "external-plugins-examples")) {
                $exOut = Join-Path $platDir "external-plugins-examples"
                if (Test-Path $exOut) { Remove-Item -Recurse -Force $exOut }
                Copy-Item -Path (Join-Path $GoDir "external-plugins-examples") -Destination $exOut -Recurse -Force
            }

            foreach ($binFile in (Get-ChildItem -File $platDir | Where-Object { $_.Name -like "aitool-*" -and $_.Name -notlike "*.example" })) {
                $h = (Get-FileHash -Algorithm SHA256 $binFile.FullName).Hash.ToLowerInvariant()
                $rel = "$goos-$goarch/$($binFile.Name)"
                $mb = [Math]::Round($binFile.Length / 1MB, 2)
                Write-Host ("  -> {0,-38} {1,6} MB  sha256:{2}" -f $rel, $mb, $h.Substring(0, 12))
                $Checksums.Add("$h  $rel")
            }
        }
    } finally {
        Remove-Item Env:GOOS -ErrorAction SilentlyContinue
        Remove-Item Env:GOARCH -ErrorAction SilentlyContinue
        Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
        Pop-Location
    }

    $Checksums | Set-Content -Encoding UTF8 (Join-Path $DistRoot "SHA256SUMS.txt")
    Write-Host "`n✓ 全平台零 CGO 静态发布构建完成 -> $DistRoot" -ForegroundColor Cyan
} finally {
    Clean-EmbedDir
}
