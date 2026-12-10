<#
.SYNOPSIS
    AI-Tool Go 插件化版本跨平台零 CGO 一键静态发布脚本。
.DESCRIPTION
    双形态统一交付（全部强制 CGO_ENABLED=0）：
    - Windows (windows/amd64, 可选 windows/arm64)：默认产出单文件原生桌面 GUI 程序 AI-Tool.exe
      （自动内嵌完整 Vue 3 前端 + -H=windowsgui 无黑框 + 系统托盘最小化常驻，亦支持 --headless 无头模式）。
    - Linux (linux/amd64, linux/arm64)：保持无头 Web 服务端 aitool-server，部署后通过浏览器 Web 访问；
      传入 -EmbedFrontend 时 Linux 二进制亦单文件内嵌前端，否则附带外置 wwwroot/ 目录。
.EXAMPLE
    .\build-go.ps1
    .\build-go.ps1 -EmbedFrontend
    .\build-go.ps1 -EmbedFrontend -BuildMinimal -IncludeWasm -IncludeWindowsArm64
#>
param(
    [string]$Version = "",
    [string]$OutputDir = "dist",
    [switch]$EmbedFrontend,
    [switch]$IncludeWasm,
    [switch]$BuildMinimal,
    [switch]$IncludeWindowsArm64,
    [switch]$BuildHeadlessWindows,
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

if ([string]::IsNullOrWhiteSpace($Version)) {
    $verFile = Join-Path $GoDir "internal\config\version.go"
    if (Test-Path $verFile) {
        $m = Select-String -Path $verFile -Pattern 'Version\s*=\s*"([^"]+)"' | Select-Object -First 1
        if ($m -and $m.Matches.Count -gt 0) {
            $Version = $m.Matches[0].Groups[1].Value.Trim()
        }
    }
    if ([string]::IsNullOrWhiteSpace($Version)) {
        $Version = "2.0.0"
    }
}
$BuildTime = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
$LdFlags = "-s -w -X github.com/kaixin1995/AITool/go/internal/config.Version=$Version -X github.com/kaixin1995/AITool/go/internal/config.BuildTime=$BuildTime"
$WinGuiLdFlags = "-H=windowsgui $LdFlags"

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
if ($IncludeWindowsArm64) {
    $Targets += @{ OS = "windows"; Arch = "arm64"; Ext = ".exe" }
}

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

    # Windows 桌面端始终内嵌完整前端；同步到 embedded_wwwroot，构建结束后在 finally 中自动清理。
    if ($FrontendDist) {
        Copy-Item -Path (Join-Path $FrontendDist "*") -Destination $EmbedTargetDir -Recurse -Force
    } elseif ($EmbedFrontend) {
        throw "启用了 -EmbedFrontend 但找不到有效的前端静态产物"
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

            if ($goos -eq "windows") {
                # 清理历史旧命名残留（避免误混用旧控制台版与新桌面版）
                foreach ($stale in @("start-windows.bat", "wwwroot", "aitool-server-minimal.exe")) {
                    $sp = Join-Path $platDir $stale
                    if (Test-Path $sp) { Remove-Item -Recurse -Force $sp }
                }
                if (-not $BuildHeadlessWindows) {
                    $staleSrv = Join-Path $platDir "aitool-server.exe"
                    if (Test-Path $staleSrv) { Remove-Item -Force $staleSrv }
                }

                $winTags = @()
                if ($FrontendDist) { $winTags += "embed_frontend" }
                if ($IncludeWasm) { $winTags += "wasm_plugins" }
                $winTagArg = if ($winTags.Count -gt 0) { $winTags -join "," } else { "" }

                $guiOut = Join-Path $platDir "AI-Tool.exe"
                Write-Host "[go build] windows desktop GUI ($winTagArg) -> $goos/$goarch (AI-Tool.exe)" -ForegroundColor Green
                if ($winTagArg) {
                    & $GoBin build -trimpath -tags $winTagArg -ldflags $WinGuiLdFlags -o $guiOut ./cmd/aitool-server
                } else {
                    & $GoBin build -trimpath -ldflags $WinGuiLdFlags -o $guiOut ./cmd/aitool-server
                }
                if ($LASTEXITCODE -ne 0) { throw "构建 AI-Tool.exe ($goos/$goarch) 失败" }

                if ($BuildMinimal) {
                    $minWinTags = @("minimal_gateway")
                    if ($FrontendDist) { $minWinTags += "embed_frontend" }
                    $minGuiOut = Join-Path $platDir "AI-Tool-minimal.exe"
                    Write-Host "[go build] windows desktop minimal ($($minWinTags -join ',')) -> $goos/$goarch" -ForegroundColor Yellow
                    & $GoBin build -trimpath -tags ($minWinTags -join ",") -ldflags $WinGuiLdFlags -o $minGuiOut ./cmd/aitool-server
                    if ($LASTEXITCODE -ne 0) { throw "构建 AI-Tool-minimal.exe ($goos/$goarch) 失败" }
                }

                if ($BuildHeadlessWindows) {
                    $hlTags = @("headless_server")
                    if ($FrontendDist) { $hlTags += "embed_frontend" }
                    if ($IncludeWasm) { $hlTags += "wasm_plugins" }
                    $hlOut = Join-Path $platDir "aitool-server.exe"
                    Write-Host "[go build] windows headless CLI ($($hlTags -join ',')) -> $goos/$goarch" -ForegroundColor DarkCyan
                    & $GoBin build -trimpath -tags ($hlTags -join ",") -ldflags $LdFlags -o $hlOut ./cmd/aitool-server
                    if ($LASTEXITCODE -ne 0) { throw "构建 aitool-server.exe ($goos/$goarch) 失败" }
                }
            } else {
                $tags = @()
                if ($EmbedFrontend) { $tags += "embed_frontend" }
                if ($IncludeWasm) { $tags += "wasm_plugins" }
                $tagArg = if ($tags.Count -gt 0) { $tags -join "," } else { "" }

                $srvOut = Join-Path $platDir "aitool-server$ext"
                Write-Host "[go build] linux web server ($tagArg) -> $goos/$goarch" -ForegroundColor Green
                if ($tagArg) {
                    & $GoBin build -trimpath -tags $tagArg -ldflags $LdFlags -o $srvOut ./cmd/aitool-server
                } else {
                    & $GoBin build -trimpath -ldflags $LdFlags -o $srvOut ./cmd/aitool-server
                }
                if ($LASTEXITCODE -ne 0) { throw "构建 aitool-server ($goos/$goarch) 失败" }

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
            }

            $migOut = Join-Path $platDir "aitool-migrate$ext"
            & $GoBin build -trimpath -ldflags $LdFlags -o $migOut ./cmd/aitool-migrate
            if ($LASTEXITCODE -ne 0) { throw "构建 aitool-migrate ($goos/$goarch) 失败" }

            if (Test-Path (Join-Path $GoDir "external-plugins-examples")) {
                $exOut = Join-Path $platDir "external-plugins-examples"
                if (Test-Path $exOut) { Remove-Item -Recurse -Force $exOut }
                Copy-Item -Path (Join-Path $GoDir "external-plugins-examples") -Destination $exOut -Recurse -Force
            }

            foreach ($binFile in (Get-ChildItem -File $platDir | Where-Object { ($_.Name -like "AI-Tool*.exe" -or $_.Name -like "aitool-*") -and $_.Name -notlike "*.example" -and $_.Name -notlike "*.bat" })) {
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
