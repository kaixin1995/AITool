# AI-Tool 项目全局开发与架构说明文档（新窗口速览指南）

> **⚠️ 2026-12 Go v2.0+ 主工程演进说明**：本文档原为 `.NET 8`（`v1.0.1.64`）时期编写的架构索引，原 `.NET` 源码已归档至 `_reference/dotnet/`。当前活跃主工程已切换至 **`go/`（Go 插件化微内核 v2.0+）**，部署与主工程结构请优先阅读 [README.md](../README.md)、[docs/go-deploy-and-rollback.md](go-deploy-and-rollback.md) 与 [docs/go-rewrite-plan.md](go-rewrite-plan.md)。以下业务口径相对下文历史描述已有演进：
> 1. **前端构建产物目录**：`frontend/vite.config.ts` 输出至 `go/wwwroot`（不再输出到 `src/AITool.Web/wwwroot`），且支持 `-tags embed_frontend` 单文件内嵌。
> 2. **网关增强范围**：独立 `/gateway-enhancements` 路由与 Codex/Claude 本机文件读写配置已下线；共享搜索/识图与共享 MCP 托管于 `/developer/invocations`（`#search-tools`、`#shared-mcp`）。
> 3. **认证初始化与排障头策略**：首次未设密实例 `/setup` 直接引导初始化管理密码（免 `BootstrapToken`，并已解除命中历史泄露哈希时的 400/409 死锁）；后台 Trace 与 Dumps 保留排障完整头，Dump 目录权限收紧为 `0700`、文件 `0600`。
> 4. **Antigravity 防风控与反代域名**：Antigravity 协议桥采用 CLI 防风控指纹（`maxOutputTokens=262144`、采样参数剥离、官方 `systemInstruction` + `<USER_REQUEST>` 包装、顶层固定键序 `project→requestId→model→userAgent→requestType→request`），并支持 `ManagedSource=Google` 托管站点的自定义反代域名。
>
> **文档定位（历史参考）**：下文完整保留了业务域模型、路由/熔断/号池/OAuth 与前端视图等核心概念索引，阅读具体文件实现时请映射到 `go/internal/` 与 `go/plugins/` 对应包。

---

## 目录

