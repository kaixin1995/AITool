# AI-Tool Go 生产部署、迁移与 10 秒回滚切换手册

## 1. 四档 Build Tag 与交付形态矩阵

| 构建模式 | 编译命令 / 参数 | 适用场景 | 裁剪差异 |
|---|---|---|---|
| **标准全功能 (`full`)** | `CGO_ENABLED=0 go build -ldflags="-s -w" ./cmd/aitool-server` | 与原 .NET 100% 端到端对齐的完整生产版 | 全量 35+ 内建插件 + Tier 2/3A 扩展 |
| **极简网关 (`minimal_gateway`)** | `go build -tags minimal_gateway -ldflags="-s -w" ./cmd/aitool-server` | 低内存/高密容器、只需要 `/v1` + `/mcp` + 核心配置路由 | 裁掉 OAuth 12 厂商、号池、站点额度、监控图表及开发者 5 插件 |
| **纯 Go Wasm 沙箱 (`wasm_plugins`)** | `go build -tags wasm_plugins -ldflags="-s -w" ./cmd/aitool-server` | 需要进程内零 CGO 沙箱运行外部 `.wasm` 路由评分/过滤器 | 引入 `wazero` 运行时；不加此 tag 时默认 **0 字节** |
| **无头服务 (`headless_server`)** | `go build -tags headless_server -ldflags="-s -w" ./cmd/aitool-server` | Windows 纯命令行/服务部署场景（排除桌面 GUI 依赖） | Linux/Docker 默认即为无头 Web 服务，无需此 tag |
| **单文件前端直出 (`embed_frontend`)** | `.\build-go.ps1 -EmbedFrontend` | 拷贝单个二进制文件到空白机器即刻提供完整 UI（Windows 桌面版 `AI-Tool.exe` 默认自动启用） | 通过 `go:embed` 将构建好的前端（`go/wwwroot`）打入二进制 |

---

## 2. 一键跨平台发布构建

支持在 **Windows（PowerShell）** 与 **Linux / macOS（Bash）** 任意宿主机上零 CGO 交叉编译出三端全量产物（`windows/amd64`、`linux/amd64`、`linux/arm64`，可选 `windows/arm64`），且内置标准库 `time/tzdata`（无需宿主机/容器额外时区文件即可正常按 `TZ` 运行）：

```powershell
# Windows 上一键构建（PowerShell）
.\build-go.ps1                                           # Windows 自动产出单文件桌面版 AI-Tool.exe；Linux 外置 wwwroot
.\build-go.ps1 -EmbedFrontend                            # 推荐：Linux 亦启用单文件内嵌前端
.\build-go.ps1 -EmbedFrontend -IncludeWasm -BuildMinimal -IncludeWindowsArm64
```

```bash
# Linux / macOS / CI 上一键构建（Bash）
./build-go.sh --embed-frontend
./build-go.sh --embed-frontend --minimal --wasm --include-windows-arm64
```

产物输出在 `dist/`：
- `windows-amd64/`：`AI-Tool.exe`（单文件原生桌面 GUI 程序，无黑框、自动内嵌完整界面、关闭最小化到系统托盘）、`aitool-migrate.exe`（若传 `-BuildHeadlessWindows` 额外产出命令行版 `aitool-server.exe`）
- `linux-amd64/`、`linux-arm64/`：`aitool-server`（无头 Web 服务端）、`aitool-migrate`、`aitool-go.service.example`
- 根目录汇总校验清单 `SHA256SUMS.txt`。

### 2.1 统一数据目录与配置收敛（`--data-dir` / `AI_TOOL_DATA_DIR`）

所有运行时可变文件均已收敛到统一数据目录（含 `aitool.db`、`.aitool-auth.json`、`.aitool-master.key`、`client-header-profiles.json`、`gateway-enhancements.json`、`model-pricing.json`、`model-vendor-catalog.json`、`logs/`、`plugins/`、`sql-migrations/`）：
1. 显式传入 `--data-dir <目录>` 或环境变量 `AI_TOOL_DATA_DIR` 时，全部落在指定目录（不存在会自动创建）。
2. 未指定 `--data-dir` 但显式指定 `--db <路径>`（或 `AI_TOOL_DB_PATH`）时，自动以数据库所在目录作为统一数据目录（兼容既有 systemd 部署）。
3. 无参数直接启动（例如双击 `aitool-server.exe` 或 Windows 服务从 `System32` 拉起）时：当前工作目录已有 `aitool.db`/`appsettings.json` 则沿用当前目录，否则自动锚定可执行文件所在目录（`go run` 临时构建目录会自动排除并回退当前目录）。

### 2.2 版本号与编译时间管理

- 默认版本号定义于 [go/internal/config/version.go](../go/internal/config/version.go)（当前为纯语义版本号如 `2.0.3`，**不附加 `-<gitSHA>` 后缀**）。
- 后续升版只需修改 `version.go` 中的 `Version`（或在调用 `.\build-go.ps1 -Version 2.0.4` / `./build-go.sh --version 2.0.4` 时传入），构建脚本会自动通过 `-ldflags` 注入 `Version` 与真实 UTC ISO-8601 `BuildTime`，供 `/api/auth/status` 返回并展示在管理后台左下角。
- 未注入 `BuildTime`（如直接 `go run`）时自动回退为可执行文件修改时间或当前 UTC 时间，避免页面显示 `Build dev`。

