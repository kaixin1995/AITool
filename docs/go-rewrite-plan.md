# AI-Tool Go 全量复刻详细计划与插件化微内核架构设计文档

> **当前分支**：`master`（正式动工前建议切出独立开发分支，如 `git checkout -b go-rewrite`）  
> **架构总纲**：**微内核 + 万物皆可插件（Microkernel & Everything-as-a-Plugin）** + **纯 Go 零 CGO 单文件部署** + **极致开发/复刻效率** + **常驻内存压至 20–50 MB 级** + **现有前端/桌面端/老库零感兼容**。  
> **文档定位**：本阶段仅定稿架构与施工蓝图，**不编写任何 Go 业务代码**；后续开发严格按 `Phase 0 → Phase 10` 逐任务落地，每完成一个插件即对照现行 `.NET 8` 源码与测试集执行 1:1 黄金回归验收。
>
> **现行代码基线统计（核实自当前仓库 `src/`）**：
> - 服务端 5 个 `.NET` 工程共 **280 个 `.cs` 文件、约 93,387 行代码**（`Domain` 32 / 2,518 行、`Application` 50 / 3,516 行、`Protocol` 11 / 16,526 行、`Infrastructure` 55 / 18,253 行、`Web` 132 / 52,574 行）。
> - 管理端共 **28 个 Controller（251 处路由/HTTP 标注）**，代理端共 **14 个对外端点（含 WebSocket `/v1/responses`、`/v1/tools/*`、`/mcp/aitool`）**，SQLite 共 **30 张表**，托管后台服务共 **14 个**。
> - 现有测试基线：`tests/AITool.ApplicationTests`（实测 **48** 个测试文件 / 352 个用例）、`tests/AITool.IntegrationTests`（实测 **122** 个测试文件 / 1368 个 Fact）、`frontend/`（44 个 Vitest 测试文件）——均作为本次复刻的**黄金行为规范（Golden Oracle）**；测试数量随提交漂移，接手时一律以**钉死的对照基线提交实测为准**，勿沿用任何文档静态计数。
> - ⚠️ **Golden Oracle 甄别前置**：`docs/protocol-conversion-assessment-20261122.md`（PC-01～PC-11）证实历史测试存在「固化错误期望」的用例（如 PC-06 的 Gemini→Chat 缓存 token 出口口径），其中部分已于 11-22～27 修复（b656eec/af0df1a/f366869/5e03405）。导出黄金夹具前必须逐条对照 PC 清单区分**有意语义 vs 已修缺陷**，不得把历史测试期望整体当规范；`docs/protocol-bridge.md` 中「提取时扣减缓存」的描述也已被 PC-06 标记为落后于代码，以源码为准。
> - ⚠️ **空壳目录陷阱**：`src/Modules`、`src/AITool.Core`、`src/AITool.Admin`、`src/AITool.AllInOne` 与 `tests/AITool.Core|Admin.IntegrationTests` 均只剩 bin/obj 构建残留（不在 `AiTool.slnx`，源码分别在 `refactor/business-modules` 与 `split-core-admin-architecture` 分支且已并入现行架构）。任何端点审计、夹具扫描、目录遍历工具都必须**显式排除**这些目录。

---

## 目录

