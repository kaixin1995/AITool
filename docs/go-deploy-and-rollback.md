# AI-Tool Go 生产部署、迁移与 10 秒回滚切换手册

## 1. 四档 Build Tag 与交付形态矩阵

| 构建模式 | 编译命令 / 参数 | 适用场景 | 裁剪差异 |
|---|---|---|---|
| **标准全功能 (`full`)** | `CGO_ENABLED=0 go build -ldflags="-s -w" ./cmd/aitool-server` | 与原 .NET 100% 端到端对齐的完整生产版 | 全量 35+ 内建插件 + Tier 2/3A 扩展 |
| **极简网关 (`minimal_gateway`)** | `go build -tags minimal_gateway -ldflags="-s -w" ./cmd/aitool-server` | 低内存/高密容器、只需要 `/v1` + `/mcp` + 核心配置路由 | 裁掉 OAuth 12 厂商、号池、站点额度、监控图表及开发者 5 插件 |
| **纯 Go Wasm 沙箱 (`wasm_plugins`)** | `go build -tags wasm_plugins -ldflags="-s -w" ./cmd/aitool-server` | 需要进程内零 CGO 沙箱运行外部 `.wasm` 路由评分/过滤器 | 引入 `wazero` 运行时；不加此 tag 时默认 **0 字节** |
| **单文件前端直出 (`embed_frontend`)** | `.\build-go.ps1 -EmbedFrontend` | 拷贝单个二进制文件到空白服务器即刻提供完整 Web UI | 通过 `go:embed` 将构建好的前端（`go/wwwroot`）打入二进制 |

---

## 2. 一键跨平台发布构建

```powershell
# Windows 上一次性构建 windows-amd64 / linux-amd64 / linux-arm64 零 CGO 静态包
.\build-go.ps1

# 如需附带 minimal_gateway、单文件前端及 wazero Wasm 运行时：
.\build-go.ps1 -EmbedFrontend -IncludeWasm -BuildMinimal
```

产物输出在 `dist/`，包含各平台可执行文件、`aitool-go.service.example`、`external-plugins-examples/` 与 `SHA256SUMS.txt`。

### 2.1 版本号与编译时间管理

- 默认版本号定义于 [go/internal/config/version.go](../go/internal/config/version.go)（当前为纯语义版本号如 `2.0.8`，**不附加 `-<gitSHA>` 后缀**）。
- 后续升版只需修改 `version.go` 中的 `Version`（或在调用 `.\build-go.ps1 -Version 2.0.9` 时传入），构建脚本会自动通过 `-ldflags` 注入 `Version` 与真实 UTC ISO-8601 `BuildTime`，供 `/api/auth/status` 返回并展示在管理后台左下角。
- 未注入 `BuildTime`（如直接 `go run`）时自动回退为可执行文件修改时间或当前 UTC 时间，避免页面显示 `Build dev`。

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
   - 若原库含 `.NET DataProtection` 加密字段（代理用户名密码、站点头/OAuth 凭据等），用静态迁移工具重封装到 Go Vault（`.aitool-master.key`）：
     ```bash
     /opt/aitool-go/aitool-migrate import-secrets \
       --db /opt/aitool-go/aitool.db \
       --keys-dir /opt/aitool/.aitool-secrets \
       --auth /opt/aitool/.aitool-auth.json
     ```
3. **启动 Go 版服务与健康检查**：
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

---

## 6. 公网部署：单端口内置原生 HTTPS / 域名绑定与证书自动热重载（无需 Nginx）

- 服务监听端口在启动时通过 `--listen` 固定（如 `:5029` 或 `:443`）；**HTTP 与 HTTPS 为同固定端口二选一模式，不允许并存**（配置文件为数据库同目录下的 `server-tls.json`，权限 `0600`）。
- 本地开发或内网部署默认保持 **仅 HTTP** 模式；公网部署可在管理后台 **系统设置 → 域名与 HTTPS 证书** 切换：
  - **访问协议模式（二选一）**：`仅 HTTP`（默认）或 `仅 HTTPS`（同端口无缝切换为纯 TLS 1.2/1.3 + HTTP/2，停用原 HTTP 入口并自动下发 HSTS；保存后后台自动引导并跳转至新入口地址）。
  - **绑定域名与严格域名校验**：填写允许访问的域名（逗号分隔，支持 `*.example.com`，首个非通配域名作为主入口域名）并勾选「仅允许绑定域名访问」后，直接扫公网 IP 或伪造 Host 的探测请求会直接返回 `421 Misdirected Request`（本机 `127.0.0.1 /health` 豁免）。
  - **Linux 非 root 绑定 443 端口**：若启动参数设为 `--listen :443` 且非 `root` 运行，只需为二进制赋权一次即可：
    ```bash
    sudo setcap 'cap_net_bind_service=+ep' /opt/aitool-go/aitool-server
    ```
  - **误配恢复**：若误填未解析的域名或开启严格域名导致无法访问管理台，删除数据库同目录下的 `server-tls.json` 后重启服务即可立即恢复 HTTP。
  - **证书零停机热重载（三重机制）**：
    1. **自动轮询**：后台每 60 秒自动读取 `certFile` / `keyFile` 内容并计算 SHA-256（跟随 symlink，天然兼容 `certbot` / `acme.sh`），检测到证书更新后通过无锁 `tls.Config.GetCertificate` 原子切换，不中断存量连接；若续期瞬间文件半写入或损坏，自动保留内存旧证书不中断服务。
    2. **信号秒级重载**：可在续期脚本的 `--deploy-hook` / `--reloadcmd` 中执行 `pkill -HUP aitool-server`（Linux/Unix）即时触发热重载。
    3. **手动按钮 / API**：点击系统设置中的「立即重载证书」或调用 `POST /api/admin/system/tls/reload-cert`。