---

## 2.5 三端部署指南（Windows 原生桌面 `.exe` / Docker Web / Linux Web）

### A. Windows 单文件桌面程序 `AI-Tool.exe`
1. 执行 `.\build-go.ps1`（或 `.\build-go.ps1 -EmbedFrontend`）后，直接将 `dist\windows-amd64\AI-Tool.exe` 放到任意固定目录（如 `D:\AITool\AI-Tool.exe`），无需附带 `wwwroot` 或额外 `.dll`。
2. **双击直接操作**：
   - 无命令行黑框，直接弹出原生 Windows 操作窗口（基于系统 Edge WebView2 渲染完整 AI-Tool 管理界面），同时进程内自动启动本地代理网关（默认监听 `15029` 端口，数据自动保存在 `AI-Tool.exe` 同级目录）；
   - 点击窗口右上角 `×` 按钮时**自动隐藏并最小化到右下角系统托盘**，本地网关继续在后台稳定转发请求；
   - 单击或双击系统托盘图标可瞬间恢复并置顶窗口；重复双击 `AI-Tool.exe` 也会自动唤出已运行实例，不会发生端口冲突；
   - 右键系统托盘图标提供菜单：**打开 AI-Tool 主界面**、**在浏览器中打开**、**打开数据目录**、**退出 AI-Tool**（退出时优雅排空在飞请求并刷盘关闭 SQLite）；
   - 极简版系统若未安装 Edge WebView2 Runtime，程序会自动调用系统默认浏览器打开本地界面并保留托盘驻留运行。
3. **无头命令行 / 注册 Windows 服务（NSSM / WinSW）**：
   - 传入 `--headless --data-dir "D:\AITool\data"`（或设置环境变量 `AI_TOOL_HEADLESS=1`）即可无窗口无托盘以纯 Web 服务模式运行，彻底避免服务工作目录落到 `C:\Windows\System32`；亦可构建时传 `-BuildHeadlessWindows` 单独产出控制台版 `aitool-server.exe`。

### B. Docker / Docker Compose 多架构部署（`linux/amd64` & `linux/arm64`）
仓库根目录已提供多阶段 [Dockerfile](../Dockerfile)、[docker-compose.yml](../docker-compose.yml) 与 [.dockerignore](../.dockerignore)，镜像内置 `embed_frontend` 单静态二进制、`ca-certificates`（访问外部 HTTPS 上游必需）、`tzdata`（配合内置 `time/tzdata`）与自适应端口 `HEALTHCHECK`。

```bash
# 1. 一键构建并后台启动（数据全部持久化在宿主机 ./data）
docker compose up -d --build

# 2. 查看运行日志与健康状态
docker compose logs -f aitool

# 3. 如需手动构建多架构镜像（同时支持 amd64 + arm64）
docker buildx build --platform linux/amd64,linux/arm64 -t aitool:latest .

# 4. 如需构建极简网关版镜像
docker build --build-arg BUILD_FLAVOR=minimal -t aitool:minimal .
```

- **单卷持久化（`/data`）**：`./data:/data` 挂载目录统一保存 `aitool.db*`、`.aitool-auth.json`、`.aitool-master.key`、`client-header-profiles.json`、`gateway-enhancements.json`、`model-pricing.json`、`model-vendor-catalog.json`、`logs/`、`plugins/`、`sql-migrations/`，容器重建零数据丢失。
- **常用环境变量覆盖**（无需编写 `appsettings.json`）：`TZ`（默认 `Asia/Shanghai`）、`Server__Port`、`Server__Bind`、`Logging__Level`、`Logging__Dir`、`Jwt__SigningKey`、`GOMEMLIMIT`、`NativeMemory__GCMemoryLimitBytes`、`NativeMemory__GOGC`、`NativeMemory__FreeOSMemoryIdleSeconds`。
- **容器内执行 `.NET` 凭据迁移**：镜像内置 `/app/aitool-migrate`，将原 `.NET` 数据冷备拷入 `./data` 后运行一次即可：
  ```bash
  docker compose run --rm --entrypoint /app/aitool-migrate aitool import-secrets \
    --db /data/aitool.db \
    --keys-dir /data/.aitool-secrets \
    --auth /data/.aitool-auth.json \
    --master-key /data/.aitool-master.key
  ```

### C. Linux 原生部署（systemd）
将 `dist/linux-amd64/`（或 `linux-arm64/`）上传至 `/opt/aitool-go/`，按下方第 3 节复制 [deploy/aitool-go.service.example](../deploy/aitool-go.service.example) 并启用即可。

---

## 3. 从 .NET 版本零丢数据冷迁移流程