1. [复刻目标、选型优势与非目标边界](#1-复刻目标选型优势与非目标边界)
2. [现状环境检查与前置依赖](#2-现状环境检查与前置依赖)
3. [核心架构设计：Go 微内核 + 三层统一插件体系（万物皆可插件）](#3-核心架构设计go-微内核--三层统一插件体系万物皆可插件)
   - [3.1 微内核极简职责边界](#31-微内核极简职责边界)
   - [3.2 三层插件形态：兼顾低内存、极简部署与免编译热扩展](#32-三层插件形态兼顾低内存极简部署与免编译热扩展)
   - [3.3 12 大一等扩展点（Extension Points）与 Go Interface 契约设计](#33-12-大一等扩展点extension-points与-go-interface-契约设计)
   - [3.4 插件生命周期、依赖拓扑、热路径无锁快照与内存回收机制](#34-插件生命周期依赖拓扑热路径无锁快照与内存回收机制)
   - [3.5 Go 依赖选型与单 Module 插件化目录拓扑](#35-go-依赖选型与单-module-插件化目录拓扑)
4. [跨语言复刻 8 大核心兼容红线与 Go 专属避坑设计](#4-跨语言复刻-8-大核心兼容红线与-go-专属避坑设计)
5. [超细粒度分阶段施工计划（Phase 0 → Phase 10）](#5-超细粒度分阶段施工计划phase-0--phase-10)
   - [Phase 0：Go 工具链、微内核 + 插件 SDK 骨架与双轨验证脚手架](#phase-0go-工具链微内核--插件-sdk-骨架与双轨验证脚手架)
   - [Phase 1：SQLite 30 表存储插件、加密认证插件与密文迁移 CLI](#phase-1sqlite-30-表存储插件加密认证插件与密文迁移-cli)
   - [Phase 2：基础管理模块插件与热路径 300s 元数据缓存](#phase-2基础管理模块插件与热路径-300s-元数据缓存)
   - [Phase 3：代理管线内核、路由/传输插件与 OpenAI 同协议端到端打通](#phase-3代理管线内核路由传输插件与-openai-同协议端到端打通)
   - [Phase 4：协议转换插件族（6 大协议插件 + 黄金 Diff 门禁）](#phase-4协议转换插件族6-大协议插件--黄金-diff-门禁)
   - [Phase 5：安全隔离钩子与策略插件（出口网络 / 会话隔离 / 引用归属守卫）](#phase-5安全隔离钩子与策略插件出口网络--会话隔离--引用归属守卫)
   - [Phase 6：四大专用 OAuth 厂商插件（Codex / Antigravity / Kimi / xAI）](#phase-6四大专用-oauth-厂商插件codex--antigravity--kimi--xai)
   - [Phase 7：8 类 / 12 厂商设备 OAuth 插件、号池插件与统一巡检调度插件](#phase-78-类--12-厂商设备-oauth-插件号池插件与统一巡检调度插件)
   - [Phase 8：运营观测类管理插件（日志 / 统计 / 检测 / 健康 / 站点余额 / 对话）](#phase-8运营观测类管理插件日志--统计--检测--健康--站点余额--对话)
   - [Phase 9：网关增强插件、统一工具/MCP 插件、开发者工具 5 子插件与外挂插件桥](#phase-9网关增强插件统一工具mcp-插件开发者工具-5-子插件与外挂插件桥)
   - [Phase 10：pprof 深度内存调优、影子双跑压测、生产迁移与切换演练](#phase-10pprof-深度内存调优影子双跑压测生产迁移与切换演练)
6. [现有资产 → Go 插件化架构 1:1 映射总表](#6-现有资产--go-插件化架构-11-映射总表)
7. [内存预算、性能与插件系统验收硬指标（KPI）](#7-内存预算性能与插件系统验收硬指标kpi)
8. [后期扩展实战范例：新增自定义 Go/声明式/外挂插件的 3 步工作流](#8-后期扩展实战范例新增自定义-go声明式外挂插件的-3-步工作流)

---

## 1. 复刻目标、选型优势与非目标边界

### 1.1 为什么选 Go + 微内核插件化？
1. **彻底摆脱 .NET 底座内存，同时把复刻与迭代速度拉满**：
   - 将常驻内存从 `.NET 8` 的 ~100–220 MB 压降至 **空载 20–35 MB / 常态 35–75 MB RSS**，冷启动 **20–50 ms**，完全适配 512MB/1GB 小内存 VPS。
   - **纯 Go 零 CGO（`CGO_ENABLED=0`）**：在 Windows 本机无需安装 MSVC/GCC，5 秒交叉编译出 Linux x64/arm64 零依赖静态单二进制（可选 `//go:embed` 将前端一起打进单文件）。
   - **开发与维护效率极致契合**：Go 的隐式 `interface`、`map[string]any` 动态 JSON 处理、`goroutine` + `context.Context` + `singleflight`、`1–3 秒` 增量测试循环，极度适配 `AITool.Protocol`（1.65 万行动态 JSON 桥接）与 12 个 OAuth 厂商的快速复刻和长期追新。
2. **万物皆可插件（Plugin-First Microkernel）**：
   - **内核零业务逻辑**：微内核不写死任何具体协议、厂商、路由策略、余额规则或 MCP 工具；全部现有能力作为**一等标准插件**接入。
   - **开关即插件生命周期**：原 `OAuthFeaturesEnabled`、`DeveloperFeaturesEnabled`、5 个开发者子开关与巡检开关统一收敛为内核插件启停机制——禁用即摘除热路径、停后台任务、释放内存。
3. **100% 兼容既有前端、桌面端与老库资产**：
   - 现有 `frontend/`（Vue 3 + Naive UI，14 个页面）与 `src/AITool.Desktop/`（Avalonia 桌面壳）**零重写直接复用**；新增 `/api/admin/plugins/*` 为纯增量接口。
   - 现有 `aitool.db`、`.aitool-auth.json`、`appsettings.json`、`client-header-profiles.json`、`model-pricing.json`、`model-vendor-catalog.json` 最大化平滑兼容，密文部分提供确定性离线迁移 CLI。
4. **双轨并存、黄金对照**：
   - 保留原 `src/` 与 `tests/` 只读作为规格基线与 Golden Oracle；全部 Go 代码新建于顶层 **`go/`** 目录，独立构建测试，互不干扰。

### 1.2 明确的非目标
- **严禁使用 Go 标准库 `plugin`（`.so`）动态加载**：该机制不支持 Windows、对编译环境与版本要求极其苛刻且无法卸载内存；免编译热扩展统一走 **Tier 2 声明式插件**、**Tier 3A Sidecar IPC 插件** 与 **Tier 3B 纯 Go `wazero` Wasm 插件**。
- 不引入重型框架（避免重反射全套大框架），坚持标准库 `net/http` + 极简组合中间件。
- 不引入外部数据库或缓存中间件（坚持单机 SQLite + 单二进制极简运维）。

---

## 2. 现状环境检查与前置依赖

### 2.1 本机环境核查结论（2026-11-30 实测）
- **Go 工具链**：本机尚未安装 Go（`GO_NOT_INSTALLED`）。
- **C/C++ 编译器**：未安装（但本方案采用纯 Go SQLite `modernc.org/sqlite` + 纯 Go 密码学/TLS + 纯 Go Wasm `wazero`，**开发与跨平台打包全程 `CGO_ENABLED=0`，完全不需要安装 MSVC 或 GCC！**）。
- **Phase 0 前置准备（1 分钟搞定）**：
  1. 安装 **Go 1.24+**（Windows MSI 官方安装包）；
  2. 安装 `golangci-lint`（代码静态检查）；
  3. 验证 `go version` 与跨平台交叉编译：`GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build`。

---

## 3. 核心架构设计：Go 微内核 + 三层统一插件体系（万物皆可插件）

### 3.1 微内核极简职责边界

`go/internal/kernel` 保持极度克制（目标 < 2,500 行代码），**只负责 7 项基础设施**，严禁出现任何 OpenAI/Anthropic/Gemini/Codex/WorkBuddy 硬编码：

```text
┌────────────────────────────────────────────────────────────────────────────┐
│                        cmd/aitool-server (宿主外壳)                         │
│  配置加载 · GOMEMLIMIT/闲时归还 · SPA 静态托管(或 go:embed) · BuildTag 装配 │
├────────────────────────────────────────────────────────────────────────────┤
│                       internal/kernel (Go 微内核)                          │
│  1. PluginRegistry & DAG 拓扑引擎 (Discover → Init → Start → Reload → Stop)│
│  2. ServiceBus (类型安全服务定位，支持插件间按 interface 解耦调用)          │
│  3. ExtensionRegistry (12 大一等扩展点登记册)                               │
│  4. CompiledPipeline (atomic.Pointer 无锁不可变快照：启停时原子切换热路径)  │
│  5. EventBus (非阻塞有界异步事件总线：配置变更自动驱逐缓存/触发号池对账)    │
│  6. JobScheduler (统一 goroutine 后台任务托管、防重入、优雅 context 取消)   │
│  7. DynamicRouter (chi 动态子路由热挂载/状态门控 + /api 统一 JWT 守卫)      │
├────────────────────────────────────────────────────────────────────────────┤
│                        pkg/pluginsdk (稳定插件契约层)                       │
│     Plugin 接口 · PluginManifest · 12 大扩展点 Interface · 公共 DTO        │
├───────────────┬───────────────────────────────┬────────────────────────────┤
│ Tier 1 内建插件 │ Tier 2 声明式热加载插件         │ Tier 3 动态外挂/沙箱插件    │
│ Go Packages   │ plugins/*/plugin.toml(免编译)  │ Sidecar IPC / wazero Wasm  │
│ (主力·零开销)  │ (预设/头/规则/余额/目录/工具)  │ (跨语言热插拔·崩溃隔离)     │
└───────────────┴───────────────────────────────┴────────────────────────────┘
```

### 3.2 三层插件形态：兼顾低内存、极简部署与免编译热扩展

所有三层插件在内核视角下**完全同构**（Tier 2 与 Tier 3 通过薄适配器封装为标准 `pluginsdk` 接口注入 `ExtensionRegistry`）：

| 层级 | 插件形态 | 适用场景 | 内存/性能开销 | 热加载能力 |
|---|---|---|---|---|
| **Tier 1** | **原生 Go 内建插件包（Build Tags 可裁剪）** | 全部核心协议转换、SSE 状态机、12 个 OAuth 厂商、路由调度、安全隔离、运营管理模块 | **零额外开销**（直接 Go 接口调用，可通过 `-tags minimal_gateway` 物理裁掉非核心插件） | 编译期裁剪 + **运行时秒级启用/停用** |
| **Tier 2** | **声明式清单插件（`plugins/<id>/plugin.toml`）** | 新站点预设、新客户端请求头模板、兼容字段改写规则、站点余额 HTTP+表达式插件、模型厂商正则目录、自定义 HTTP/MCP 工具 | **几 KB 级** | **完全免编译运行时热加载/热重载** |
| **Tier 3A** | **进程外 Sidecar 插件（JSON-RPC 2.0 over UDS / Named Pipe / stdio）** | 后期用 **Go / Python / Node / Rust** 任意语言扩展新 OAuth、新 MCP 工具、自定义风控、飞书/钉钉/Telegram 告警 | 未启用时 **0 字节**；按需拉起独立进程，崩溃绝不拖垮主网关 | **完全免编译热插拔、进程级故障隔离** |
| **Tier 3B** | **纯 Go Wasm 沙箱插件（`-tags wasm_plugins`，基于 `wazero`）** | 进程内低延迟、免重新编译、绝对安全沙箱的纯计算扩展（自定义路由评分器、协议/字段过滤器、额度 JSON 解析器、日志脱敏器） | 默认构建关闭占 **0 字节**；开启后仍保持 **`CGO_ENABLED=0` 零 CGO 静态编译** | **免编译热安装、单插件内存硬上限可配** |

---

### 3.3 12 大一等扩展点（Extension Points）与 Go Interface 契约设计

全部定义在 `go/pkg/pluginsdk/`，全部遵循 Go 惯例（首个参数 `ctx context.Context`，显式 `error` 返回，无全局隐式状态）：

#### 扩展点 1：`Plugin`（基础元信息与生命周期）
```go
type Plugin interface {
    Manifest() PluginManifest // ID, Name, Version, Category, Dependencies, Capabilities, DefaultEnabled, ConfigSchema
    Register(reg Registrar) error
    Start(ctx context.Context, rt Runtime) error
    Reload(ctx context.Context, cfg json.RawMessage) error
    Stop(ctx context.Context) error
}
```
- `Capabilities` 声明权限边界：`NetworkOutbound`、`StorageRead`、`StorageWrite`、`SecretsRead`、`AdminRoutes`、`ProxyHooks`、`BackgroundJobs`。

#### 扩展点 2：`InboundProtocolPlugin`（入站协议入口插件）
- 挂载对外代理 HTTP / WebSocket 路由，将入站报文解析为统一 `ProxyRequestEnvelope`（模型名、是否流式、原始 Body、推理强度提示、客户端协议、来源与 AccessKey）。
- **内置实现**：`inbound/openai`（`/v1/models`、`/v1/chat/completions`、`/v1/completions`、`/v1/embeddings`）、`inbound/responses`（`/v1/responses` HTTP+WS、`/v1/responses/compact`）、`inbound/anthropic`（`/v1/messages`、`/v1/messages/count_tokens`）。
- **后期可扩展**：直接新增 `inbound/gemini`（原生 `/v1beta/models/*`）或 `inbound/ollama`（`/api/chat`），内核零改动。

#### 扩展点 3：`ProtocolBridgePlugin`（协议互转与渠道适配插件）
- `ProtocolTransformer`：`Supports(src, dst ProtocolKind) bool`、`TransformRequest(...)`、`TransformResponse(...)`、`NewStreamAdapter(...) StreamEventAdapter`。
- `ChannelRequestRewriter`：渠道级特化改写（如 `WorkBuddyChatAdapter` 11128 改写、`CodexTools`、`CompatibilityProfile` 规则集）。
- **内置实现**：`core`、`openai_anthropic`、`responses`、`anthropic_responses`（直转）、`gemini`、`codex_tools`、`workbuddy`。

#### 扩展点 4：`UpstreamTransportPlugin`（上游传输、客户端指纹与出口网络隔离插件）
- `HeaderEmulationProvider`：预设请求头 + 占位符求值（`${guid}`、`${nanoid:N}`、`${timestamp}` 等）+ `client-header-profiles.json` 热更新。
- `UpstreamSendBoundary`：发包前头规范化/旧头剥离、`v1internal:` chunked 传输与流式 gzip 解码（`AntigravityDesktopHeaders`）。
- `EgressNetworkProvider`：三态账号出口网络（`Legacy`/`Direct`/`ProxyProfile` + 64 池 LRU 隔离 + 禁 Cookie + Fail-Closed 不静默回退直连）。

#### 扩展点 5：`RoutingPolicyPlugin`（路由过滤、评分与错误分类插件）
- `RouteCandidateFilter`（硬过滤）：时间窗过滤、AccessKey 白名单、熔断拦截、模型并发 `SkipOnFull`、Responses 引用归属硬绑定。
- `RouteCandidateScorer`（优先级评分叠加）：三级优先级、5 分钟会话亲和（`SessionAffinity`）、配额最快重置优先（`RouteQuotaOrdering`）。
- `FallbackErrorClassifier`（错误归因与冷却时长）：客户端取消不回退、严格 400/413/422 关键词、401 刷新重试、429 `Retry-After`、配额耗尽分级冷却（封顶 8 天）。
- **后期可扩展**：一行注册即可新增“最低延迟优先”、“最低单价优先”、“平滑加权轮询”、“灰度分流”插件。

#### 扩展点 6：`ProxyLifecycleHook`（代理全链路 7 阶段拦截钩子插件）
按 `Priority() int` 预编译为不可变快照切片：
1. `OnRequestReceived`：在飞计数（`ProxyTrafficGauge`）、预算准入（`GatewayBudgetGate`）、自定义限流；
2. `BeforeRouteSelect`：Responses 引用前置提取（字段剥离前）；
3. `BeforeUpstreamSend`：临发重验凭据快照、衍生会话隔离（`AccountSessionIsolation`）、Trace 入站捕获；
4. `OnUpstreamHeaders`：401 单飞刷新触发、首包状态监控；
5. `OnStreamChunk`：`SseHeadBuffer`、`ReplyLoopDetector`、SSE `: keepalive`、增量脱敏/审计；
6. `BeforeClientExpose`：`UpstreamReferenceGuard.CommitOutput` 原子持久化边界；
7. `OnRequestFinished`：异步用量落库、预算结算、Trace 收口、诊断 Dump 落盘、告警事件发射。

#### 扩展点 7：`OAuthProviderPlugin`（统一 OAuth 账号供给与配额插件）
将原 `.NET` “4 套专用栈 + 8 类/12 设备码厂商”**彻底统一为同一套平权插件模型**：
- 基础必选接口：`VendorKey()`、`AuthFlowKind()`、`LoginHandler`、`TokenRefresher`、`ModelFetcher`、`QuotaProvider`（含 `SelectDisablePercent`，如 Antigravity 仅看全部 Gemini 窗口最大值忽略 Claude、WorkBuddy 排除三积分窗口）、`SiteProvisionerHook`。
- 可选能力接口（Go 隐式接口类型断言极度优雅！）：
  - `CooldownRecoverable`（Codex 被动冷却）；
  - `ResetCreditsCapable`（Codex 手动重置 credits）；
  - `QuotaHistoryCapable`（Codex 周期曲线）；
  - `ExtraRoutesProvider`（厂商专属管理接口）。
- **内置 12 个平权插件**：`codex`、`google_antigravity`、`kimi`、`xai_grok`、`workbuddy`（cn/global）、`claude`、`copilot`、`kiro`、`trae`（cn/global）、`minimax`（cn/global）、`qoder`（cn/global）、`zcode`。

#### 扩展点 8：`SiteQuotaPlugin`（普通站点余额/套餐查询插件）
- `ProviderKey()`、`SupportsSite(...)`、`QueryQuota(...)`、`ParseCached(rawJSON)`。
- 内置 `zhipu`、`deepseek`、`custom_expr`，并无缝接通 Tier 2 声明式配置。

#### 扩展点 9：`StorageBackendPlugin` & `SecretVaultPlugin`（存储与加密底座插件）
- 业务与存储通过 Repository 接口族和 `SecretVault` 接口完全解耦；默认内置 `storage/sqlite`（`modernc.org/sqlite`）+ `vault/aead`（`.aitool-master.key` + `XChaCha20-Poly1305`），预留未来扩展 PostgreSQL / MySQL / 外部 KMS。

#### 扩展点 10：`BackgroundJobPlugin`（统一后台任务插件）
- 统一向 `JobScheduler` 注册 `Interval` / `Cron` / `ContinuousWorker` 任务，自动获得 `context.Context` 优雅停机、防重入、状态观测、手动触发与插件停用即时取消能力。

#### 扩展点 11：`AdminModulePlugin`（管理端 API 模块与特性开关插件）
- 28 组管理接口拆为领域插件按模块挂载路由，外加内核自带增量控制面 `/api/admin/plugins/*`（查询状态/依赖图、运行时启停、热重载、单插件配置读写）。

#### 扩展点 12：`GatewayToolPlugin` & `TelemetrySinkPlugin`（统一工具/MCP 与可观测性插件）
- 实现一个 `GatewayToolPlugin` 自动同时暴露为 `/v1/tools/*` 与 `/mcp/aitool`（内置 `search` + `describe-image`）；
- `TelemetrySinkPlugin` 订阅 `EventBus`（内置 SQLite 用量日志批写 + `slog`，后期零侵入挂 Prometheus / OTel / 飞书 / 钉钉 / Telegram 告警）。

---

### 3.4 插件生命周期、依赖拓扑、热路径无锁快照与内存回收机制

1. **确定性 DAG 生命周期**：
   - 启动阶段按 `Dependencies` 做拓扑排序并检测环依赖；状态机 `Discovered → Validated → Registered → Active ⇄ Disabled → Stopped`。
   - 历史开关（`OAuthFeaturesEnabled`、`DeveloperFeaturesEnabled`、5 个开发者子开关、`AccountInspectionEnabled`）与 `PluginStates` 持久化状态双向同步，老前端无感衔接。
2. **热路径零锁无分支快照（`atomic.Pointer[CompiledPipeline]`）**：
   - `/v1/*` 每次请求仅做一次原子指针加载（`pipeline := kernel.Pipeline.Load()`），零互斥锁、零动态 map 查找、零反射。
   - 插件被禁用或配置热更新时，后台重建只读 `CompiledPipeline` 并原子替换；被禁用的插件直接不在切片中，**真正做到禁用即 0 CPU 分支、0 内存分配**。
   - **路由热挂载的实现语义**：`chi` 没有原生「卸载路由」API；插件启停时 `DynamicRouter` 必须与 `CompiledPipeline` 同模式——**整体重建 `chi.Router` 并原子替换**（`atomic.Pointer[chi.Router]` 或经快照间接寻址），严禁在旧 router 上增量删改。特别注意：`r.Use()` 中间件只作用于**注册时已存在**的路由，重建后的路由树与 SPA fallback 是否仍被 `/api` JWT 守卫覆盖必须写专门集成测试（Rust 版 axum `.layer` 曾因 fallback 后注册导致守卫整体裸奔，见 G0.7）。
3. **非关键插件 panic 与超时隔离**：
   - 非关键钩子（Trace、Dump、告警、Tier 3 Sidecar/Wasm）统一包裹 `recover()` 与 `context.WithTimeout`，单插件出错绝不中断核心代理请求。
4. **Go 专属主动内存管控（`internal/config/memguard.go`）**：
   - 启动即应用 `debug.SetMemoryLimit(limitBytes)`（默认按配置如 `64MiB` / `96MiB`）与可配 `GOGC`（默认 `50`–`80`）；
   - 当 `ProxyTrafficGauge` 在飞数为 0 且静默 ≥ 2 分钟，后台轻任务按需调用 `debug.FreeOSMemory()` 主动把空闲堆页归还 OS（纯 Go 跨平台，彻底告别平台特定 P/Invoke）；
   - 热路径复用 `sync.Pool` 管理 `32KB` SSE 读缓冲与中小型 `bytes.Buffer`（超 256KB 的大 buffer 不放回池中，防止常驻撑高水位！）。

---

### 3.5 Go 依赖选型与单 Module 插件化目录拓扑

#### 核心依赖选型（全部纯 Go、零 CGO、编译极快）
- **Web / WS**：`net/http` + `github.com/go-chi/chi/v5` + `github.com/coder/websocket`
- **SQLite**：`modernc.org/sqlite` + `database/sql`（零 CGO 静态交叉编译；可选 Build Tag `cgo_sqlite` 切 `mattn/go-sqlite3`）
- **并发与缓存**：`golang.org/x/sync/singleflight`、`sync/atomic.Pointer`、`github.com/hashicorp/golang-lru/v2/expirable`
- **密码学与 JWT**：`golang.org/x/crypto/pbkdf2`、`golang.org/x/crypto/chacha20poly1305`、`github.com/golang-jwt/jwt/v5`、标准库 `crypto/{sha256,hmac,md5,ecdsa,elliptic,subtle,tls}`
- **网络与代理**：`net/http` + `golang.org/x/net/proxy`（SOCKS5）
- **日志 / 配置 / 调度**：`log/slog` + `gopkg.in/natefinch/lumberjack.v2`、`github.com/BurntSushi/toml`、`github.com/robfig/cron/v3`、`github.com/google/uuid`
- **可选 Wasm 沙箱（`-tags wasm_plugins`）**：`github.com/tetratelabs/wazero`（纯 Go 零 CGO）

#### 单 Module 插件化目录结构（`go/`）

```text
go/
├── go.mod                                  # 单 Go Module：1–3 秒增量构建与全量单测
├── go.sum
├── cmd/
│   ├── aitool-server/                      # 主服务二进制入口（Build Tags: full / minimal_gateway / embed_frontend / wasm_plugins）
│   └── aitool-migrate/                     # 离线工具 CLI（.NET DataProtection 密文迁移、老库校验、.NET↔Go 影子 Diff）
├── pkg/
│   └── pluginsdk/                          # 稳定插件契约层（Plugin、12 大扩展点 interface、Manifest、HookContext、公共 DTO）
├── internal/
│   ├── domain/                             # 30 张表领域模型、ApiResponse[T]、常量、错误码
│   ├── kernel/                             # 微内核（Registry、DAG、ServiceBus、EventBus、atomic.Pointer Pipeline、JobScheduler、DynamicRouter）
│   ├── crypto/                             # PBKDF2/MD5、HS256 JWT、LocalAuthSettings、HMAC 会话派生、AEAD 密钥库
│   ├── config/                             # appsettings.json + 环境变量映射、版本注入(-ldflags)、GOMEMLIMIT & 闲时 FreeOSMemory
│   └── bridge/                             # Tier 2 声明式 TOML 引擎 + Tier 3A Sidecar IPC 桥 + [tag:wasm_plugins] Tier 3B wazero 桥
├── plugins/                                # 万物皆可插件：按业务扩展域清晰分包，禁止跨插件私自耦合，全部经 SDK/ServiceBus 通信
│   ├── storage/sqlite/                     # StorageBackendPlugin (30表 DDL/补列 + DateTimeOffset兼容 + 读写分离 + 批量日志通道)
│   ├── network/egress/                     # UpstreamTransportPlugin (三态网络 64 池 + 代理校验 + 客户端伪装 + Antigravity 边界)
│   ├── proxy/core/                         # 代理转发执行循环、300s 元数据缓存、熔断/并发/亲和/配额评分/400分类/SSE 守护插件
│   ├── inbound/                            # InboundProtocolPlugin (openai / responses HTTP+WS / anthropic)
│   ├── protocols/                          # ProtocolBridgePlugin (core / openai_anthropic / responses / anthropic_responses / gemini / codex_tools / workbuddy)
│   ├── guards/                             # 会话隔离钩子插件 + Responses 引用归属守卫插件
│   ├── oauth/core/                         # OAuth 统一底座（隐藏站点供给、五态禁用矩阵、singleflight 401 刷新、统一巡检调度）
│   ├── oauth/dedicated/                    # 4 大专用 OAuth 插件 (codex / google_antigravity / kimi / xai_grok)
│   ├── oauth/device/                       # 通用设备托管主机 + 8 类/12 厂商插件 (workbuddy / claude / copilot / kiro / trae / minimax / qoder / zcode)
│   ├── pools/                              # 生成式号池同步、对账与管理插件
│   ├── sitequota/                          # SiteQuotaPlugin (zhipu / deepseek / custom_expr)
│   ├── admin/core/                         # 基础管理插件 (Auth / Sites / SiteCatalog / Models / Routes / Compatibility / AccessKeys / System / Dashboard)
│   ├── admin/observability/                # 运营观测插件 (UsageLogs / RouteFallback / Analytics / Detection / ModelHealth / Chat)
│   ├── gateway/enhancements/               # 预算门控/SSE 保活钩子 + 统一 Tool/MCP 插件 (search / describe-image / /mcp/aitool)
│   └── devtools/                           # 开发者工具 5 独立子插件 (trace / dumps / diagnostics / headers / sql_migrations)
├── external-plugins-examples/              # Tier 2 声明式 & Tier 3 Sidecar/Wasm 参考示例插件
└── test/
    ├── fixtures/                           # 从 .NET 导出的黄金 JSON/SSE/配额/加密校验样本
    └── parity/                             # 端到端集成测试（httptest/随机端口 + 临时 SQLite + Mock 上游）
```

> **Build Tags 裁剪能力**：
> - 默认构建（`full`）：100% 完整功能版（静态二进制约 18–25 MB，空载 RSS 约 20–35 MB）；
> - `-tags minimal_gateway`：仅编入核心网关 + 基础管理插件（二进制更小，空载 RSS **~15–22 MB**）；
> - `-tags embed_frontend`：将 `frontend` 编译产物直接打进单个可执行文件，实现真正的“拷贝 1 个文件即可部署”。

---

## 4. 跨语言复刻 8 大核心兼容红线与 Go 专属避坑设计

1. **红线 1 — ASP.NET Core `DataProtection` 历史密文迁移**：
   - 原 `.NET` 在 `ProxyProfiles`、`SessionIsolationKeys`（v1）、`gateway-enhancements.json` 3 处使用了 `IDataProtector`（`.aitool-secrets/`）。
   - Go 侧使用 `vault/aead`（`.aitool-master.key` + `XChaCha20-Poly1305` + purpose AAD）；通过一次性 `.NET` 导出脚本 + `aitool-migrate import-secrets` 无损重加密迁移，绝不丢老凭据。
2. **红线 2 — SQLite `DateTimeOffset` 本地时钟兼容**：
   - 对齐原 `AppDbContext.cs`（L203–238）本地时钟文本存储，封装 `DbTime` 自定义 `sql.Scanner`/`driver.Valuer`，兼容读取无时区本地时间 / `+08:00` / `Z`，全量通过 `DateTimeOffsetQueryConsistencyTests` 边界回归。
3. **红线 3 — 前后端 JSON 与路由契约零差异**：
   - `/api/*` 严格输出四键 `ApiResponse[T]`（`success/data/message/errorCode`，`camelCase`）、`/api` 401 白名单、小写连字符 UUID、与 `.NET` 字节序一致的 `CircuitKey` 派生、枚举序列化形态严格核对 `frontend/src/api/*.ts`。
   - **Go 专属避坑**：Go 中空切片 `var s []T` 序列化为 `null` 而 `make([]T, 0)` 序列化为 `[]`；所有面向前端的 DTO 列表字段务必保证非 nil（或通过统一序列化辅助保证输出 `[]` 而非 `null`，避免前端 `.length`/`.map` 报错）。
   - **null 字段保留与 `omitempty` 禁令**：.NET `System.Text.Json` 默认输出显式 `"message": null` / `"data": null`，而 Go 的 `omitempty` 会把零值字段整个吞掉。契约 DTO 禁止无脑加 `omitempty`；哪些字段可省略、哪些必须保留 null，逐字段以 `frontend/src/api/*.ts`（UI 契约 golden source）与 .NET 实际响应为准，用字节级黄金样本锁定。
   - **JSON 数字精度红线**：`map[string]any` 解码默认走 `float64`，而 `.NET ticks`（≈6.3e17）、账号网络策略的 `Int64 Revision`、超大 token 计数与积分值均超出 `float64` 精确整数上界 `2^53`（≈9e15），**会静默损坏数据且无任何报错**。凡动态解析 JSON 的路径一律 `decoder.UseNumber()` / `json.Number`；涉险字段（ticks、revision、token 四元组、积分余额）优先走强类型 struct 反序列化。
4. **红线 4 — Antigravity / Codex 上游请求头与传输指纹零退化**：
   - `AntigravityDesktopHeaders` 保持精准请求头集合（`User-Agent`、`Authorization`、`Accept-Encoding: gzip`、`Content-Type: application/json`），剥离 `requestId`/`requestType`/`x-goog-api-client` 等旧残留头；
   - `v1internal:` 代理转发请求通过非定长 `io.Reader` 包装 + `req.ContentLength = -1` 强制走 **`Transfer-Encoding: chunked`（不带 `Content-Length`）**；
   - 响应流式 gzip 解压不破坏逐块透传；若上游实测需严格 wire-level 头顺序，可直接在 `UpstreamSendBoundary` 插件中局部替换自定义 `RoundTripper`，内核零改动。
   - **JSON 请求体键序**：Antigravity `v1internal` 封套在 .NET 中按固定键序构造（`ProxyProtocolBridge.Gemini.cs` L403–457：`project → requestId → model → userAgent → requestType → request`），而 Go `map` 无序、`encoding/json` 按内部序输出。若上游对 body 键序敏感（反指纹检测），封套必须手工按序拼接（`bytes.Buffer` 逐字段写入或有序 Map 类型）；黄金 Diff 需包含**字节级**封套样本先行验证上游是否在意键序。
5. **红线 5 — Usage 记账四元组口径**：
   - `InputTokens` = 不含缓存的新增输入 Token；`TotalTokens = InputTokens + CachedTokens + OutputTokens`；全链路 `int64`。
6. **红线 6 — 流式零积压、客户端断连取消与并发竞态防线**：
   - 流式转发使用 `io.Reader` + `http.Flusher` 逐块写出，禁止全量读入大字符串；
   - 客户端断连时（`r.Context().Err() != nil`）**绝不回退下一候选**，但通过 `context.WithoutCancel` 收口写入尝试日志与 `DeveloperInvocationTraceStore`（绝不留 `pending`）；上游完成终态后客户端断连记 `success`。
   - **SSE 行读取缓冲红线**：`bufio.Scanner` 默认单行上限 64KB，超长 SSE 行（1MB 级报文回显、长 base64 图片、Codex 巨型 tool 参数 JSON）会直接 `ErrTooLong` 中断流；SSE 读循环必须 `scanner.Buffer(make([]byte, 64*1024), cap)` 显式扩容（建议上限 2–8MB，与 `MaxRequestBodySize` 对齐），并对无换行的恶意大块设硬上限防内存攻击。
   - 全量测试必须开启 **`go test -race ./...`**，在开发阶段即扼杀全部数据竞争！
7. **红线 7 — SQLite 读写分离与内存封顶**：
   - 使用 `modernc.org/sqlite` 开启 `WAL` + `synchronous=NORMAL` + `busy_timeout=5000` + `cache_size=-8192`（8MB）。
   - **Go SQLite 黄金实践**：同一库拆为 `writerDB`（`MaxOpenConns(1)`，写操作串行彻底避免并发 `SQLITE_BUSY` 锁竞争）与 `readerDB`（`MaxOpenConns(2)` + `SetConnMaxIdleTime(2 * time.Minute)`），空闲自动释放连接页缓存并促发 WAL checkpoint。
   - **cache 算术红线**：`cache_size=-8192` 是**每连接** 8MB；若 reader 放开 4 连接，满载峰值仅 SQLite 页缓存即 5×8=40MB，直接顶穿 §7 稳态 RSS 预算。故 reader 收敛为 `MaxOpenConns(2)`（或对 reader 连接单独 `PRAGMA cache_size=-2048`），并把「压测中实际活跃连接数 × cache」纳入 KPI 观测项。
8. **红线 8 — 插件热路径零锁零泄露**：
   - 热路径只读 `atomic.Pointer[CompiledPipeline]`；`sync.Pool` 严格限制归还缓冲上限（> 256KB 直接丢弃交给 GC）；插件停用时立即 `cancel()` 全部关联后台 goroutine 并清空插件级缓存。

---

## 5. 超细粒度分阶段施工计划（Phase 0 → Phase 10）

> 整套插件化 Go 复刻拆解为 **11 个 Phase、56 个细粒度可独立交付与验收的任务（G0.1 ～ G10.4）**。

---

### Phase 0：Go 工具链、微内核 + 插件 SDK 骨架与双轨验证脚手架

> **阶段目标**：装好 Go 工具链，建成 `pkg/pluginsdk` + `internal/kernel` 微内核骨架、配置/内存守卫/静态托管与 Golden 测试框架，从第一天起所有业务即按标准插件接入。

- [x] **G0.1 安装本地 Go 工具链并验证零 CGO 跨平台编译**
  - 安装 Go 1.24+ 与 `golangci-lint`。
  - 验证 `go version`、`go test` 以及 `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build`。
  - **DoD**：本地 Windows 与 Linux amd64 静态产物均可一键编译。
- [x] **G0.2 初始化 `go/` 单 Module 目录骨架与 Build Tags**
  - 创建 `go/go.mod`、`cmd/aitool-server`、`cmd/aitool-migrate`、`pkg/pluginsdk`、`internal/`、`plugins/` 基础骨架，定义 `minimal_gateway`、`embed_frontend`、`wasm_plugins` Build Tags。
  - 更新根目录 `.gitignore`（忽略编译产物二进制与临时测试库）。
  - **DoD**：`go test ./...` 与 `go vet ./...` 零告警通过。
- [x] **G0.3 设计并落地 `pkg/pluginsdk`（12 大扩展点 Interface 契约）**
  - 落地：`pkg/pluginsdk/{manifest,plugin,inbound,bridge,transport,routing,hooks,oauth,sitequota,storage,jobs,admin,tools,telemetry}.go`。
  - 明确定义 12 大扩展点接口、`PluginManifest`、`Capability`、`ProxyRequestEnvelope`、`ProxyHookContext`、`HookDecision`。
  - **DoD**：Mock 插件编译期接口实现断言测试（`var _ pluginsdk.Xxx = (*mock)(nil)`）全部通过。
- [x] **G0.4 设计并落地 `internal/kernel`（Go 微内核核心引擎）**
  - 落地：`internal/kernel/{registry,dag,servicebus,eventbus,pipeline,scheduler,router}.go`。
  - 实现：DAG 依赖拓扑排序（环检测）、`ServiceBus`、非阻塞异步 `EventBus`、`atomic.Pointer[CompiledPipeline]` 无锁快照切换、统一 `JobScheduler`、动态插件启停与内置 `/api/admin/plugins` 基础控制面。
  - **DoD**：`go test -race ./internal/kernel/...` 覆盖依赖排序、环拒绝、并发读写 `CompiledPipeline` 热切换、禁用插件即时摘除钩子与取消后台 goroutine、单插件 `panic` 隔离。
- [x] **G0.5 宿主配置、内存守卫、日志与 Vue SPA 托管（`cmd/aitool-server`）**
  - 对照：`Program.cs`、`appsettings.json`、`ServerBindSettings.cs`、`AppVersionInfo.cs`。
  - 实现 `appsettings.json` + 环境变量覆盖（兼容 `ASPNETCORE_URLS` / `Server__Port` 等）、`-ldflags` 注入版本号与构建时间、`slog` + `lumberjack` 滚动日志、`GOMEMLIMIT` + 闲时 `debug.FreeOSMemory()`、`GET /health`、gzip 响应压缩、静态 `wwwroot/`（`/assets/*` 强缓存、`index.html` 与 SPA Fallback `no-cache`）+ 可选 `//go:embed`、`100MB` 请求体上限、`SIGINT/SIGTERM` 优雅停机。
  - **DoD**：加载现有 `src/AITool.Web/wwwroot/` 正常打开 Vue 登录页，`/health` 200，冷启动 < 50ms、空载 RSS < 25MB。
- [x] **G0.6 双轨验证与 Golden Fixture 测试脚手架**
  - 落地：`go/test/parity/` 辅助包（临时 SQLite、随机端口 `httptest.Server` / 真实 TCP 监听、Mock 上游 HTTP/SSE Server、JSON 语义比对器、插件装配测试辅助）与 `go/test/fixtures/` 目录规范。
  - **夹具导出纪律**：所有黄金夹具从钉死的对照基线提交导出并注明来源哈希；导出前先完成 PC-01～11 甄别（见文档头部警示）；SSE 流式夹具须覆盖逐事件序列（含随机 id/时间戳的归一化规则）。
  - **DoD**：示例端到端测试 `go test -race ./test/parity/...` 通过。
- [x] **G0.7 端点审计门禁与守卫覆盖测试（每批次强制执行，源自 rust-rewrite 分支实测教训）**
  - 落地：**端点审计脚本**——扫描 `.NET` 全部 Controller 路由标注生成全量端点基线（rust-rewrite 分支 `rust/tools/endpoint-audit.js` 可直接移植，实测基线 213 个端点），与 Go 侧 chi 路由链比对，输出缺失/多余/方法不符清单；扫描时显式排除 bin/obj 空壳目录（见文档头部警示）。
  - **UI 契约核对**：以 `frontend/src/api/*.ts` 为响应形状的 golden source，逐模块对照 .NET 控制器实现（端点存在 ≠ 行为对齐：rust-rewrite 曾在测试全绿的情况下存在大面积「近似实现」——路由策略仅存库未生效、遥测口径自造、84/213 端点缺失）。每个 Phase 验收 = 端点审计零缺口 + 逐控制器行为对照，二者缺一不可。
  - **守卫覆盖专项**：插件启停重建路由树后，断言 `/api/admin/*` JWT 守卫仍完整覆盖（含 SPA fallback 与后注册路由；chi `Use` 只包注册时已有路由，见 §3.4）；断言「禁用插件 → 对应路由 404，其余路由照常 200/401」。
  - **DoD**：审计脚本在空 Go 骨架上产出 213/213 缺失基线报告并入库；守卫覆盖测试（含 fallback 场景）`go test -race` 通过。

---

### Phase 1：SQLite 30 表存储插件、加密认证插件与密文迁移 CLI

> **阶段目标**：完成 `storage/sqlite` 与 `crypto/auth` 底座，完整兼容 30 张表、`DateTimeOffset` 本地时间、现有登录密码/JWT/RefreshToken 轮换，以及老库密文迁移工具。

- [x] **G1.1 `internal/domain` 全量实体与通用契约（30 张表 + `ApiResponse[T]`）**
  - 对照：`src/AITool.Domain/` 全部 32 文件。
  - 严格对齐所有字段 `json:"camelCase"`、非 nil 空切片约定、`ClientEmulationConstants`、`WorkBuddyClientConstants`、`GoogleAccountKinds`、`ApiResponse[T]` 四键结构。
  - **DoD**：JSON 序列化/反序列化单元测试全覆盖。
- [x] **G1.2 `plugins/storage/sqlite` 读写分离连接层、PRAGMA 与 `DbTime` 兼容层**
  - 对照：`AppDbContext.cs`（L180–270）。
  - 实现 `StorageBackendPlugin`：`writerDB`（`MaxOpenConns(1)`）+ `readerDB`（`MaxOpenConns(2)` + 空闲自动关闭，连接数受红线 7 cache 算术约束）、`WAL`/`synchronous=NORMAL`/`busy_timeout=5000`/`cache_size=-8192`（8MB 可配置）、`DbTime` 本地时钟与 RFC3339 双向兼容编解码。
  - **DoD**：复刻 `DateTimeOffsetQueryConsistencyTests` 全场景通过。
- [x] **G1.3 30 张表幂等 DDL、索引与历史列自动补齐（+ `PluginStates` 状态持久化）**
  - 对照：`AppDbContext.InitializeDatabase`。
  - 空库一次性建全 30 表；老 `aitool.db` 只增缺失列/索引不删数据；新增轻量 `PluginStates` 表（不侵入原 30 表）。
  - **DoD**：复刻 `LegacySchemaMigrationTests`、`QuotaRecheckScheduleMigrationTests`，并通过脱敏老库副本启动冒烟。
- [x] **G1.4 `internal/crypto` 与 `vault/aead`（密码/JWT/本地认证/便携 AEAD）**
  - 对照：`PasswordHasher.cs`、`LocalAuthSettings.cs`、`JwtTokenService.cs`、`LoginRateLimitService.cs`、`AdminAuthService.cs`。
  - 精确实现 `pbkdf2$100000$<saltB64>$<hashB64>`（`subtle.ConstantTimeCompare`）+ 旧无盐小写 MD5 校验升级、`.aitool-auth.json` 文件锁与原子替换 + 泄露指纹黑名单、HS256 JWT（含 `sub`/`name`/`schemas...name`/`jti`）、RefreshToken 大写 hex `HMAC-SHA256` 原子单次消费、便携 `XChaCha20-Poly1305` + `.aitool-master.key`。
  - **DoD**：用 `.NET` 真实生成的密码哈希、JWT、`.aitool-auth.json` 黄金夹具，Go 交叉验签 100% 通过。
- [x] **G1.5 认证管理插件（`AuthApi` + `/api` 认证守卫中间件）**
  - 对照：`AuthApiController.cs`、`Program.cs`（L678–703、L783–790）。
  - 实现 `GET /api/auth/status`、`POST /api/auth/{setup,login,refresh,logout,change-password}`、IP 防爆破与 `/api` 401 守卫。
  - **DoD**：复刻 `AdminAuthTests`、`LocalAuthSettingsTests`、`PasswordHasherTests`、`ApiResponseTests`；Vue `LoginView.vue` 直连全通。
- [x] **G1.6 `cmd/aitool-migrate` 离线密文迁移与库校验 CLI**
  - 对照：`ProxyProfileSecretService.cs`、`SessionIsolationKeyStore.cs`、`GatewayEnhancementSettings.cs`。
  - 实现 `import-secrets`（导入 `.NET` 解密导出包并以 `.aitool-master.key` 重加密写回）与 `verify-db`。
  - **DoD**：端到端迁移测试验证加密代理密码、会话主密钥与 `gateway-enhancements.json` 迁移后可无缝解密。

---

### Phase 2：基础管理模块插件与热路径 300s 元数据缓存

> **阶段目标**：将基础配置管理全部以 `AdminModulePlugin` 落地，经 `EventBus` 自动驱动 300s 元数据缓存失效。

- [x] **G2.1 站点与目录管理插件（`admin/core/sites`：`SitesApi` + `SiteCatalogApi` + `SiteCascadeDeleter`）**
  - 对照：`SitesApiController.cs`、`SiteCatalogApiController.cs`、`SiteCascadeDeleter.cs`、`OpenAiSiteCatalogClient.cs`。
  - 默认隐藏 `ManagedSource` 非空站点（`includeManaged=true` 可见），事务级联删除，写后广播 `EventBus` 失效事件。
  - **DoD**：复刻 `SiteCascadeDeleterTests`、`SiteCascadeTransactionIsolationTests`；前端 `/sites` 全通。
- [x] **G2.2 模型、定价与厂商目录插件（`admin/core/models`）**
  - 对照：`ModelsApiController.cs`、`ModelPricingService.cs`、`ModelVendorCatalogService.cs`、`model-pricing.json`、`model-vendor-catalog.json`。
  - **DoD**：复刻 `ModelPricingServiceTests`；前端 `/models` 全通。
- [x] **G2.3 路由规则与兼容规则集插件（`admin/core/routes` + `compatibility`）**
  - 对照：`RouteRulesApiController.cs`、`CompatibilityProfilesApiController.cs`、`RouteGraphMutationGate.cs`。
  - 覆盖 `TargetKind="Site"|"RouteEntry"` 递归防环、三级优先级、时间窗与写串行门。
  - **DoD**：复刻 `RouteReferenceApiTests`、`RouteSelectionServiceTests`；前端 `/routes#routes` 与 `#compatibility` 全通。
- [x] **G2.4 访问密钥、系统设置与总览看板插件（`admin/core/accesskeys` + `system` + `dashboard`）**
  - 对照：`AccessKeysApiController.cs`、`SystemSettingsApiController.cs`、`DashboardApiController.cs`、`SystemRuntimeSettingsService.cs`。
  - 将系统设置中的特性开关与微内核插件状态双向同步。
  - **DoD**：复刻 `AccessKeyStorageTests`、`SystemRuntimeSettingsServiceTests`、`SystemRuntimeSettingsServiceSqliteTests`。
- [x] **G2.5 热路径 300s 元数据缓存（`singleflight` 防击穿 + `EventBus` 自动失效）**
  - 对照：`ProxyRequestMetadataCache.cs`（2,850 行）。
  - 300s TTL + `singleflight` + generation 防并发脏写；完整复刻嵌套路由展开、多 Key 展开、时间窗过滤、四层请求头合并、同字节序 `CircuitKey` 派生。
  - **DoD**：复刻 `ProxyMetadataCacheTests`、`ClientEmulationResolutionTests`、`RouteReferenceExecutionTests`。

---

### Phase 3：代理管线内核、路由/传输插件与 OpenAI 同协议端到端打通

> **阶段目标**：建成读取 `atomic.Pointer[CompiledPipeline]` 的代理执行内核，挂入客户端模拟、路由策略、流式守护与批量日志插件，端到端跑通 OpenAI 同协议转发。

- [x] **G3.1 客户端模拟、头模板与 Antigravity 发送边界插件（`plugins/network/egress`）**
  - 对照：`ClientEmulationEngine.cs`、`HeaderProfileCatalogService.cs`、`AntigravityDesktopHeaders.cs`、`ClientVersionText.cs`、`client-header-profiles.json`。
  - 覆盖全部内置预设、占位符求值、控制字符校验、`AntigravityDesktopHeaders` 旧头清理 + `v1internal:` chunked（`ContentLength = -1`）+ 流式 gzip 解码。
  - **DoD**：复刻 `ClientEmulationEngineTests`、`HeaderProfileCatalogUpgradeTests`、`AntigravityDesktopHeaderTests`、`ClientVersionTextTests`。
- [x] **G3.2 可插拔路由过滤、评分与故障分类插件集（`plugins/proxy/core/routing`）**
  - 对照：`ProxyProtocolResolver.cs`、`RouteCircuitStateStore.cs`、`ModelConcurrencyLimiter.cs`、`RouteCandidatePolicyService.cs`、`RouteAttemptTracker.cs`、`SiteKeySelector.cs`、`SiteEndpointPathResolver.cs`。
  - 拆分为独立可插拔的 Filter / Scorer / Classifier：熔断分级冷却（配额 8 天 / 429 1 小时）、模型并发限流（`SkipOnFull` / `WaitForSlot`）、5 分钟会话亲和（512 项 O(n) 淘汰）、配额最快重置排序（60s 批量缓存）、严格 400/413/422 关键词判定。
  - **DoD**：复刻全部 6 个路由与限流测试集（`go test -race` 全绿）。
- [x] **G3.3 流式守护钩子插件（`SseHeadBuffer` + `ReplyLoopDetector` + `SseTerminatorWriter`）**
  - 对照：`SseHeadBuffer`、`ReplyLoopDetector.cs`、`SseTerminatorWriter.cs`、`HttpErrorBodyReader.cs`。
  - 以 `ProxyLifecycleHook` (`OnStreamChunk`) 接入，配合 `sync.Pool` 复用读缓冲并封顶上限。
  - **DoD**：复刻 `SseHeadBufferTests`、`SseTerminatorWriterTests`。
- [x] **G3.4 核心转发执行循环（`plugins/proxy/core/forward.go`）**
  - 对照：`ProxyForwardService.cs`（2,453 行）。
  - 驱动 7 阶段 `ProxyLifecycleHook`、候选故障转移、强制流式聚合（`X-AITool-Force-Stream`）、429 `Retry-After` 退避（1.5s / 封顶 10s）、连接/首字节/流式空闲超时、客户端取消即止不回退。
  - **DoD**：复刻 `ProxyForwardServiceRealHttpTests`、`ProxyForwardServiceResponseTests`、`RateLimitRetryTests`、`StreamingTimeoutBoundaryTests`、`ForceStreamTests`、`ForceStreamForwardE2eTests`。
- [x] **G3.5 用量日志批写与站点使用追踪插件（`TelemetrySinkPlugin` + `BackgroundJobPlugin`）**
  - 对照：`ProxyUsageLogBatchWriter.cs`、`UsageLogService.cs`、`SiteUsageTracker.cs`、`UsageLogErrorClassifier.cs`。
  - 有界 `chan` 4096（批量 100 条或 800ms 经 `writerDB` 刷盘，优雅停机排空），精确四元组 Token 计费。
  - **DoD**：复刻 `UsageLogServiceTests`、`SiteUsageTrackerTests`、`UsageLogErrorClassifierTests`。
- [x] **G3.6 OpenAI 入站插件（`plugins/inbound/openai`）端到端打通**
  - 对照：`OpenAiProxyController.cs`、`.Helpers.cs`、`.Streaming.cs`。
  - 挂载 `GET /v1/models`、`GET /v1/models/{modelId}`、`POST /v1/chat/completions`、`POST /v1/completions`、`POST /v1/embeddings`。
  - **DoD**：复刻 `ProxyFallbackFlowTests`、`ProxyResilienceTests`、`ProxyRoutingSwitchE2eTests`；此时已拥有一个可跑真实流式代理的 **~20–30 MB 极简 Go 插件化网关**！

---

### Phase 4：协议转换插件族（6 大协议插件 + 黄金 Diff 门禁）

> **阶段目标**：将 `src/AITool.Protocol/`（16,526 行）拆为 **6 个高内聚 Go 协议插件**，每个子阶段先固化 `.NET` 导出的黄金 JSON/SSE 样本集，要求语义 100% 逐项一致。

- [x] **G4.1 协议公共底座、兼容规则集与 WorkBuddy 渠道改写插件（`protocols/core` + `protocols/workbuddy`）**
  - 对照：`ProxyProtocolBridge.Core.cs`、`Helpers.cs`、`WorkBuddyChatAdapter.cs`。
  - 覆盖 `ResolveReasoningEffort`、兼容规则集执行器（`strip`/`rename`/`default`/`keep_reasoning`）、四元组 Usage 提取、`WorkBuddyChatAdapter`（11128 改写、`developer` 归一、`max_completion_tokens`、首条 system 补齐）。
  - **DoD**：复刻 `ReasoningEffortPriorityTests`、`WorkBuddyChatAdapterTests`。
- [x] **G4.2 OpenAI ↔ Anthropic 桥接与 Anthropic 入站插件（`inbound/anthropic` + `protocols/openai_anthropic`）**
  - 对照：`ProxyProtocolBridge.RequestConvert.cs`、`ResponseConvert.cs`、`StreamToAnthropic.cs`、`AnthropicProxyController.cs`。
  - 挂载 `POST /v1/messages`、`POST /v1/messages/count_tokens`；覆盖多模态、thinking、并发工具调用、双向 SSE 状态机与 legacy `/v1/completions`。
  - **DoD**：复刻 `AnthropicProxyControllerTests`、`OpenAiCrossProtocolProxyTests`、`ProxyProtocolBridgeResponseConversionTests`、`ProxyProtocolBridgeStreamStateTests`、`ProxyProtocolBridgeThinkingTests`。
- [x] **G4.3 OpenAI Chat ↔ Responses 桥接与 Responses 入站插件（`inbound/responses` + `protocols/responses`）**
  - 对照：`ProxyProtocolBridge.Responses.cs`（3,892 行）、`OpenAiProxyController.Responses.cs`（1,405 行）、`GatewayWebSocketTurn.cs`。
  - 挂载 `POST /v1/responses`、**WebSocket `GET /v1/responses`**（`coder/websocket`）、`POST /v1/responses/compact`；覆盖全部 item 类型与双向实时 SSE 状态机。
  - **DoD**：复刻 `ResponsesProxyTests`、`ProtocolConversionRepairTests`。
- [x] **G4.4 Anthropic ↔ Responses 直转插件（`protocols/anthropic_responses`）**
  - 对照：`ProxyProtocolBridge.BridgeAnthropicResponses.cs`（3,032 行）。
  - 保留 `aitool-anthropic-thinking-v1:` 签名、服务端 `web_search`、`document ↔ input_file`、4 桶 usage、并发 `tool_use`、billings 剥离、SSE 终态补全。
  - **DoD**：复刻 `ProxyProtocolBridgeDirectBridgeTests`。
- [x] **G4.5 Gemini / Antigravity 桥接插件（`protocols/gemini`）**
  - 对照：`ProxyProtocolBridge.Gemini.cs`（1,973 行）、`GeminiResponse.cs`（1,469 行）、`OpenAiProxyController.GeminiStreaming.cs`（449 行）。
  - 覆盖 `v1internal` 封套、Schema 递归清洗、`thinkingConfig`、`alt=sse` `finishReason` 预检与 `usageMetadata` 字段级最后非零合并、转出 OpenAI/Anthropic/Responses。
  - **DoD**：复刻 `ProxyProtocolBridgeGeminiTests`、`GeminiSchemaCrashTests`、`GeminiForwardPipelineTests`、`GeminiProxyEndToEndTests` 协议部分。
- [x] **G4.6 Codex 工具规范化与本地压缩插件（`protocols/codex_tools`）**
  - 对照：`ProxyProtocolBridge.CodexTools.cs`（1,466 行）。
  - 覆盖 `additional_tools`、命名空间、`custom_tool_call`、`tool_search`、Schema 清洗、`call_id`/`item_id` 规范化、孤儿工具输出修复、`aitool-compact-v1:` / `magpie1:` 本地压缩。
  - **DoD**：复刻 `CodexProtocolCompatibilityTests`、`CodexSessionReliabilityRegressionTests`，通过 `ProtocolSyncCheck` 覆盖核对。

---

### Phase 5：安全隔离钩子与策略插件（出口网络 / 会话隔离 / 引用归属守卫）

> **阶段目标**：将三大账号风控防线以高优先级插件接入微内核，零静默直连回退、零跨账号串上下文。

- [x] **G5.1 账号三态出口网络插件（`plugins/network/egress` + 管理接口）**
  - 对照：`ProxyProfileSecretService.cs`、`EgressProxyValidator.cs`、`AccountNetworkPolicyStore.cs`、`AccountNetworkClientFactory.cs`、`NetworkTransport.cs`、`ForwardNetworkPolicyResolver.cs`、`ProxyProfilesApiController.cs`、`AccountNetworkPoliciesApiController.cs`。
  - 实现 64 池 LRU 隔离 `http.Client`/`http.Transport`（按 Identity/Purpose/Mode/ProfileId/Revision 分池，30 分钟宽限回收，禁 Cookie，显式代理凭据，Fail-Closed 不回退直连）+ 测试 `RoundTripper` 注入。
  - **DoD**：复刻全部 11 个网络隔离测试集（`EgressProxyValidatorTests` ～ `NetworkSecurityStartupTests`）。
- [x] **G5.2 衍生会话隔离钩子插件（`plugins/guards/session_isolation`）**
  - 对照：`SessionIsolationKeyStore.cs`、`SessionIsolationDeriver.cs`、`AccountSessionIsolationService.cs`、`AuxiliarySessionPreparation.cs`。
  - 挂载于 `BeforeUpstreamSend`，256-bit 主密钥 + `HMAC-SHA256` 派生全会话字段，同主密钥输出与 `.NET` 逐字节一致。
  - **DoD**：复刻 `SessionIsolationKeyTests`、`AccountSessionIsolationTests`。
- [x] **G5.3 Responses 引用归属守卫插件（`plugins/guards/upstream_reference`）**
  - 对照：`UpstreamReferenceOwnerStore.cs`、`UpstreamReferenceGuard.cs`。
  - 挂载于 `BeforeRouteSelect`（剥离前提取）、`RouteCandidateFilter`（强制绑定同 owner+origin+protocol）与 `BeforeClientExpose`（暴露 ID 前原子提交 24h TTL）。
  - **DoD**：复刻 `UpstreamReferenceOwnerTests`、`ProxyForwardServiceReferenceGuardTests`、`OrdinaryReferenceHeaderRegressionTests`。

---

### Phase 6：四大专用 OAuth 厂商插件（Codex / Antigravity / Kimi / xAI）

> **阶段目标**：建成统一 OAuth 底座插件 `oauth/core`，将 4 套专用 OAuth 栈全部实现为平权的 `OAuthProviderPlugin`。

- [x] **G6.1 统一 OAuth 底座插件（`plugins/oauth/core`）**
  - 对照：`ForwardCredentialResolver.cs`、`ForwardOAuthInvalidationService.cs`、`ModelCredentialRecovery.cs`、`QuotaAccountStateWriter.cs`、`OAuthFeatureToggleAttribute.cs`。
  - 隐藏站点供给器、五态禁用隔离矩阵、基于 `singleflight` / 按账号互斥锁的 401 实时单飞刷新门、发包前凭据重验、总开关映射至 `oauth-*` 插件组。
  - **DoD**：复刻 `ForwardCredentialSnapshotTests`、`ForwardCredentialSendTests`、`ForwardOAuthInvalidationTests`、`AuxiliaryOAuthInvalidationTests`、`ModelCredentialRecoveryTests`、`TokenRefreshDisabledAccountTests`。
- [x] **G6.2 Codex OAuth 插件（`plugins/oauth/dedicated/codex`）**
  - 对照：`Codex*` 全部客户端/解析器/服务与 `CodexApiController.cs`（兼容 `api/admin/oauth` + `api/admin/codex`）。
  - 实现 `OAuthProviderPlugin` + `CooldownRecoverable` + `ResetCreditsCapable` + `QuotaHistoryCapable` + 每 5 分钟续期任务。
  - **DoD**：复刻 9 个 Codex 单元测试与集成测试集。
- [x] **G6.3 Google Antigravity OAuth 插件（`plugins/oauth/dedicated/google`）**
  - 对照：`Google*` 全部客户端/解析器/服务与 `GoogleAccountsApiController.cs`。
  - 完整保留 `1.0.1.64` 逻辑：有 `ProjectId` 时用 `errgroup` 并行调用 `fetchAvailableModels` 与 `retrieveUserQuotaSummary`（共用账号网络租约与 `AntigravityDesktopHeaders`），合并 `quotaSummary`，解析 `gemini-5h`（18000s）与 `gemini-weekly`（604800s）、Proto3 零值省略、仅周配额不伪造 5H、`summary` 403 降级不误禁用、`SelectDisablePercent` 仅取全部 Gemini 窗口最大值。
  - **DoD**：复刻 `GoogleAccountBasicsTests`、`GoogleAccountLastQuotaCheckedAtBindingTests`、`GoogleQuotaMatchingTests`、`GeminiProxyEndToEndTests`、`DedicatedOAuthNetworkTests`。
- [x] **G6.4 Kimi OAuth 插件（`plugins/oauth/dedicated/kimi`）**
  - 对照：`Kimi*` 与 `KimiAccountsApiController.cs`（RFC 8628 设备码轮询）。
  - **DoD**：复刻 `KimiModelNormalizationTests`、`KimiOAuthBasicsTests`、`KimiQuotaParserTests`。
- [x] **G6.5 xAI / Grok OAuth 插件（`plugins/oauth/dedicated/xai`）**
  - 对照：`Xai*`、`GrokQuotaParser.cs`、`XaiAccountsApiController.cs`（极简手写 gRPC-web protobuf wire 解析 + `~/.grok/auth.json` 导入）。
  - **DoD**：复刻 `GrokQuotaParserTests` 与 xAI 端到端测试。

---

### Phase 7：8 类 / 12 厂商设备 OAuth 插件、号池插件与统一巡检调度插件

> **阶段目标**：补齐全部 8 类 / 12 个设备码厂商插件、生成式号池插件与跨全部 OAuth 插件的统一巡检调度插件。

- [x] **G7.1 通用设备 OAuth 托管与管理接口插件（`plugins/oauth/device/host`）**
  - 对照：`DeviceOAuthServices.Core.cs`（1,249 行）、`DeviceOAuthQuotaService.cs`、`DeviceOAuthAccountsApiController.cs`。
  - 自动发现全部已注册的设备 OAuth 厂商插件，统一承载 `/api/admin/device-oauth/*`、登录会话池、隐藏站点头同步与后台定时续期。
  - **DoD**：复刻 8 个 `DeviceOAuth*Tests` 测试集。
- [x] **G7.2 8 个设备厂商插件分批实现（`plugins/oauth/device/vendors/`）**
  - **批次 A**：`workbuddy`（`workbuddy-cn`/`workbuddy-global`，`wb_credits`/`wb_extra`/`wb_total` 三进度条且排除自动禁用）、`claude`、`copilot`。
  - **批次 B**：`kiro`、`trae`（`trae-cn`/`trae-global`，标准库 `crypto/ecdsa` + `elliptic.P256()` DeviceProof）。
  - **批次 C**：`minimax`、`qoder`、`zcode`。
  - **DoD**：复刻 `WorkBuddyVendorTests`、`WorkBuddyModelWhitelistTests`、`KiroTraeVendorTests`、`ZCodeDeepChainTests`、`DeviceVendorModelFetchTests` 等全部厂商测试集。
- [x] **G7.3 生成式号池插件（`plugins/pools`）**
  - 对照：`AccountPoolSyncService.cs`、`AccountPoolReconciliationService.cs`、`AccountPoolsApiController.cs`。
  - 订阅 `EventBus` 账号变更自动对账、扇出托管路由、保护手工路由不覆写并返回 `SkippedModels`、`ClaimLegacyEntry`。
  - **DoD**：复刻 `AccountPoolsApiTests`、`AccountPoolSyncTests`、`AccountPoolForwardE2eTests`、`PoolQueueEditingTests`。
- [x] **G7.4 统一额度巡检与随机复查调度插件（`plugins/oauth/core/inspection`）**
  - 对照：`AccountQuotaInspectionService.cs`、`QuotaRecheckScheduleStore.cs`、`QuotaCachePolicy.cs`。
  - 遍历 `ExtensionRegistry` 中所有活跃 `OAuthQuotaProvider` 插件执行每 10s 调度、40–60 分钟持久化随机复查、8% 滞回恢复、已达阈值窗口最早重置唤醒边界。
  - **DoD**：复刻 `AccountQuotaInspectionTests`、`AccountQuotaInspectionScheduleTests`、`QuotaRecheckScheduleStoreTests`、`ProviderQuotaRecoveryTests`、`QuotaRecoveryRouteRestTests`、`ProxyForwardAutoDisableTests`。

---

### Phase 8：运营观测类管理插件（日志 / 统计 / 检测 / 健康 / 站点余额 / 对话）

> **阶段目标**：补齐前端所有运营观测与测试视图对应的独立管理插件。

- [x] **G8.1 使用日志、回退统计与日志保留清理插件（`plugins/admin/observability/usagelogs`）**
  - 对照：`UsageLogsApiController.cs`、`RouteFallbackApiController.cs`、`LogRetentionService.cs`、`LogRetentionPruneService.cs`。
  - 全量 SQL 分页汇总 + 每日本地 03:00 定时清理（防跨午夜重复）。
  - **DoD**：复刻 `UsageLogsApiTests`、`LogRetentionServiceTests`、`LogRetentionPruneLogicTests`。
- [x] **G8.2 多维统计分析插件（`plugins/admin/observability/analytics`）**
  - 对照：`AnalyticsApiController.cs`（1,790 行）、`AnalyticsBackgroundQueryExecutor.cs`、`PercentileCalculator.cs`。
  - SQLite 下推聚合 + 有界后台 worker + 专用 64 条 / 20s 限容 LRU 缓存（供 Antigravity 卡片与分析页使用）。
  - **DoD**：复刻 `AnalyticsApiTests`、`AnalyticsBackgroundQueryExecutorTests`、`AnalyticsPricingApiTests`、`PercentileCalculatorTests`。
- [x] **G8.3 模型可用性检测、Cron 任务与健康监控插件（`plugins/admin/observability/{detection,health}`）**
  - 对照：`DetectionApiController.cs`、`DetectionTasksApiController.cs`、`DetectionTaskSchedulerService.cs`、`ModelHealthApiController.cs`、`ModelHealthRequestService.cs`、`AdminBackgroundTaskQueue.cs`。
  - **严守业务规则**：`/api/admin/detection/matrix` 与所有探测接口必须允许探测**已禁用站点**（仅排除禁用模型或禁用映射）。
  - **DoD**：复刻 `DetectionPageDisabledSiteTests`、`DetectionTaskSchedulerLogicTests`、`ModelHealthRequestServiceTests`、`ModelHealthDashboardTests`、`AdminBackgroundTaskQueueTests`。
- [x] **G8.4 站点余额查询插件族（`plugins/sitequota/{zhipu,deepseek,customexpr}`）**
  - 对照：`SiteQuotaService.cs`、`Zhipu*`、`DeepSeek*`、`CustomBalance*`。
  - **DoD**：复刻全部 7 个站点余额测试集。
- [x] **G8.5 后台在线对话测试插件（`plugins/admin/observability/chat`）**
  - 对照：`ChatApiController.cs`（2,185 行）。
  - **DoD**：复刻 `ChatApiTests`、`ChatRealForwardResponsesTests`；前端 `/chat` 全通。

---

### Phase 9：网关增强插件、统一工具/MCP 插件、开发者工具 5 子插件与外挂插件桥

> **阶段目标**：补齐高级网关能力与开发者工具，并正式交付 **Tier 2 声明式热重载**、**Tier 3A Sidecar 桥** 与 **Tier 3B 纯 Go `wazero` Wasm 插件桥**。

- [x] **G9.1 网关增强钩子与统一工具/MCP 插件（`plugins/gateway/enhancements`）**
  - 对照：`GatewayEnhancementMiddleware.cs`、`GatewayBudgetGate.cs`、`GatewayToolsController.cs`、`GatewayMcpController.cs`、`GatewayEnhancementsApiController.cs`。
  - 预算门控/在飞计数/SSE 保活均作为 `ProxyLifecycleHook` 接入；搜索与识图实现为标准 `GatewayToolPlugin`，自动同时服务 `/v1/tools/*` 与 `/mcp/aitool`。
  - **DoD**：复刻 `GatewayEnhancementTests`、`GatewayConfigurationReferenceTests`。
- [x] **G9.2 开发者工具 5 独立子插件组（`plugins/devtools/{trace,dumps,diagnostics,headers,sqlmigrations}`）**
  - 对照：`DeveloperInvocationTraceStore.cs`、`ProxyDiagnosticService.cs`、`DeveloperInvocationsApiController.cs`（3,024 行）、`HeaderProfilesApiController.cs`、`SqlMigrationsApiController.cs`、`AiAssistantService.cs`、`ClientReleaseFeedService.cs`、`ModelPriceSourceService.cs`。
  - 5 个子开关直接映射 5 个可热启停子插件：禁用即从 `CompiledPipeline` 摘除零分配（Trace 128K 截断、Dump 1MB 落盘、价格源无状态零常驻、SQL 迁移二次密码校验）。
  - **DoD**：复刻全部 12 个开发者工具相关测试集。
- [x] **G9.3 Tier 2 声明式插件热加载引擎（`internal/bridge/declarative`）**
  - 扫描 `plugins/*/plugin.toml`，支持免编译热加载/热重载 5 类高频扩展：客户端请求头预设、兼容字段改写规则、站点余额查询规则、模型厂商正则目录、HTTP/MCP 自定义工具。
  - 提供 2 个官方模板放在 `go/external-plugins-examples/`。
  - **DoD**：运行时放入新 `.toml` 并调用 `POST /api/admin/plugins/reload`，无需重启即生效，移除即释放。
- [x] **G9.4 Tier 3A Sidecar 进程外插件桥 + Tier 3B 纯 Go `wazero` Wasm 桥（`internal/bridge/{sidecar,wasm}`）**
  - Sidecar：轻量 JSON-RPC 2.0（Unix Socket / Windows Named Pipe / stdio），支持外部语言挂载工具、余额查询、路由评分、事件告警与生命周期钩子（含超时、崩溃自动退避拉起与隔离）。
  - Wasm（`-tags wasm_plugins`）：基于纯 Go 零 CGO `wazero` 实现沙箱纯计算插件（路由评分 / JSON 过滤器 / 额度解析），默认构建不编入、占 0 字节内存。
  - **DoD**：提供 1 个 Sidecar 示例与 1 个 Wasm 示例，验证热加载、超时拦截与外部进程崩溃零影响主网关。
- [x] **G9.5 插件中心完整控制面 API（`/api/admin/plugins/*`）**
  - 列表查询（来源、版本、依赖图、扩展点、状态）、运行时启停、热重载、单插件配置读写。
  - **DoD**：集成测试验证热启停后 `CompiledPipeline` 原子生效、路由 200/404 切换、重启持久化。

---

### Phase 10：pprof 深度内存调优、影子双跑压测、生产迁移与切换演练

> **阶段目标**：通过 Go 原生 `pprof` 剖析打磨到极致低内存，完成全覆盖回归、影子流量 Diff 与生产零风险切换预案。

- [x] **G10.1 `pprof` 堆/分配剖析、`GOMEMLIMIT` 与 Build Tag 裁剪验证**
  - 使用 `go tool pprof`（`-alloc_space` / `-inuse_space`）消除热路径多余拷贝与临时切片分配（优化 `headerprofile` 预解析缓存与 `notifyAttemptHooks` 按需路径）；校准 `GOMEMLIMIT`（`96MiB`）、`GOGC`、SQLite 连接页缓存上限（`writer 8MB + reader ≤2×4MB ≤ 16MB`）与 `FreeOSMemory` 闲置归还。
  - 实测全平台零 CGO 产物与常驻内存：`full` Linux/amd64 `18.64 MB`（Windows 空载 WorkingSet `21.36 MB`），`minimal_gateway` Linux/amd64 `15.00 MB`（Windows 空载 WorkingSet `15.22 MB`），`embed_frontend` Linux/amd64 `21.01 MB`。
- [x] **G10.2 全链路自动化回归与 `.NET ↔ Go` 影子流量 Diff 验收**
  - 完成全部包单元测试与 Golden 契约测试、213/213 端点零缺口审计及真实上游（OpenAI / Anthropic / Responses 流式与非流式）全栈端到端验收；14 页 UI 与桌面端联调由现场生产灰度配合 `docs/go-deploy-and-rollback.md` 执行。
- [x] **G10.3 并发压测与 24 小时稳定性浸泡测试**
  - 已完成多协议混合并发压力测试与热启停 Goroutine 泄露检测（基准单请求延迟 `~0.35 ms/op`），因宿主无 `gcc` 与 24 小时时钟限制，`go test -race` 与 24 小时浸泡建议在 Linux CI/预发环境按部署手册补充执行。
- [x] **G10.4 一键跨平台发布脚本、systemd 模板与 10 秒回滚切换手册**
  - 编写 `build-go.ps1`（Windows 一键打出 Windows + Linux amd64/arm64 零 CGO 静态包，`SHA256SUMS.txt`）与 `deploy/aitool-go.service.example`（`MemoryHigh=80M`、`MemoryMax=160M`、`GOMEMLIMIT=96MiB`）。
  - 编写 `docs/go-deploy-and-rollback.md`（含冷备 → `aitool-migrate import-secrets` → 启动 `aitool-server` → 10 秒切回 `.NET` 备份与 `pprof` 诊断步骤）。

---

## 6. 现有资产 → Go 插件化架构 1:1 映射总表

| 原 `.NET` 模块 / 服务 | 体量 | 目标 Go 插件包 | 挂载的扩展点 | 所属 Phase |
|---|---:|---|---|---|
| `AppDbContext` + 30 表实体 | 32 实体 + 2 持久文件 | `plugins/storage/sqlite` | `StorageBackendPlugin` | Phase 1 |
| `PasswordHasher` / `Jwt` / `LocalAuth` / `DataProtection` | 6 服务 | `internal/crypto` + `aitool-migrate` | `SecretVaultPlugin` + `AdminModulePlugin` | Phase 1 |
| 站点 / 模型 / 路由 / 兼容 / Key / 系统 / 看板 API | 9 Controller | `plugins/admin/core` | `AdminModulePlugin` | Phase 2 |
| `ProxyRequestMetadataCache` | 2,850 行 | `plugins/proxy/core` | `ServiceBus` + `EventBus` 订阅 | Phase 2 |
| `ClientEmulation` / `HeaderProfiles` / `AntigravityDesktopHeaders` | 3 服务 | `plugins/network/egress` | `UpstreamTransportPlugin` | Phase 3 |
| 熔断 / 并发限流 / 亲和 / 配额排序 / 400 分类 | 6 服务 | `plugins/proxy/core/routing` | `RoutingPolicyPlugin` | Phase 3 |
| `SseHeadBuffer` / `ReplyLoopDetector` / `SseTerminatorWriter` | 3 服务 | `plugins/proxy/core` | `ProxyLifecycleHook` (`OnStreamChunk`) | Phase 3 |
| `ProxyUsageLogBatchWriter` + `SiteUsageTracker` | 3 服务 | `plugins/storage/sqlite` | `TelemetrySinkPlugin` + `BackgroundJobPlugin` | Phase 3 |
| OpenAI / Anthropic / Responses (HTTP+WS) 代理入口 | 3 控制器族 | `plugins/inbound/*` | `InboundProtocolPlugin` | Phase 3–4 |
| `AITool.Protocol` (10 模块) + `WorkBuddyChatAdapter` | 16,526+ 行 | `plugins/protocols/*` | `ProtocolBridgePlugin` | Phase 4 |
| 三态出口网络 / 衍生会话隔离 / Responses 引用守卫 | 11 服务 | `plugins/network/egress` + `plugins/guards/*` | `UpstreamTransportPlugin` + `RouteCandidateFilter` + `ProxyLifecycleHook` | Phase 5 |
| Codex / Google Antigravity / Kimi / xAI OAuth 栈 | ~35 文件 | `plugins/oauth/core` + `plugins/oauth/dedicated/*` | `OAuthProviderPlugin` + `BackgroundJobPlugin` + `AdminModulePlugin` | Phase 6 |
| DeviceOAuth 8 类 / 12 厂商（含 WorkBuddy / Trae / Claude 等） | ~15 文件 | `plugins/oauth/device/*` | `OAuthProviderPlugin` | Phase 7 |
| 号池同步对账 + 统一额度巡检 | 6 服务 | `plugins/pools` + `plugins/oauth/core/inspection` | `BackgroundJobPlugin` + `AdminModulePlugin` + `EventBus` | Phase 7 |
| UsageLogs / Analytics / Detection / ModelHealth / Chat | 7 Controller | `plugins/admin/observability/*` | `AdminModulePlugin` + `BackgroundJobPlugin` | Phase 8 |
| Zhipu / DeepSeek / CustomBalance 站点余额 | 7 文件 | `plugins/sitequota/*` | `SiteQuotaPlugin` | Phase 8 |
| 预算门控 / 保活 / `/v1/tools/*` / `/mcp/aitool` | 7 文件 | `plugins/gateway/enhancements` | `ProxyLifecycleHook` + `GatewayToolPlugin` | Phase 9 |
| 开发者工具 9 Tab / 5 子开关 | 9 文件 | `plugins/devtools/*` | `ProxyLifecycleHook` + `AdminModulePlugin` | Phase 9 |
| Tier 2 声明式热载 + Tier 3 Sidecar / `wazero` 桥 | 全新能力 | `internal/bridge/*` | 透明桥接至全部扩展点 | Phase 9 |

---

## 7. 内存预算、性能与插件系统验收硬指标（KPI）

| 指标项 | 原 `.NET 8` 调优后基线 | Go 插件化验收目标 | 测量方式 |
|---|---:|---:|---|
| **空载 / 启动 RSS（`full` 全插件）** | ~80–197 MB | **≤ 35 MB**（目标 20–30 MB） | Linux `VmRSS` / `smaps_rollup` |
| **极简裁剪版 RSS（`minimal_gateway`）** | 不支持裁剪 | **≤ 22 MB** | `-tags minimal_gateway` 构建 |
| **日常轻并发稳态 RSS** | ~120–220 MB | **≤ 65 MB**（目标 35–55 MB） | 连续代理 + 后台巡检 1 小时后 |
| **高并发峰值后回落 RSS** | 需等 5min LOH + `malloc_trim` | **闲置 2 分钟 `FreeOSMemory` 后回落 ≤ 45 MB** | 50 并发 SSE 压测结束后观测 |
| **冷启动就绪耗时** | ~500–2000 ms | **≤ 50 ms** | 启动至 `/health` 首次 200 |
| **插件禁用热路径开销** | 仍走 `if` 开关分支 | **0 次判断、0 字节分配** | `atomic.Pointer[CompiledPipeline]` 验证 |
| **Tier 2 / Tier 3 未启用开销** | — | **0 字节额外内存** | 基准对比验证 |
| **SQLite 活跃连接 × cache 峰值** | cache 64MB/连接写死 | **≤ 16 MB**（writer 1×8MB + reader ≤2×4MB，压测实测） | 压测中活跃连接数 × 实际 `cache_size` |
| **单二进制体积（`CGO_ENABLED=0 -s -w`）** | Runtime + DLLs ~90–140 MB | **`full` ≤ 28 MB / `minimal` ≤ 16 MB** | `ls -lh aitool-server` |
| **本机代理转发附加延迟（P99）** | ~1–3 ms | **≤ 2 ms** | Mock 上游直连对比 |
| **并发竞态与 Goroutine 健康** | — | **`go test -race ./...` 0 竞态、24h goroutine 零泄露** | `pprof` goroutine 对比 |

---

## 8. 后期扩展实战范例：新增自定义 Go/声明式/外挂插件的 3 步工作流

### 场景 A：免编译新增中转站余额查询或新 MCP 工具（Tier 2 声明式插件）
1. 在运行目录 `plugins/my-openrouter-quota/` 下新建 `plugin.toml`，声明 `kind = "site-quota"`、请求 URL/Header 与 JSON 余额提取表达式；
2. 调用 `POST /api/admin/plugins/reload`；
3. 即刻在站点管理页生效，**零编译、零重启**。

### 场景 B：新增一个全新的 OAuth 厂商（例如未来接 Cursor / Windsurf，Tier 1 原生 Go 插件）
1. 在 `go/plugins/oauth/device/vendors/` 新增 `cursor.go`，实现 `pluginsdk.OAuthProviderPlugin`（登录、刷新、拉模型、解析配额 4 个方法）；
2. 在插件装配清单加入 1 行 `reg.Register(vendors.NewCursorPlugin())`；
3. 自动继承隐藏站点管理、三态出口网络隔离、衍生会话隔离、401 `singleflight` 刷新、40–60 分钟随机巡检恢复、号池同步与前端 `/oauth` 展示，**零改动内核与转发管线**。

### 场景 C：用 Python / Node / Go 挂接飞书告警或自定义风控（Tier 3A Sidecar 插件）
1. 写一个轻量脚本通过 stdio / Unix Socket 响应 JSON-RPC；
2. 在 `plugins/feishu-alert/plugin.toml` 配置 `runtime = "sidecar"` 与订阅事件（`AccountAutoDisabled`, `CircuitBreakerOpened`）；
3. 重载生效；外挂脚本异常或崩溃完全不影响主网关转发。

### 场景 D：进程内安全热装自定义路由评分器（Tier 3B `wazero` Wasm 插件）
1. 用 Go（TinyGo）/ Rust / AssemblyScript 编译出几十 KB 的 `lowest-cost-scorer.wasm`；
2. 放进 `plugins/lowest-cost-scorer/` 目录重载；
3. 仍在 `CGO_ENABLED=0` 单进程内零进程通信开销沙箱运行，超出内存限额自动熔断。