1. [项目定位、运行形态与核心能力](#1-项目定位运行形态与核心能力)
2. [解决方案与目录拓扑（含避坑清单）](#2-解决方案与目录拓扑含避坑清单)
3. [核心运行入口与托管服务全景（Program.cs）](#3-核心运行入口与托管服务全景programcs)
4. [数据层与缓存体系（SqlSugar + SQLite + 内存优化）](#4-数据层与缓存体系sqlsugar--sqlite--内存优化)
5. [代理网关核心请求全链路（/v1/* 与 /mcp/aitool）](#5-代理网关核心请求全链路v1-与-mcpaitool)
6. [协议转换引擎（AITool.Protocol）](#6-协议转换引擎aitoolprotocol)
7. [OAuth 账号体系、隐藏站点、巡检与号池](#7-oauth-账号体系隐藏站点巡检与号池)
8. [安全隔离：账号出口网络、会话隔离与引用归属守卫](#8-安全隔离账号出口网络会话隔离与引用归属守卫)
9. [前端 SPA 工程全览（frontend/）](#9-前端-spa-工程全览frontend)
10. [管理端 28 个控制器与运行时配置文件索引](#10-管理端-28-个控制器与运行时配置文件索引)
11. [构建、测试、发布脚本与高频修改地图](#11-构建测试发布脚本与高频修改地图)

---

## 1. 项目定位、运行形态与核心能力

**AI-Tool** 是一个面向个人与团队的 **多上游 AI 模型聚合代理网关 + 管理后台**：
- **对外代理面**（AccessKey 鉴权）：暴露 OpenAI（`/v1/chat/completions`、`/v1/completions`、`/v1/embeddings`、`/v1/models`）、OpenAI Responses（HTTP + WebSocket + `/v1/responses/compact`）、Anthropic Messages（`/v1/messages`、`/v1/messages/count_tokens`），以及内置工具端点（`/v1/tools/search`、`/v1/tools/describe-image`）与无状态 HTTP MCP 端点（`/mcp/aitool`）。
- **上游接入面**：
  1. **普通 API 站点（`Sites` + `SiteKeys`）**：支持 OpenAI / Anthropic / Responses / Gemini 协议、多 Key 轮询与优先级、站点预设模板、自定义或内置余额查询（智谱 GLM / DeepSeek / 自定义表达式中转面板）。
  2. **OAuth 托管账号体系**：把免密/订阅账号封装为**隐藏站点**（`Site.ManagedSource` 非空），复用同一套路由、映射、并发、熔断与日志管道。涵盖 **4 套专用栈**（Codex、Google/Antigravity、Kimi、xAI/Grok）与 **1 套通用设备码/轮询厂商栈**（8 个 `IDeviceOAuthVendor` 类覆盖 12 个 `VendorKey`）。
- **部署与进程形态**：
  - **单宿主同源部署（主打形态）**：`AITool.Web`（.NET 8 ASP.NET Core）既承载后台 API 与代理网关，又通过 `wwwroot/` 直接托管编译后的 Vue 3 SPA，无 CORS 烦恼，内置单文件 `aitool.db`（SQLite WAL）。
  - **跨平台桌面壳（辅助形态）**：`AITool.Desktop`（Avalonia 11.3.7 + CommunityToolkit.Mvvm）独立客户端，通过 `ApiService` 调用 `AITool.Web` 的 `/api/*`，不承载核心网关逻辑。
- **低内存目标（针对 2C4G 小内存 VPS 优化）**：
  - `AITool.Web.csproj` 设置 `<ServerGarbageCollection>false</ServerGarbageCollection>`（使用 Workstation GC 降低 RSS），搭配 `runtimeconfig.template.json`、`GlibcArenaLimiter`（Linux glibc arena 限制）、`SQLite Pooling=False`（短连接释放页缓存与 WAL 检查点），以及每 5 分钟执行 LOH 压缩与空闲内存裁剪的 `MemoryMaintenanceService`。

---

## 2. 解决方案与目录拓扑（含避坑清单）

主解决方案文件为根目录的 **`AiTool.slnx`**（共 **9 个工程**；注意文件名是 `.slnx` 而非旧版 `.sln`）：

```text
AI-Tool/
├── AiTool.slnx                          # 解决方案入口（9 个工程）
├── build.ps1 / publish.ps1              # 前端+后端一键构建 / 发布脚本（默认发布至 D:\Tool\AiTool）
├── sql-migrations/                      # 开发者工具执行的一次性 SQL 迁移脚本（6 个）
├── docs/                                # 架构与子系统文档（阅读前注意先核对源码）
├── reference-projects/                  # [gitignored] 本地参考仓（CLIProxyAPI / magpie / magpie-plugins）
│
├── src/
│   ├── AITool.Domain/                   # 领域实体（28 个文件，含 30 张 SqlSugar 表定义）与模拟常量
│   ├── AITool.Application/              # 纯接口契约、选项、工具（ProxyProtocolResolver、SSE 缓冲、循环检测、计价）
│   ├── AITool.Protocol/                 # 零第三方依赖协议互转引擎（10 个 ProxyProtocolBridge.*.cs）
│   ├── AITool.Infrastructure/           # SqlSugar 持久化、HTTP 转发、站点/OAuth 客户端与解析器、调度器
│   ├── AITool.Web/                      # Web 宿主（Program.cs）、28 个 Admin 控制器、Proxy 控制器、60+ 核心服务、wwwroot/
│   └── AITool.Desktop/                  # Avalonia 11 桌面客户端壳
│
├── frontend/                            # Vue 3 + Vite + Naive UI + TypeScript 管理后台（构建输出至 src/AITool.Web/wwwroot）
│
├── tools/
│   └── ProtocolSyncCheck/               # CLI 协议同步比对工具（对比 CLIProxyAPI / cc-switch 路由与字段覆盖）
│
└── tests/
    ├── AITool.ApplicationTests/         # 单元与服务层测试（xUnit + 独立临时 SQLite 库）
    └── AITool.IntegrationTests/         # WebApplicationFactory<Program> 端到端集成测试
```

### ⚠️ 新窗口目录避坑清单
1. **历史架构遗留空壳（不要修改，不要引用）**：以下目录是早期 `split-core-admin-architecture` 实验残留，仅含 `bin/obj`，不在 `AiTool.slnx` 中：
   - `src/AITool.Core/`、`src/AITool.Admin/`、`tests/AITool.Core.IntegrationTests/`、`tests/AITool.Admin.IntegrationTests/`、根目录 `.tmp-db/`。
2. **项目依赖方向（严禁倒置）**：
   - `AITool.Domain`（只依赖 `SqlSugarCore` `5.1.4.215`）
   - `AITool.Application` → `AITool.Domain`（无其他第三方依赖）
   - `AITool.Protocol` → `AITool.Domain`（仅 `System.Text.Json`，无其他 NuGet）
   - `AITool.Infrastructure` → `AITool.Application`、`AITool.Protocol`（依赖 `SqlSugarCore`、`Newtonsoft.Json`、`Microsoft.Extensions.*`）
   - `AITool.Web` → `Application`、`Infrastructure`、`Protocol`（加 `JwtBearer`、`NLog`、`Swashbuckle`）
   - **重要**：大量核心编排服务（`ProxyRequestMetadataCache`、`AccountQuotaInspectionService`、`AccountPoolSyncService`、`ForwardCredentialResolver`、`UpstreamReferenceGuard` 等）位于 `src/AITool.Web/Services/` 而非 `Application`，改代码前先确认类落在哪一层。
3. **`frontend/` 构建产物规则**：`.gitignore` 忽略 `src/AITool.Web/wwwroot/assets/` 与 `wwwroot/index.html`，修改前端后若需让 `AITool.Web` 直接加载新 UI，需在 `frontend/` 下跑 `npm run build`（或直接运行 `build.ps1`）。

---

## 3. 核心运行入口与托管服务全景（Program.cs）

`src/AITool.Web/Program.cs` 负责全局启动顺序与管线装配（注意：**项目已移除 Hangfire，全部后台任务为原生 `BackgroundService`**）：

### 3.1 启动关键顺序
1. 读取 `NativeMemory` 配置 → 在构造 Builder/Kestrel 之前调用 `GlibcArenaLimiter.TryApply`（限制 Linux `MALLOC_ARENA_MAX=2`）。
2. 加载 `AppVersionInfo`（来自 `.csproj` 的 `<Version>` 与 `BuildTimestamp` metadata，供 `/api/auth/status` 返回给前端左下角校验版本）。
3. 绑定配置：`Server:Port`（默认 `15029`，生产发布实例见目标机 `appsettings.json`）+ `ServerBindSettings`，Kestrel `MaxConcurrentConnections=500`、`KeepAliveTimeout=130s`、`MaxRequestBodySize=100MB`。
4. 注册 DataProtection（`SetApplicationName("AITool.NetworkSecurity.v1")` + `NetworkKeyRingConfiguration`，将钥匙圈跟随真实 SQLite 数据库同目录存放）。
5. 注册 SqlSugar（默认连接串 `Data Source=<BaseDir>/aitool.db;Pooling=False`）并在启动时执行：
   - `AppDbContext.InitializeDatabase()`（建表/补列/索引/清理历史明文 Key 与脏时间戳）
   - `ProxyProfileSecretService.MigrateLegacyCredentialsAsync()`（迁移老 proxy URL 内嵌账号密码至加密存储）
   - `SessionIsolationKeyStore.EnsureInitializedAsync()`（初始化或自愈 HMAC 会话隔离密钥）
6. **14 个托管后台服务（HostedService）**（`Testing` 环境大多自动跳过后台循环以免污染测试断言）：

| 类别 | 服务名 | 核心职责 |
|---|---|---|
| 用量日志 | `ProxyUsageLogBatchWriter` | 有界 `Channel(4096)` 异步批量刷盘（最多 100 条 / 800ms）；`Testing` 环境直写；同时更新 `SiteUsageTracker` |
| 内存维护 | `MemoryMaintenanceService` | 每 5 分钟触发 LOH 压缩式 GC；当 `ProxyTrafficGauge` 在飞数为 0 且静默 ≥2 分钟时裁剪进程工作集/Linux `malloc_trim` |
| Token 续期 | `CodexTokenRefreshService` | 每 5 分钟扫描，到期前 1 天主动刷新 Codex OAuth token 并回写隐藏站点 `ApiKey` |
| Token 续期 | `GoogleTokenRefreshService` | Antigravity OAuth token 预防性刷新 |
| Token 续期 | `KimiTokenRefreshService` | Kimi OAuth token 预防性刷新 |
| Token 续期 | `XaiTokenRefreshService` | xAI / Grok 凭据刷新 |
| Token 续期 | `DeviceOAuthTokenRefreshService` | 通用设备码 OAuth（MiniMax/WorkBuddy/Qoder/Trae/Claude/Kiro/Copilot/ZCode）token 周期刷新 |
| 冷却恢复 | `CodexCooldownRecoveryService` | 恢复 `QuotaCoolingUntil` 已到期的 Codex 被动冷却账号 |
| 号池对账 | `AccountPoolReconciliationService` | 监听账号/映射状态并与生成式号池规则对账同步 |
| 额度巡检 | `AccountQuotaInspectionService` | 每 10 秒调度；按 `IAccountQuotaProvider` 统一巡检启用账号，并按 40–60 分钟持久化日程复查被自动禁用账号 |
| 定时检测 | `DetectionTaskSchedulerService` | 执行用户配置的 Cron 模型可用性巡检任务 |
| 异步任务 | `AdminBackgroundTaskQueue` | 管理端耗时操作串行后台执行队列（单任务异常不阻塞后续任务） |
| 异步分析 | `AnalyticsBackgroundQueryExecutor` | 大数据量统计查询后台有界执行器（防阻塞请求线程池与内存峰值） |
| 日志清理 | `LogRetentionPruneService` | 按 `UsageLogRetentionDays` 自动清理过期 `ProxyUsageLogs` |

### 3.2 中间件管线顺序（严格顺序）
```text
UseExceptionHandler
 → UseResponseCompression
 → UseStaticFiles (/assets/* 强缓存 1 年; 其他 no-cache)
 → UseWebSockets
 → UseAuthentication (纯 JWT Bearer)
 → UseAuthorization
 → [可选] Swagger (Testing 与 Swagger:Enabled=false 时关闭)
 → 内联 /api 认证守卫（仅放行 GET /api/auth/status 与 POST /api/auth/{login,setup,refresh,logout}，其余 /api/* 未认证返回 401）
 → UseMiddleware<GatewayEnhancementMiddleware>()（仅拦截 /v1 与 /mcp：ProxyTrafficGauge 计数、预算准入/结算、SSE 安全保活）
 → MapGet("/health")
 → MapControllers()（代理控制器独立校验 AccessKey）
 → MapFallbackToFile("index.html", no-cache)
```

---

## 4. 数据层与缓存体系（SqlSugar + SQLite + 内存优化）

核心类：`src/AITool.Infrastructure/Persistence/AppDbContext.cs`（`SqlSugarScope` 单例 + `AppDbContext` Scoped）。

### 4.1 初始化配置与 PRAGMA
- SQLite 参数：`journal_mode=WAL`、`synchronous=NORMAL`、`cache_size=-65536`（64MB）、`busy_timeout=5000`。
- 默认连接串携带 **`Pooling=False`**：短连接用完即释放，避免连接池长期持有页面缓存导致 RSS 膨胀及 WAL 检查点阻塞。

### 4.2 30 张数据库表（`AppDbContext.InitializeDatabase`）

| 域 | 表 / 实体类名（文件路径） | 用途简述 |
|---|---|---|
| **站点** | `Sites` (`Domain/Sites/Site.cs`) | 上游站点配置；`ManagedSource` 区分自建（`null`）与 OAuth 托管隐藏站（`"Codex"` / `"Google"` / `"Kimi"` / `"xai"` / `"device_oauth"`） |
| | `SiteKeys` (`Domain/Sites/SiteKey.cs`) | 单站点多 API Key（权重优先级、启停、独立出口与余额缓存列 `LastQuota*`） |
| **OAuth 账号** | `CodexAccounts` (`Domain/Codex/CodexAccount.cs`) | OpenAI Codex OAuth 账号（LinkedSiteId、PlanType、五小时/周额度缓存、冷却字段） |
| | `CodexQuotaPeriods` (`Domain/Codex/CodexQuotaPeriod.cs`) | Codex 额度周期历史曲线快照 |
| | `GoogleAccounts` (`Domain/Google/GoogleAccount.cs`) | Google Antigravity / Gemini 账号（AccountKind、ProjectId、Tier、Models/Windows JSON） |
| | `KimiAccounts` (`Domain/Kimi/KimiAccount.cs`) | Kimi CLI 账号 |
| | `XaiAccounts` (`Domain/Xai/XaiAccount.cs`) | xAI / Grok 账号 |
| | `DeviceOAuthAccounts` (`Domain/OAuth/DeviceOAuthAccount.cs`) | 通用多厂商 OAuth 账号（`VendorKey` 区分具体厂商，`ExtraJson` 存设备指纹/企业额度等） |
| **模型与映射** | `ModelLibraryItems` (`Domain/Models/ModelLibraryItem.cs`) | 对外标准模型库（`OverrideReasoningEffort`、`CompatibilityProfileId`、`ClientEmulation`、`ExtraHeadersJson`） |
| | `SiteModelMappings` (`Domain/SiteCatalog/SiteModelMapping.cs`) | 模型 ↔ 站点映射（`RemoteModelName`、独立并发上限、`IsEnabled`） |
| | `ModelHealthMonitors` (`Domain/Models/ModelHealthMonitor.cs`) | 模型健康页重点监控的模型列表 |
| **检测** | `DetectionTasks` / `DetectionTaskExecutions` (`Domain/Detection/*.cs`) | Cron 自动巡检任务与每次执行记录 |
| **路由与号池** | `ProxyRouteEntries` (`Domain/Proxy/ProxyRouteEntry.cs`) | 路由主入口（含 `IsDisabled`、`ManagedByPoolId`） |
| | `ProxyRouteRules` (`Domain/Proxy/ProxyRouteRule.cs`) | 候选规则：支持直接站点（`TargetKind="Site"`）或引用另一路由入口（`TargetKind="RouteEntry"`）、三级优先级（`ModelPriority`/`InstancePriority`/`Priority`）、每日时间窗（`AvailabilityMode`/`TimeRangesJson`） |
| | `AccountPools` / `AccountPoolMembers` (`Domain/Proxy/AccountPool.cs`) | 同厂商 OAuth 账号池，按 `ExposedModelsJson` 与 `AutoIncludeMembers` 自动生成托管 `ProxyRouteEntry` 与 `ProxyRouteRule` |
| | `CompatibilityProfiles` (`Domain/Proxy/CompatibilityProfile.cs`) | 字段级改写规则集（`strip`/`rename`/`default`/`keep_reasoning`，`scope=all/passthrough/bridge`） |
| | `UpstreamReferenceOwners` (`Domain/Proxy/UpstreamReferenceOwner.cs`) | Responses 有状态引用（response/conversation/item）归属账本，24 小时 TTL |
| **访问与计费** | `ProxyAccessKeys` (`Domain/Proxy/ProxyAccessKey.cs`) | 代理接入密钥（SHA256 哈希、允许访问的路由入口白名单） |
| | `ProxyUsageLogs` (`Domain/Proxy/ProxyUsageLog.cs`) | 代理尝试级日志（`RequestId` 串联同一次请求多次回退，`AttemptIndex`、`IsFinalResult`、`Source`、`SessionDigest`、Token 四元组等） |
| | `GatewayRequestMetrics` (`Domain/Proxy/GatewayRequestMetric.cs`) | 网关预算独立结算账本（`Tokens`、`CostUsd`、`Outcome`） |
| **运维与安全** | `SystemRuntimeSettings` (`Domain/Operations/SystemRuntimeSettings.cs`) | 全局运行参数单行配置（超时、重试、熔断、并发策略、开关、AI 默认模型） |
| | `QuotaRecheckSchedules` (`Domain/Operations/QuotaRecheckSchedule.cs`) | 自动禁用 OAuth 账号 40–60 分钟随机恢复复查持久日程 |
| | `AccountNetworkPolicies` (`Domain/Operations/AccountNetworkPolicy.cs`) | OAuth 账号出口网络策略（`Legacy` / `Direct` / `ProxyProfile`） |
| | `ProxyProfiles` (`Domain/Sites/ProxyProfile.cs`) | 出站网络代理方案（凭据通过 Data Protection 加密保存） |
| | `SessionIsolationKeys` / `SessionIsolationKeyMetadata` (`Domain/Operations/SessionIsolationKey.cs`) | 衍生隔离会话的主密钥（支持 v1 DataProtection 与 v2 随库保存 Raw 模式） |
| | `SqlMigrationExecutions` (`Domain/Operations/SqlMigrationExecution.cs`) | SQL 迁移脚本幂等执行记录 |
| | `RefreshTokenRecords` (`Domain/Auth/RefreshTokenRecord.cs`) | 管理端 JWT RefreshToken（支持单次轮换与吊销） |

### 4.3 🚨 必须牢记的两个 SqlSugar / SQLite 深坑
1. **`DateTimeOffset` 时区 AOP 修正（`AppDbContext.cs` L207–238）**：SqlSugar 写入 SQLite 会剥离 offset 并在读回时强行按本机时区还原。因此 `AppDbContext` 的 AOP 同时钩住了 **`DataExecuting`（Insert/Update）** 和 **`OnExecutingChangeSql`（Where 参数）**，将所有 `DateTimeOffset` 自动转为 `ToLocalTime()`。若自己构造绕过 `AppDbContext` 的原生 `SqlSugarClient` 或编写原始 SQL 参数，**务必注意时区偏移一致性**；写集成测试断言时刻请比对 `.UtcDateTime` 或使用 `DateTimeOffset` 相等性。
2. **`SerialExecuteAsync` 与独立短连接原则**：
   - `AppDbContext.SerialExecuteAsync` 持有进程级 `SemaphoreSlim(1, 1)`，**仅限低频后台服务使用，严禁在 Web 管理端 Controller 内调用**（否则会阻塞高并发接口）。
   - 多写者高竞争场景（如 `DeviceOAuthAccountProvisioner`、`SiteCascadeDeleter`、`AccountPoolSyncService`）需通过 `_dbContext.Client.CopyNew()` 获取独立短连接，执行 `PRAGMA busy_timeout=5000;` 后再开事务；并且**严格禁止在持锁等待门（如 `RouteGraphMutationGate` / `DeviceOAuthRefreshGate`）时倒序持有数据库写事务**（锁序反转会死锁！）。

### 4.4 热路径 300s 元数据缓存（`ProxyRequestMetadataCache`）
`src/AITool.Web/Services/ProxyRequestMetadataCache.cs` 将热路径高频读取全部缓存在进程内 **`MemoryCache`**，**`CacheDuration = 300s`**（5 分钟）：
- 包含：`ProxyAccessKey`（SHA256 哈希映射）、`SystemRuntimeSettings`、已展开多 Key 后的路由目标快照 `CachedProxyRouteTarget`、模型配置与兼容规则集、路由熔断键 `CircuitKey = SHA256(SiteId + SiteKeyId + SiteModelName)`（前 16 字节转 Guid）。
- **开发红线**：任何后台或管理端写操作修改了站点、Key、模型、映射、路由规则、兼容规则集、系统设置、访问密钥或号池后，**必须调用 `_metadataCache` 对应的 `Invalidate*` 方法**，否则代理热路径最长会有 5 分钟脏缓存！

---

## 5. 代理网关核心请求全链路（/v1/* 与 /mcp/aitool）

主要承载类：`OpenAiProxyController`（拆分为 `.cs`、`.Helpers.cs`、`.Streaming.cs`、`.Responses.cs`、`.GeminiStreaming.cs` 5 个文件）与 `AnthropicProxyController`。

### 5.1 完整处理阶段（以 `ProcessOpenAiLikeRequestAsync` 为核心）
1. **外围网关增强层（`GatewayEnhancementMiddleware`）**：
   - 维护全局在飞请求数 `ProxyTrafficGauge`。
   - 对配置了预算的 AccessKey，加同 Key 进程锁 `GatewayBudgetGate.EnterAsync` 校预算，并套用 `GatewayResponseStream` 在请求结束/断线后结算 `GatewayRequestMetrics`；若流式保活 `KeepAliveEnabled` 开启，在完整 SSE 事件边界注入 `: keepalive` 注释。
2. **解析与入口追踪**：
   - 提取 `model`、`stream`、`ResolveReasoningEffort`（兼容 `reasoning_effort` / `effort` / `reasoning.effort` / `output_config.effort` / `thinking.budget_tokens`）。
   - `ValidateAccessKeyAsync` 校验 AccessKey；`ResolveRequestSource` 通过 `X-AITool-Source` 头或 `User-Agent` 识别来源（`claude-code`/`codex`/`open-code`/`zcode`/`deepseek-harness`/`proxy`）。
   - 若开启调试模式，创建 `DeveloperInvocationTraceStore` 追踪记录（**无论后续成功、失败、引用拒绝还是客户端取消，创建方都必须负责将其收口为 `success`/`fail`/`canceled`，绝不能留 `pending`**）。
3. **路由展开与过滤**：
   - `ProxyRequestMetadataCache.GetRouteTargetsForModelAsync` 展开候选（支持嵌套 `TargetKind="RouteEntry"` 递归展开并防环 + 站点多 Key 展开 + `AvailabilityMode`/`TimeRangesJson` 时间窗过滤）。
   - 按 `AccessKey.AllowedRouteNames` 过滤无权限路由（空交集返回 403 `route_forbidden` / `no_available_route`）。
   - 若请求为 Responses 且包含 `previous_response_id`/`conversation`/`item_reference`，**必须在任何字段剥离之前**先由 `UpstreamReferenceGuard.ResolveRequestAsync` 提取并硬过滤至相同 `owner + origin/protocol namespace`（找不到合规候选直接拒绝，**禁止跨账号静默重放或探测**）。
   - 根据配置叠加 `RouteCandidatePolicyService` 策略：
     - `SessionAffinityEnabled`：5 分钟内粘在同一成功账号/站点 Key 上以保护上游 Prompt Cache。
     - `RouteQuotaOrderingEnabled`：按 `LastQuota*` 缓存优先使用最快重置的额度窗口。
4. **候选故障转移循环**：
   - **熔断检查**：`RouteCircuitStateStore.IsBlocked(circuitKey)`（熔断维度为 `站点+Key+上游模型`，重排规则不丢失熔断态）。
   - **协议判断**：`ProxyProtocolResolver` 决定实际目标协议：顺序为 **`Gemini`（显式 `ProtocolType == "Gemini"`） → `Responses`（`SupportsResponses` 或 `ProtocolType == "Responses"`） → `OpenAI`（`SupportsOpenAi`） → `Anthropic`（`SupportsAnthropic`） → 全否回退 `"Responses"`**。
   - **模型级并发限流**：`ModelConcurrencyLimiter` 按 `{SiteKeyId|SiteId}:{SiteModelName}` 执行 `SkipOnFull`（立即跳过）或 `WaitForSlot`（排队等待至超时）。
   - **请求体转换**：`ProxyProtocolBridge.PrepareRequestBody`（转换协议 + 思考强度覆盖 + Codex 规范化 + 兼容规则集）与 `WorkBuddyChatAdapter.Rewrite`（当预设包含内部标记 `X-AITool-Rewrite-Channel: workbuddy` 时改写被 Tencent CodeBuddy 错误码 `11128` 拦截的系统提示词行，并将 `max_completion_tokens`/`developer` 归一且补齐首条 system 消息）。
   - **客户端特征伪装与会话隔离**：`ClientEmulationEngine.ResolveHeaders` 合并预设特征头（如 OpenCode / ClaudeCode / CodexCli / Antigravity / WorkBuddy / Custom）与站点/模型 `ExtraHeaders`，求值 `${guid}`、`${nanoid:N}`、`${timestamp}` 等占位符；再经 `AccountSessionIsolationService` + `SessionIsolationDeriver` 派生隔离后的会话字段（`prompt_cache_key`、`X-Claude-Code-Session-Id`、`X-Codex-Turn-Metadata`、`Antigravity sessionId` 等），避免多用户撞车或串上下文。
   - **出口网络绑定与出站转发（`ProxyForwardService`）**：
     - 入口处先经 `ForwardCredentialResolver` 重验隐藏站点所有权快照（并持 OAuth 刷新门），再经 `ForwardNetworkPolicyResolver` + `AccountNetworkClientFactory` 解析账号三态网络策略（`Legacy`/`Direct`/`ProxyProfile`）。
     - 若命中 **401** 且挂载了 `RefreshTargetApiKeyAsync` 回调，触发 OAuth single-flight 刷新并立即使用新凭据重发一次。
     - 若启用 `StreamHeadBufferEnabled`（`SseHeadBuffer`）或扩展首包缓冲，先暂存开头热身块直到收到真正内容块才下发给客户端，上游 200 后秒断流可无感回退下一候选。
     - **循环检测（`ReplyLoopDetector`）**：监测流式推理/正文窗口中的低熵重复死循环并及时中止。
     - **引用提交边界**：在任何响应 ID 暴露给客户端（HTTP JSON、SSE chunk 或 WS turn）之前，调用 `UpstreamReferenceGuard.CommitOutputAsync` 持久化归属。
   - **故障归因、熔断与分层冷却**：
     - 若 `TieredRouteCooldownEnabled` 开启：配额耗尽（402 / 配额类 429）休息至重置时刻（无数据 30 分钟，封顶 8 天）；纯限流 429 按 `Retry-After` 休息（封顶 1 小时）；其他失败走 `RouteCircuitStateStore` 失败计数熔断。
     - **取消契约**：客户端主动断开/取消时（`OperationCanceledException`）**不得触发下一候选回退**，且仍必须向 `ProxyUsageLogBatchWriter` 写入该次尝试日志；若上游流已完成事件后再断开，记为 `success`（`StreamForwardOutcome.UpstreamCompleted`）。
     - **严格客户端错误回退**：`StrictClientErrorFallbackEnabled` 开启时，400/413/422 仅当响应体命中可恢复关键词词表（配额/权限/模型不存在等）才回退，避免纯请求参数错误把所有候选都刷一遍。

---

## 6. 协议转换引擎（AITool.Protocol）

`src/AITool.Protocol/` 是一个完全独立、仅依赖 `AITool.Domain` 的类库，核心是 **`static partial class ProxyProtocolBridge`**，拆分为 **10 个源码文件**：

| 文件 | 核心职责 |
|---|---|
| `ProxyProtocolBridge.Core.cs` | 统一入口 `PrepareRequestBody` / `AdaptResponseBodyForClient`、兼容规则集执行器、Codex 规范化，含 `AnthropicOpenAiStreamState` |
| `ProxyProtocolBridge.RequestConvert.cs` | OpenAI ↔ Anthropic 请求体转换 |
| `ProxyProtocolBridge.ResponseConvert.cs` | OpenAI ↔ Anthropic 非流式响应、聚合流式响应及 legacy `/v1/completions` 互转 |
| `ProxyProtocolBridge.StreamToAnthropic.cs` | OpenAI 流式分片 → Anthropic SSE 事件实时状态机 |
| `ProxyProtocolBridge.Responses.cs` | OpenAI Chat ↔ Responses 请求/响应/双向实时流状态机（`ResponsesToChatStreamState` / `ChatToResponsesStreamState`） |
| `ProxyProtocolBridge.BridgeAnthropicResponses.cs` | **Anthropic ↔ Responses 直转**（不经 Chat 中转，保留 `aitool-anthropic-thinking-v1:` thinking 签名、服务端 `web_search`、`document ↔ input_file` 与 4 桶 usage） |
| `ProxyProtocolBridge.Gemini.cs` | Gemini / Antigravity 请求封装（`project`、tools、generationConfig/thinkingConfig、Schema 清洗） |
| `ProxyProtocolBridge.GeminiResponse.cs` | Gemini 响应与 SSE 流式解析转换为 OpenAI/Anthropic/Responses |
| `ProxyProtocolBridge.CodexTools.cs` | Codex `additional_tools` / 命名空间 / `custom_tool_call` / `tool_search` 映射及本地压缩摘要（`aitool-compact-v1:` / `magpie1:`）编解码 |
| `ProxyProtocolBridge.Helpers.cs` | 通用 JSON 读取、SSE `data:` 解析、`ExtractUsageFromElement` 公共 Token 提取 |

### 🚨 协议与计费红线
1. **内部 Usage 记账口径（绝不能算重）**：
   - `InputTokens` = **不含缓存的新增输入 Token**！
   - `TotalTokens = InputTokens + CachedTokens + OutputTokens`。
   - OpenAI 返回的 `prompt_tokens` 已包含 `prompt_tokens_details.cached_tokens`，落库时须减去缓存得到 `InputTokens`；而在逆向还原给 OpenAI 客户端时，`prompt_tokens = InputTokens + CachedTokens`（参考 `docs/testing.md` 第 4 节）。
2. **协议变更防漏检工具**：修改代理入口或桥接字段后，可在根目录跑：
   ```powershell
   dotnet run --project tools/ProtocolSyncCheck --skip-pull
   ```
   对比 `reference-projects/CLIProxyAPI` 与 `cc-switch` 的路由与字段覆盖差异。

---

## 7. OAuth 账号体系、隐藏站点、巡检与号池

### 7.1 四套专用栈 vs 通用设备码厂商栈

所有 OAuth 账号创建时都会通过对应 Provisioner 生成一条 **`Site`（`ManagedSource` 非空）** 并同步模型映射；在站点管理页（`SitesApiController`）默认过滤掉 `ManagedSource` 非空记录，避免用户误编辑或删成孤儿。

| 分类 | 厂商 / `VendorKey` | 账号表 (`Domain`) | Provisioner & QuotaService (`Web/Services`) | 登录方式 / 核心特征 |
|---|---|---|---|---|
| **专用栈** | OpenAI Codex | `CodexAccounts` + `CodexQuotaPeriods` | `CodexAccountProvisioner` / `CodexQuotaService` | PKCE 授权码回调贴回 + 凭证 JSON 导入；`wham/usage` 5H/周窗 + reset credits；401 单飞刷新与被动冷却 |
| **专用栈** | Google Antigravity | `GoogleAccounts` | `GoogleAccountProvisioner` / `GoogleAccountQuotaService` | OAuth 回调粘贴；并行拉取 `fetchAvailableModels` 与 `retrieveUserQuotaSummary` 合并解析 Gemini 5H / 周配额双桶（自动禁用覆盖 5H+周最大值，忽略 Claude）；上游封装进 Gemini envelope + ProjectId |
| **专用栈** | Kimi | `KimiAccounts` | `KimiAccountProvisioner` / `KimiQuotaService` | RFC 8628 设备码轮询 |
| **专用栈** | xAI (Grok) | `XaiAccounts` | `XaiAccountProvisioner` / `XaiQuotaService` | gRPC-web protobuf 额度解析 + 粘贴 `~/.grok/auth.json` |
| **通用栈** | `claude`、`kiro`、`trae-cn`、`trae-global`、`workbuddy-cn`、`workbuddy-global`、`copilot`、`minimax-cn`、`minimax-global`、`qoder`、`qoder-cn`、`zcode`（共 **8 个实现类 / 12 个 VendorKey**） | `DeviceOAuthAccounts`（`ManagedSource="device_oauth"`） | `DeviceOAuthAccountProvisioner` / `DeviceOAuthQuotaService` / `DeviceOAuthVendorRegistry` | 实现 `Infrastructure/OAuth/IDeviceOAuthVendor` 注册进 `Program.cs` 即可自动接入登录、刷新、巡检、隐藏站点、号池与网络策略 |

### 7.2 账号禁用状态矩阵（严格隔离，绝不能混写）
- `DisabledByFeatureToggle`：因关闭总开关 `OAuthFeaturesEnabled` 禁用；重开总开关时**只**恢复此类账号。
- `ManuallyDisabled`：用户手动停用；**巡检/冷却恢复必须跳过**。
- `IsQuotaCooling`（Codex 专有）：转发遇 `usage_limit_reached` 被动冷却，由 `CodexCooldownRecoveryService` 到期恢复。
- `RequiresReauth`：上游返回 `invalid_grant` 等明确拒绝刷新，停止后台刷新循环等待用户重登。
- `IsEnabled=false`（非以上标志）：额度巡检达到阈值自动禁用，交由 `AccountQuotaInspectionService` 按 `QuotaRecheckSchedules` 持久化的 **40–60 分钟随机复查**（滞回条件：用量严格低于 `max(1, threshold - 8)`，默认低于 `87%`）恢复。

### 7.3 WorkBuddy 与近期厂商特例
- **WorkBuddy**（`WorkBuddyOAuthVendor.cs`）：腾讯 CodeBuddy 桌面 Agent，登录走轮询 `/v2/plugin/auth/state` 与 `/token`，刷新通过 `X-Refresh-Token` + `X-Auth-Refresh-Source: plugin`；个人版积分拆分为 `wb_credits`、`wb_extra`、`wb_total` 三个窗口。**`DeviceOAuthQuotaService.SelectDisablePercent` 刻意排除这三个积分窗口**，以免基础月积分耗尽时误禁用仍有额外积分或可跑免费模型的账号。
- **号池（`AccountPools` + `AccountPoolSyncService`）**：把同厂商多个 OAuth 账号扇出生成常规 `ProxyRouteEntry`（标注 `ManagedByPoolId`）与 `ProxyRouteRule`。池本身不进代理热路径，因此现有熔断/冷却/亲和/时间窗全自动生效；手工路由入口与池入口重名时跳过并记录 `SkippedModels`，绝不覆盖用户手工配置。

---

## 8. 安全隔离：账号出口网络、会话隔离与引用归属守卫

1. **三态账号出口网络（`AccountNetworkPolicies`）**：
   - 主键为 `(ProviderKey, AccountId)`（通用设备厂商统一用 `ProviderKey="device-oauth"` + 本地 `AccountId`），模式为 `Legacy(0)` / `Direct(1)` / `ProxyProfile(2)`。
   - **生产 `NetworkTransport` 最多维护 64 个存活连接池 entry**，按实际账号/会话、用途、模式、Profile Id 与 `Int64` Revision 隔离分池；禁 Cookie 自动容器，使用显式 `NetworkCredential`，不回退静默直连。
   - 测试环境（`Testing`）在 `Program.cs` 中注册 `TestingNetworkTransport`，不会对真实公网发起连接。
   - `ForwardCredentialResolver` 与 `ForwardNetworkPolicyResolver` 在**真正发起上游 HTTP Send 的前一刻**才重读当前策略、加密代理配置及最新 AccessToken，确保切换/撤销/轮换立即生效。
2. **衍生会话隔离（`SessionIsolationKeys` + `AccountSessionIsolationService`）**：
   - 使用独立随机 256-bit 主密钥 + `HMAC-SHA256` 对 `(版本=1, 客户端Scope[AccessKeyId 或 admin], Provider, AccountId, 字段域, 原始Seed)` 派生出隔离的 `session_id` / `prompt_cache_key` / `trajectory_id`。
   - **升级避坑**：`SessionIsolation:EnableRawV2=true` 时密钥以原始编码随库保存（不再受重部署丢失 Data Protection 钥匙圈导致的重启死循环影响）；旧加密 v1 数据与 `ProxyProfiles` 密码仍依赖 `.aitool-secrets/` 下的钥匙圈，部署升级务必连同数据库一起备份。
3. **Responses 引用归属守卫（`UpstreamReferenceGuard`）**：
   - 在请求桥接删改字段前抓取 `previous_response_id`、`conversation`、`item_reference` 及原生加密 `compaction`，记录进 `UpstreamReferenceOwners`（24h TTL，仅存摘要不存对话明文）。后续重放强制绑定相同 `(owner + origin + protocol)`，防止多账号池把 A 账号的 response_id 发往 B 账号导致上下文错乱或报错。

---

## 9. 前端 SPA 工程全览（frontend/）

技术栈：**Vue 3.5 + TypeScript 5.6 + Vite 6 + Naive UI 2.40 + Pinia 2.3 + Vue Router 4.5 + Tailwind CSS + ECharts 5.5 + Vitest 4.1**。

### 9.1 开发环境与核心基建
- **Dev Server**：`frontend/vite.config.ts` 固定 `base: '/'`，输出 `../src/AITool.Web/wwwroot`，开发代理把 `/api`、`/v1`、`/health` 转发到 `VITE_API_TARGET || 'http://127.0.0.1:15029'`。
- **认证拦截器（`frontend/src/api/http.ts`）**：统一解包后端 `ApiResponse<T>` 四键（`success/data/message/errorCode`）；遇 `401` 时用单飞锁 `refreshPromise`（底层裸 axios 请求 `/api/auth/refresh` 防死锁）静默刷新 Token 并重放一次原请求；支持 `{ skipErrorNotify: true }` 自吞错误提示。
- **主题与皮肤系统（`composables/useTheme.ts` + `styles/main.css`）**：
  - 亮/暗双模式（`data-theme="dark"`）× **3 套皮肤**（默认经典 / `[data-skin='modern']` 现代科技渐变 / `[data-skin='cpa']` 暖纸工作台）。
  - **CSS 规范**：严禁硬编码 `#888`/`#666`/`#fff` 等文字底色，必须复用 `--bg-page`、`--bg-card`、`--bg-surface-soft`、`--text-primary`、`--text-color-secondary`、`--border-color-global` 与 `--status-*-bg/text`，保证暗黑模式和三皮肤下都对齐清晰。

### 9.2 全站 14 个核心路由（`frontend/src/router/index.ts`）

| 路径 | 主视图 (`frontend/src/views/`) | 核心能力 / 子页签（Hash 或 Query 参数） |
|---|---|---|
| `/login` | `LoginView.vue` | 首次设置管理密码（`setup`）或常规登录 |
| `/` | `DashboardView.vue` | 关键计数卡片与快捷入口 |
| `/analytics` | `AnalyticsView.vue` | ECharts 趋势/分布/延迟百分位/回退链分析 + 状态逻辑模块 `analyticsState.ts` |
| `/chat` | `ChatView.vue` (`ChatTestPane.vue`) | 交互对话测试、切换 Thinking 等级、展开每段 `meta` 尝试详情 |
| `/sites` | `SitesView.vue` | 站点 CRUD、多 Key 优先序弹窗、预设模板（`siteVendorPresets.ts`）、导出导入；`#quota` 切到 `SitesQuotaTab.vue`（站点额度总览） |
| `/oauth` | `OAuthView.vue` | **?tab=accounts / ?tab=inspection**：统一账号管理、登录弹窗、凭据导入导出、额度巡检日志；配套 `oauthAntigravityDisplay.ts` 与 `oauthWorkBuddyDisplay.ts` |
| `/models` | `ModelsView.vue` | 模型库、厂商目录图标归类（`models/vendorCatalogState.ts`）、站点映射与并发配置、定价面板 `ModelPricingPanel.vue` |
| `/routes` | `RouteManagementView.vue` | 路由外壳多页签：`#routes` (`RoutesView.vue` 拖拽排序/时间窗)、`#compatibility` (`CompatibilityView.vue`)、`#pools` (`AccountPoolsView.vue`) |
| `/access-keys` | `AccessKeysView.vue` | AccessKey CRUD 与路由白名单权限绑定 |
| `/detection` | `DetectionManagementView.vue` | 模型检测外壳：`#matrix` (`DetectionView.vue`)、`#tasks` (`DetectionTasksView.vue`) |
| `/model-health` | `ModelHealthManagementView.vue` | 健康外壳：`#health` (`ModelHealthView.vue`)、`#circuit-breaker` (`CircuitBreakerTab.vue`)、`#concurrency` (`ConcurrencyMonitorTab.vue`) |
| `/developer/invocations` | `DeveloperInvocationsView.vue` | 开发者调试总成（9 个 Tab）：调用追踪、Failure Dumps (`DiagnosticDumpsTab`)、客户端模拟 (`ClientSimulator`)、协议诊断 (`ProtocolDiagnosticsTab`)、请求头模板 (`HeaderProfilesTab`)、出口代理 (`ProxyProfilesTab`)、SQL 迁移 (`SqlMigrationsTab`)、网关搜索与识图 (`GatewayToolsTab` `#search-tools`)、共享 MCP (`SharedMcpTab` `#shared-mcp`，后两项关闭 `developerEnabled` 时仍可见) |
| `/usage-logs` | `UsageLogsView.vue` | 5 秒增量 Diff 刷新、来源品牌图标 (`usageSource.ts`/`SourceIcon`)、调用链路排查抽屉 |
| `/system/settings` | `SystemSettingsView.vue` | 运行时配置、并发策略、路由增强开关、OAuth 总开关与巡检参数、按来源清空日志 |

### 9.3 最近两次核心 UI 定制约定（改 `Detection` / `OAuth` 必读）
1. **模型检测页（`DetectionView.vue` + `DetectionApiController.cs`）**：
   - **刻意不受站点禁用限制**：站点在 `/sites` 被设为禁用，往往就是为了先在 `/detection` 探测通不通再决定是否开启。因此 `GET /api/admin/detection/matrix` 展示禁用站点（标「已禁用」徽章），单点/模型/全量探测均允许对已禁用站点发起探测；只有模型本身或 `SiteModelMapping` 禁用才排除。**不要擅自把禁用站点从检测页过滤掉**。
   - **模型置顶与自定义排序（`detectionState.ts`）**：排序持久化在浏览器 `localStorage` 键 `aitool.detection.modelOrder.v1`（`pinnedIds` + `orderIds`），支持置顶/取消置顶、上移下移、拖拽重排及「恢复默认排序」。
2. **OAuth 账号卡片设计约束（`OAuthView.vue`）**：
   - `.oauth-card` 外框遵循统一网格基准高度（`min-height: 440px`），**改动卡片内部展示时必须守住紧凑版式、禁止无约束撑大卡片破坏列高一致性**。
   - **Antigravity 卡片（`.oauth-card-antigravity` + `oauthAntigravityDisplay.ts`）**：额度窗口与模型标签**只展示 Google / Gemini 系列**（`filterAntigravityGoogleWindows` 按 `Gemini 5H` → `Gemini 周配额` 排序并过滤 Claude / GPT-OSS 桶，`filterAntigravityGoogleModels` 过滤模型标签）；下方嵌入日/周请求统计与估算费用卡（点击弹窗 `ag-stats-modal-body` 查看各模型用量明细）。
   - **WorkBuddy 卡片（`.oauth-card-workbuddy` + `oauthWorkBuddyDisplay.ts`）**：个人积分版卡片固定展示 **3 条进度条**（`积分`、`额外积分`、`积分合计`，数据来自 `WorkBuddyOAuthVendor.cs` 生成的 `wb_credits` / `wb_extra` / `wb_total` 窗口），附带相对重置天数与配速估算（`配速 +X%` / `配速 −X%`），企业/旧套餐按模式兼容展示。

---

## 10. 管理端 28 个控制器与运行时配置文件索引

### 10.1 `src/AITool.Web/Controllers/Admin/` 全量路由（28 个文件）
除 `AuthApiController` 部分匿名接口外，其余均要求管理端 JWT Bearer 认证：
- `AuthApiController` (`api/auth`)：登录状态+功能开关+版本号、密码登录（防爆破 `LoginRateLimitService`）、Refresh 轮换、登出、首次设置
- `DashboardApiController` (`api/admin/dashboard`)：概览统计
- `AnalyticsApiController` (`api/admin/analytics`)：多维聚合、分布与分位数
- `ChatApiController` (`api/admin/chat`)：后台在线对话测试与模型探测
- `SitesApiController` (`api/admin/sites`)：站点与多 Key CRUD、导入导出、站点余额刷新/总览
- `SiteCatalogApiController` (`api/admin/site-catalog`)：拉取远端模型与勾选导入模型库
- `ModelsApiController` (`api/admin/models`)：模型库 CRUD、映射管理、并发数、厂商目录与 `model-pricing.json` 读写/AI查价
- `RouteRulesApiController` (`api/admin/route-rules`)：路由入口启停、规则增删改查排序、时间窗
- `RouteFallbackApiController` (`api/admin/route-fallback`)：回退统计与事件流
- `CompatibilityProfilesApiController` (`api/admin/compatibility-profiles`)：兼容规则集 CRUD
- `AccountPoolsApiController` (`api/admin/account-pools`)：号池 CRUD、同步、`ClaimLegacyEntryAsync` 旧路由认领
- `AccessKeysApiController` (`api/admin/access-keys`)：代理 AccessKey 与路由权限管理
- `DetectionApiController` (`api/admin/detection`)：可用性矩阵与即时探测（单条/单模型/全量 `taskId`）
- `DetectionTasksApiController` (`api/admin/detection-tasks`)：Cron 巡检任务与执行历史
- `ModelHealthApiController` (`api/admin/model-health`)：健康监控列表与明细图表
- `UsageLogsApiController` (`api/admin/usage-logs`)：使用日志查询、链路详情、汇总
- `SystemSettingsApiController` (`api/admin/system`)：运行时全局参数读写、按条件清理日志
- **OAuth 家族（全部挂 `[ServiceFilter(typeof(OAuthFeatureToggleAttribute))]`，关闭总开关时返回 404）**：
  - `CodexApiController` (`api/admin/oauth` 兼旧别名 `api/admin/codex`)：Codex 账号、凭证导入导出、巡检触发/日志（含 `[AccountInspectionToggle]`）
  - `GoogleAccountsApiController` (`api/admin/google-accounts`)：Antigravity / Gemini 账号管理
  - `KimiAccountsApiController` (`api/admin/kimi-accounts`)：Kimi 账号管理
  - `XaiAccountsApiController` (`api/admin/xai-accounts`)：xAI / Grok 账号管理
  - `DeviceOAuthAccountsApiController` (`api/admin/device-oauth`)：通用 12 厂商登录会话、账号、模型与额度刷新
  - `AccountNetworkPoliciesApiController` (`api/admin/oauth/network-policies`)：账号出口网络策略查询/单改/批量改与能力探测
- **开发者工具与网关增强（大多受 `DeveloperFeaturesEnabled` 控制）**：
  - `DeveloperInvocationsApiController` (`api/admin/developer/invocations`)：调用追踪、失败 Dump、熔断清理、并发观察、离线协议诊断
  - `HeaderProfilesApiController` (`api/admin/developer/header-profiles`)：请求头预设模板读写与 AI 查最新版
  - `ProxyProfilesApiController` (`api/admin/developer/proxy-profiles`)：出口网络代理方案管理与联通测试
  - `SqlMigrationsApiController` (`api/admin/sql-migrations`)：执行与预览 `sql-migrations/*.sql`（需二次输入登录密码确认）
  - `GatewayEnhancementsApiController` (`api/admin/gateway-enhancements`)：网关稳定性开关、预算、搜索/识图、HTTP MCP、本机客户端配置生成

### 10.2 `src/AITool.Web/` 根目录关键配置文件（`publish.ps1` 自动保留或复制）
- `appsettings.json` / `appsettings.Development.json`：端口（`15029`）、`NativeMemory`、超时重试默认值、`CodexUpstream:ClientVersion`（`0.153.3`）、JWT 与 Swagger 开关。
- `client-header-profiles.json`：用户可扩展的客户端请求头配置文件（发布时备份保留）。
- `model-pricing.json` / `model-vendor-catalog.json`：本地模型价格表（含汇率与峰谷）和厂商正则/图标分类目录，均由后台界面读写并触发对应内存服务热刷新。
- `gateway-enhancements.json` / `.aitool-auth.json` / 密钥圈 `.aitool-secrets/`：部署机运行时生成，包含敏感密文；迁移服务器时必须连同 `aitool.db` 一起完整备份。

---

## 11. 构建、测试、发布脚本与高频修改地图

### 11.1 常用验证命令（改完代码后直接复制跑）

| 场景 | 命令（默认工作目录 `d:\Code\AI-Tool`） | 说明 |
|---|---|---|
| **后端单元测试** | `dotnet test tests/AITool.ApplicationTests/AITool.ApplicationTests.csproj` | 覆盖协议解析、解析器、WorkBuddy 适配、熔断、并发/计价/日志服务 |
| **后端集成测试（全量或过滤）** | `dotnet test tests/AITool.IntegrationTests/AITool.IntegrationTests.csproj --filter "FullyQualifiedName~<关键字>"` | 使用 `WebApplicationFactory<Program>` + 临时 SQLite + Stub Handler；全量跑较耗时，局部改动建议先过滤对应类/命名空间再按需跑全量 |
| **前端类型检查与构建** | `Set-Location frontend; npm run build` | 运行 `vue-tsc --noEmit && vite build`，产物直接更新到 `src/AITool.Web/wwwroot` |
| **前端单元测试** | `Set-Location frontend; npm run test` | 运行 `vitest run`（覆盖 API 适配层、纯状态模块及关键视图行为测试） |
| **全量一键构建** | `.\build.ps1` | 前端 build + 后端 Debug build |
| **发布到运行目录** | `.\publish.ps1 [-TargetDir "D:\Tool\AiTool"]` | 自动构建前后端 → Release publish → 停旧进程 → 备份/恢复配置保留 `*.db` → 重启后台程序 |
| **协议覆盖检查** | `dotnet run --project tools/ProtocolSyncCheck --skip-pull` | 检查相对参考项目的协议路由/字段差异（需存在 `reference-projects/`） |
| **版本增量检查** | 修改发版前递增 `src/AITool.Web/AITool.Web.csproj` 的 `<Version>` / `<AssemblyVersion>` / `<FileVersion>` | 避免浏览器左下角版本检查与旧实例混淆 |

### 11.2 高频需求 → 精确修改文件速查表

| 你想修改的需求 | 优先阅读与修改这些文件 |
|---|---|
| **新增/修改某通用 OAuth 厂商（如扫码流程/额度/默认模型/头指纹）** | `src/AITool.Infrastructure/OAuth/*OAuthVendor.cs` → 注册检查 `src/AITool.Web/Program.cs` → 前端卡片/配额解析检查 `frontend/src/views/OAuthView.vue` + 对应 `*Display.ts` → 如涉及禁用判断，查 `DeviceOAuthQuotaService.SelectDisablePercent` |
| **调整 OAuth 账号巡检/恢复频率或阈值逻辑** | `src/AITool.Web/Services/AccountQuotaInspectionService.cs`、`QuotaCachePolicy.cs`、`QuotaRecheckScheduleStore.cs` |
| **改动代理请求转换、Thinking/Reasoning、Codex/Gemini 参数兼容** | `src/AITool.Application/Proxy/ProxyProtocolResolver.cs`、`src/AITool.Protocol/ProxyProtocolBridge.*.cs` → 对应测试 `AITool.IntegrationTests/Proxy/` |
| **改动故障转移排序、冷却、并发控制、会话亲和或出口网络** | `ProxyRequestMetadataCache.cs`（记住 300s 缓存失效！）、`RouteCandidatePolicyService.cs`、`ModelConcurrencyLimiter.cs`、`RouteCircuitStateStore.cs`、`ForwardCredentialResolver.cs` |
| **调整某模型检测页面行为或接口** | `src/AITool.Web/Controllers/Admin/DetectionApiController.cs` + `frontend/src/views/DetectionView.vue` + `frontend/src/views/detectionState.ts` |
| **新增管理端页签或 API 字段** | 先改后端 `Web/Controllers/Admin/*.cs`（若有缓存在末尾调 `Invalidate*`）→ 再更新 `frontend/src/api/*.ts` → 再改 `.vue` 视图及伴随 `*State.ts`，最后补齐 `.test.ts` 与后端 IntegrationTest |
| **改数据库实体字段** | `src/AITool.Domain/...` 增加属性（SqlSugar 启动期 `InitTables` 自动 CodeFirst 增列；**不要删/改已有列名**，参照 `SystemRuntimeSettings` 用 `[SugarColumn(ColumnName = "...")]` 保持旧库兼容；历史脏数据回填参照 `AppDbContext.EnsureColumnDefaultBeforeInitTables`） |

### 11.3 协作规范速记（摘要自 `docs/project-handoff.md`）
- **版本提交规范**：仅当用户明确要求提交时再 `git commit`（不得擅自 `git push`），使用中文 conventional commit（如 `修复(scope)：...` / `优化(ui)：...`），并汇报真实跑过的构建与测试结果。
- **线上/测试库只读安全**：若连接了用户真实运行实例，只可做只读验证（登录、列表、预览），禁止未经同意做删改、导入或刷新实盘凭证。
- **任何状态变更后校验清单**：后端至少运行相关 `ApplicationTests`/`IntegrationTests`，前端必跑 `npm run test` 与 `npm run build`（保证 `vue-tsc --noEmit` 零报错且更新 `wwwroot`）。