1. **停止原 .NET 服务并冷备**（务必同时备份 `.db`、`.aitool-secrets/`、`.aitool-auth.json`、`appsettings.json`）：
   ```bash
   sudo systemctl stop aitool-web
   mkdir -p /opt/aitool-backup-$(date +%F)
   cp -a /opt/aitool/{aitool.db*,appsettings.json,.aitool-auth.json,.aitool-secrets} /opt/aitool-backup-$(date +%F)/
   ```
2. **拷贝运行文件并迁移凭据信封**：
   - 将原 `aitool.db`（WAL 下连带 `-wal/-shm` 或先停库）与 `.aitool-auth.json`、`client-header-profiles.json`、`model-vendor-catalog.json`、`model-pricing.json`、`gateway-enhancements.json` 复制到 `/opt/aitool-go/`。
   - 若原库含 `.NET DataProtection` 加密字段（代理用户名密码、站点头/OAuth 凭据等），用静态迁移工具重封装到 Go Vault（`.aitool-master.key`，可通过 `--out-key` 或别名 `--master-key` 自定义主密钥路径）：
     ```bash
     /opt/aitool-go/aitool-migrate import-secrets \
       --db /opt/aitool-go/aitool.db \
       --keys-dir /opt/aitool/.aitool-secrets \
       --auth /opt/aitool/.aitool-auth.json \
       --master-key /opt/aitool-go/.aitool-master.key
     ```
3. **启动 Go 版服务与健康检查**（`aitool-server` 已同时监听 `SIGINT` 与 `SIGTERM`，收到停机信号后按 15 秒超时排空在飞请求并停止后台插件，匹配 systemd `TimeoutStopSec=20`）：
   ```bash
   sudo cp deploy/aitool-go.service.example /etc/systemd/system/aitool-go.service
   sudo systemctl daemon-reload
   sudo systemctl enable --now aitool-go
   curl -fsS http://127.0.0.1:15029/health
   ```

### 3.1 启动期幂等存量兼容回填（`go/plugins/storage/sqlite/sqlite.go`）

升级启动 `InitializeDatabase` 时自动执行以下幂等兼容逻辑，无需手工执行 SQL：
1. **大小写无关 GUID 兼容**：全库主键/外键查询统一采用 `COLLATE NOCASE` / `LOWER(...)`，无缝兼容原 `.NET` 库大写 GUID 与 Go 新建小写 GUID。
2. **历史纯规则路由入口补齐**：对 `ProxyRouteRules` 中存在但 `ProxyRouteEntries` 缺失的历史入口（如 `1M`）自动补建入口记录并归一化 `TargetKind='Site'`。
3. **OAuth 默认请求头预设回填**：对存量 `ClientEmulation` 为空或 `None` 的 OAuth 托管站点与模型映射自动补齐各自默认模板（Codex → `CodexCli`、Google/Antigravity → `Antigravity` 并归一历史 `AntigravityDesktop`、Kimi → `Kimi`、Claude → `ClaudeCodeDesktop`、WorkBuddy CN → `WorkBuddy`、WorkBuddy Global → `WorkBuddyGlobal`、ZCode → `ZCode`）；用户手动选定的其他预设原样保留。
4. **脏时间戳清洗**：自动清理各 OAuth 账号表中不可解析的空串 `LastQuotaCheckedAt`。

---

## 4. 10 秒紧急回滚至 .NET 手册

> 由于 Go 版启动保留原表名与字段契约且不破坏 `.NET` 备份目录 `/opt/aitool-backup-*`，出现任何兼容异常均可 **10 秒内切回**：

1. **立即停掉 Go 版并释放端口（约 2 秒）**：
   ```bash
   sudo systemctl stop aitool-go && sudo systemctl disable aitool-go
   ```
2. **恢复备份数据（仅当需要完全回退 Go 运行期间新增数据时；约 3 秒）**：
   ```bash
   # 如无需保留切换期间新写入的请求日志，直接还原切换前冷备或切回原运行目录即可
   cp -a /opt/aitool-backup-<日期>/aitool.db* /opt/aitool/
   ```
3. **拉起原 .NET 服务并复检（约 5 秒）**：
   ```bash
   sudo systemctl start aitool-web
   curl -fsS http://127.0.0.1:15029/health
   ```

---

## 5. 线上内存排查与 `pprof` 诊断

- 平时 `pprof` **默认关闭**（零端口暴露）。需要采样时临时加启动参数或环境变量仅绑定本机回环：
  ```bash
  AI_TOOL_PPROF_ADDR=127.0.0.1:6060 /opt/aitool-go/aitool-server --db /opt/aitool-go/aitool.db
  go tool pprof -http=:0 http://127.0.0.1:6060/debug/pprof/heap
  go tool pprof -http=:0 http://127.0.0.1:6060/debug/pprof/goroutine
  ```
- 若发现长连接闲置后 RSS 未迅速归还 OS，检查 `appsettings.json` 中 `NativeMemory.FreeOSMemoryIdleSeconds`（默认 `120` 秒）及环境变量 `GOMEMLIMIT`（推荐容器/VPS 设 `96MiB`）。
