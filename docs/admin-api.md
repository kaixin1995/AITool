# API 端点全表

> 本文是 [README.md](../README.md) 的 API 速查篇。代理端点（`/v1/*`、`/health`）使用 AccessKey 自校验；管理端点（`/api/*`）使用 JWT Bearer（`/api/admin/*` 由 `Program.cs` 内联中间件强制认证，未登录 401 JSON；`/api/auth/*` 登录前可访问）。
> 统一响应包装：`{success, message, data, errorCode}`（`Web/Contracts/ApiResponse.cs`，`ApiResponse.Ok/Fail`）。

---

## 1. 代理端点（面向客户端）

| 方法 | 路由 | 认证 | 说明 |
|------|------|------|------|
| POST | `/v1/chat/completions` | `Authorization: Bearer {AccessKey}` | OpenAI Chat 主入口（流式/非流式、跨协议桥接、故障转移） |
| POST | `/v1/completions` | Bearer | Legacy Completions（内部转 Chat 复用主链路） |
| POST | `/v1/embeddings` | Bearer | Embeddings（禁流式，仅 OpenAI 协议路由） |
| POST | `/v1/responses` | Bearer | Responses API（HTTP 模式） |
| GET | `/v1/responses` | Bearer | Responses API（WebSocket 模式） |
| POST | `/v1/responses/compact` | Bearer | Codex 远程压缩（Responses 主链路 + 上游专用 responses/compact 端点；Codex 目标删除 stream 字段） |
| GET | `/v1/models` | Bearer | 模型列表（按 `x-api-key`/`anthropic-version` 头自动切 OpenAI/Anthropic 格式；按 AccessKey 路由限定过滤） |
| GET | `/v1/models/{modelId}` | Bearer | 模型详情（403 `model_not_found` / `route_forbidden`） |
| POST | `/v1/messages` | `x-api-key: {AccessKey}`（Bearer 回退） | Anthropic Messages 主入口 |
| POST | `/v1/messages/count_tokens` | x-api-key | 本地 token 估算（不调上游） |
| GET | `/health` | 无 | `{status:"ok"}` |

> 代理端点支持 `X-AITool-Source` 头显式指定来源标识（否则按 User-Agent 识别 claude-code/codex/open-code/zcode/deepseek-harness），写入使用日志 `Source` 字段。

---

## 2. 认证 `api/auth`（`go/plugins/auth`）

| 方法 | 端点 | 认证 | 说明 |
|------|------|------|------|
| GET | `/status` | 匿名（带 Bearer 时识别登录态） | 返回 `{hasPassword, isAuthenticated, captchaRequired, version, buildTime, features}`；`captchaRequired` 按客户端 IP 动态判定 |
| GET | `/captcha` | 匿名（受 IP 防爆破限流） | 生成栅格化 PNG 图形验证码 `{captchaId, imageDataUrl}`（一次性校验，不含任何明文 `<text>`，防重放与直接源码解析） |
| POST | `/login` | 匿名 | 密码登录，签发 access + refresh token。**前两次失败免验证码；同一 IP 连续两次密码错误后 `captchaRequired` 置为 `true` 并持续强制校验验证码直至登录成功**；连续失败 5 次锁定 15 分钟 |
| POST | `/refresh` | 匿名 | refresh token 换新 access（轮换语义，旧 token 失效） |
| POST | `/logout` | 匿名 | 登出（吊销 refresh token） |
| POST | `/setup` | 匿名（仅首次） | 首次设置管理密码（≥6 位） |
| POST | `/change-password` | **JWT Bearer（须已登录）** | 修改管理密码（接入防爆破限流）：请求体 `{currentPassword, newPassword, confirmPassword}`；校验当前密码、新密码 ≥6 位、确认一致且与原密码不同，保存 PBKDF2 哈希，**吊销全部既有 Refresh Token** 后签发新令牌对 |

## 3. 仪表盘 `api/admin/dashboard`

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/stats` | 首页统计卡（站点/模型/路由/密钥/检测任务数） |

## 4. 站点管理 `api/admin/sites`（SitesApiController）

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/` | 站点列表（Codex 隐藏站点过滤） |
| GET | `/{id}` | 站点详情 |
| POST | `/` | 创建站点 |
| PUT | `/{id}` | 更新站点 |
| POST | `/{id}/toggle` | 启停 |
| DELETE | `/{id}` | 删除（`SiteCascadeDeleter` 级联清理映射/规则） |
| POST | `/bulk-delete` | 批量删除 |
| GET | `/export` | 导出站点 JSON（含完整 keys） |
| POST | `/import` | 导入（JSON 数组或 TSV） |
| GET/POST/PUT/DELETE | `/{id}/keys...` | 站点多 Key CRUD + toggle（L236-358） |
| GET | `/quota/overview` | 站点额度总览（纯落库缓存，不打上游；仅返回可查站点——智谱 GLM / DeepSeek） |
| POST | `/{id}/quota/refresh` | 刷新该站全部密钥额度（站内密钥并发查询、逐密钥落库；禁用密钥同样查询） |

## 5. 站点模型目录 `api/admin/site-catalog`（SiteCatalogApiController）

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/fetch-models/{siteId}` | 拉取单站模型列表 |
| POST | `/fetch-all-models` | 一键拉取全部站点（异步 taskId） |
| GET | `/fetch-all-progress/{taskId}` | 批量拉取进度 |
| POST | `/import-selected` | 勾选导入模型库 |

## 6. 模型库 `api/admin/models`（ModelsApiController）

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/` | 模型列表（含映射与状态） |
| POST | `/` | 创建模型 |
| GET | `/{id}` | 详情 |
| PUT | `/{id}` | 更新（含 OverrideReasoningEffort / CompatibilityProfileId） |
| POST | `/{id}/toggle` | 启停 |
| DELETE | `/{id}` | 删除 |
| POST | `/clear-all` | 清空全部模型及关联数据 |
| GET | `/vendor-catalog` | 厂商目录（图标/匹配规则） |
| PUT | `/vendor-catalog` | 保存厂商目录 |
| GET | `/pricing` | 模型价格表（本地 model-pricing.json；含 usdToCny 汇率与峰谷配置；首次访问从模板初始化） |
| PUT | `/pricing` | 保存价格表（校验+写文件+立即刷新计价缓存；保存后统计/日志金额实时更新） |
| POST | `/{id}/mappings` | 新增站点映射 |
| DELETE | `/{id}/mappings/{mappingId}` | 删除映射 |
| PUT | `/mappings/{mappingId}/concurrency` | 更新映射最大并发 |

## 7. 路由规则 `api/admin/route-rules`（RouteRulesApiController）

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/entries` | 路由入口列表 |
| POST | `/entries` | 创建入口 |
| POST | `/entries/delete` | 删除入口 |
| GET | `/site-instances` | 候选站点实例列表（搜索用） |
| GET | `/models` | 有映射的模型列表 |
| GET | `/discover-sites?modelName=` | 自动发现拥有该模型的站点 |
| GET | `/list?modelName=` | 入口下的规则列表（按优先级） |
| POST | `/save` | 批量保存 `{externalModelName, rules}`（删除重建，含时间规则） |
| POST | `/toggle/{ruleId}` | 启停规则 |
| POST | `/delete/{ruleId}` | 删除规则 |

## 8. 兼容规则集 `api/admin/compatibility-profiles`

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/` | 规则集列表 |
| GET | `/{id}` | 详情（含 RulesJson 原文） |
| POST | `/` | 新建 |
| PUT | `/{id}` | 更新 |
| POST | `/{id}/toggle` | 启停 |
| DELETE | `/{id}` | 删除（引用模型自动解绑） |

## 9. 访问密钥 `api/admin/access-keys`

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/` | 列表 |
| GET | `/{keyId}/plain` | 读取明文（复制完整密钥） |
| POST | `/create` | 创建（`sk-` + 32 位 hex，SHA256 存储） |
| POST | `/toggle/{keyId}` | 启停 |
| POST | `/delete/{keyId}` | 删除 |
| POST | `/update-routes/{keyId}` | 更新允许的路由入口集合（AllowedRouteNames） |

## 10. 模型检测 `api/admin/detection` 与 `api/admin/detection-tasks`

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/detection/matrix` | 检测矩阵（模型 × 站点映射状态） |
| POST | `/detection/probe/{mappingId}` | 单点探测 |
| POST | `/detection/probe-model/{modelId}` | 按模型探测（异步 taskId） |
| POST | `/detection/probe-all` | 全量探测（异步） |
| GET | `/detection/progress/{taskId}` | 增量进度（LastReportedCount） |
| GET | `/detection-tasks` | 定时任务列表（含执行历史） |
| POST | `/detection-tasks` | 创建（名称 + Cron + 可选模型） |
| POST | `/detection-tasks/{id}/toggle` | 启停（重注册 Hangfire） |
| POST | `/detection-tasks/{id}/execute` | 立即执行 |
| DELETE | `/detection-tasks/{id}` | 删除 |

## 11. 模型健康 `api/admin/model-health` 与 路由回退 `api/admin/route-fallback`

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/model-health?range=1d/7d/30d` | 健康面板（成功率/时间线） |
| POST | `/model-health/{modelId}/monitor` | 添加监控模型 |
| DELETE | `/model-health/{modelId}/monitor` | 移除监控 |
| GET | `/route-fallback/list` | 回退事件分页（从 UsageLog 按 RequestId 还原，样本近 5000 条） |
| GET | `/route-fallback/summary` | 回退汇总统计 |

## 12. 对话测试 `api/admin/chat`

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/models` | 可对话模型列表（含可用站点数） |
| GET | `/targets` | 全部站点目标（同站点多 Key 去重） |
| GET | `/models/{modelId}/targets` | 指定模型目标 |
| POST | `/send` | 非流式发送（含故障转移，不触发熔断） |
| POST | `/send-stream` | SSE 流式（命名事件 token/reasoning/meta/done/error；meta 含 attempts 明细） |

## 13. 使用日志 `api/admin/usage-logs`

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/filters` | 筛选下拉（站点/密钥/来源） |
| GET | `/list` | 分页查询（DB 层过滤，PageSize 1-100；支持时间/站点/密钥/来源/状态/模型模糊） |
| GET | `/request-detail/{requestId}` | 同一请求的全部尝试 |
| GET | `/summary` | 汇总统计 |

## 14. 统计分析 `api/admin/analytics`

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/options` | 筛选项 |
| GET | `/dashboard` | 可视化数据（重查询走 `AnalyticsBackgroundQueryExecutor` 后台队列，Pending/QueueFull 时 202 语义 + retryAfterMs） |

## 15. 系统设置 `api/admin/system`

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/settings` | 读取运行时设置 |
| PUT | `/settings` | 更新（边界钳制 + 缓存失效 + 熔断参数更新 + Codex 总开关联动） |
| POST | `/clear-usage-logs?clearAll=` | 按来源/时间范围清空（或全部清空） |
| GET | `/tls` | 读取单端口 HTTP/HTTPS 二选一配置、固定监听端口、当前面板入口地址（`entryUrl`）与证书摘要（SAN 域名、到期天数、最近热加载时间） |
| PUT | `/tls` | 在当前固定启动端口上切换 HTTP / HTTPS 模式或更新域名绑定（落盘 `server-tls.json` 权限 `0600`；HTTP/HTTPS 二选一不并存，证书校验失败自动回滚） |
| POST | `/tls/reload-cert` | 立即触发一次证书文件热重载（不中断现有连接） |

## 16. 开发者工具 `api/admin/developer/invocations`（需 DeveloperFeaturesEnabled）

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/init` | 计数 + 默认参数（defaultBaseUrl/defaultAccessKey）+ 可调试模型 |
| GET | `/list?page=&pageSize=` | 追踪记录列表（本地磁盘缓存 `cache/traces/` 保留最近 200 条/2 小时/256MB 配额，列表最多展示前 100 条） |
| GET | `/{traceId}?summarize=` | 单次调用全链路详情（summarize 精简长文本） |
| GET | `/concurrency` | 当前模型并发快照（近 6h） |
| GET | `/circuit-breaker` | 熔断状态全量（站点+模型维度） |
| POST | `/circuit-breaker/{circuitKey}/reset` | 解除单条熔断 |
| POST | `/circuit-breaker/reset-all` | 解除全部熔断 |
| POST | `/protocol-diagnostics` | **离线协议诊断**（不调上游/不用密钥/不写记录；请求体 `ProtocolDiagnosticsRequest`：Direction/SourceProtocol/TargetProtocol/Streaming/ModelName/Payload/EventName/OverrideReasoningEffort/三元 token/InputTokens/CachedTokens/OutputTokens/试运行 Rules；返回 conversionPath、chain(mode/stages/eventMappings)、fieldMappings、missingFields、inputSummary、RulesApplied） |

> 诊断功能细节见 [debug-tools.md](debug-tools.md)。

## 16.1 请求头模板库 `api/admin/developer/header-profiles`（`go/plugins/devtools/headers`）

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/` | 列出全部请求头方案（11 套内置 + 用户自定义） |
| GET | `/{id}` | 单个方案详情 |
| POST | `/` | 新建自定义方案（校验 JSON 与防 CR/LF 头注入） |
| PUT | `/{id}` | 更新方案 |
| DELETE | `/{id}` | 删除自定义方案（内置方案不可删除） |
| POST | `/reset-builtins` | 重置内置方案为默认值（保留用户自定义方案） |
| POST | `/preview` | 占位符实时求值预览（`${guid}` / `${nanoid:N}` / `${timestamp_ms}` 等） |
| POST | `/{id}/ai-latest-version` | 查询客户端最新版本并生成建议头 diff（支持官方源：GitHub Releases、npm、Antigravity、`workbuddy.cn` 与 `workbuddy.ai` 更新日志；**允许灰度版 `[灰度中]` / 测试版 / beta / alpha / rc / preview 升级**） |

> 后台另运行每日本地时间 **03:00** 的非阻塞自动升级任务，静默检查已启用模板并自动更新版本号（详见 [debug-tools.md](debug-tools.md)）。

## 17. SQL 迁移 `api/admin/sql-migrations`（需 DeveloperFeaturesEnabled，关闭时整体 404）

| 方法 | 端点 | 说明 |
|------|------|------|
| GET | `/` | 列出 `sql-migrations/` 目录脚本 + 执行历史（含 64KB 预览） |
| POST | `/{fileName}/execute` | 执行或试运行。请求体仅 `{password, dryRun}`（**不接收 SQL 文本**）；密码确认 + 事务回滚 + 全量审计 |

> 详见 [debug-tools.md](debug-tools.md)。

## 18. OAuth 账号 `api/admin/oauth`（类级 OAuth 功能开关，关闭时 404；旧 `api/admin/codex` 兼容保留）

| 方法 | 端点 | 说明 |
|------|------|------|
| POST | `/start-oauth` | 生成 OAuth/PKCE 授权 URL |
| POST | `/complete-oauth` | 粘贴回调 URL 完成 token 交换并建账号 |
| POST | `/import-credential` | 导入 CPA 格式凭证 JSON |
| GET | `/accounts` | 账号列表（含额度窗口） |
| POST | `/accounts/{id}/refresh-quota` | 主动刷新额度 |
| POST | `/accounts/{id}/reset-quota` | 重置额度快照；返回 `completed`，未完成时附 `unconfirmedStep` 和 `coolingCleared`。`completed=false` 表示本地落盘超时后未能确认完成，需重试 |
| POST | `/accounts/{id}/toggle` | 启停 |
| PUT | `/accounts/{id}` | 编辑（改名/换 refresh_token） |
| DELETE | `/accounts/{id}` | 删除（级联清理隐藏站点） |
| POST | `/accounts/{id}/refresh-token` | 手动刷新 access_token |
| GET | `/accounts/{id}/fetch-models` | 拉取账号可用模型 |
| POST | `/accounts/{id}/import-selected-models` | 导入勾选模型 |
| POST | `/accounts/batch-apply-models` | 批量应用模型到同套餐全部账号（组内拉一次、应用到全组；逐账号结果，单账号失败不中断） |
| POST | `/inspection/run?force=` | 手动巡检（巡检开关关闭时 404） |
| GET | `/inspection/status` / `/inspection/last-run` / `/inspection/logs` | 巡检状态/上次结果/日志 |
| GET | `/accounts/{id}/reset-credits` | 查询剩余重置 credits |
| POST | `/accounts/{id}/consume-reset-credit` | 消耗一张 credit 执行真实重置 |
| POST | `/accounts/export-credentials` | 导出账号凭证（codex_credential_*.json） |

> Codex 体系详见 [codex.md](codex.md)。

### 通用设备 OAuth 厂商目录

`GET /api/admin/device-oauth/vendors` 返回厂商能力，其中 `modelCatalogScope` 为 `account`（账号范围）或 `public`（公共目录）。公共目录不证明账号具有模型使用权限；Claude 使用 models.dev 公共目录。旧版后端可能不返回该字段。

## 18.1 xAI 账号 `api/admin/xai-accounts`（XaiAccountsApiController，类级 OAuth 功能开关）

SuperGrok 设备码登录与账号管理（详见 [xai-accounts.md](xai-accounts.md)），端点与 Kimi 栈（`api/admin/kimi-accounts`）同构：

| 方法 | 端点 | 说明 |
|------|------|------|
| POST | `/start-device-flow` | 发起 RFC 8628 设备码授权（OIDC Discovery 动态解析端点） |
| POST | `/poll-token` | 轮询换取 token 并自动建账号（隐藏 Site + 模型映射） |
| GET | `/accounts` | 账号列表（含额度窗口与 requiresReauth 状态） |
| POST | `/accounts/{id}/toggle` | 启停（同步隐藏站点） |
| PUT | `/accounts/{id}` | 编辑（改名 / 换 refresh_token） |
| POST | `/accounts/{id}/refresh-token` | 手动刷新 access_token（拒绝时标记需重新登录） |
| POST | `/accounts/{id}/refresh-quota` | 实时查询 grok.com 账单额度（protobuf 启发式解析）并持久化 |
| DELETE | `/accounts/{id}` | 删除（级联清理隐藏站点） |
| GET | `/accounts/{id}/fetch-models` | 拉取 api.x.ai/v1/models 模型清单 |
| POST | `/accounts/{id}/import-selected-models` | 导入勾选模型 |
| POST | `/accounts/batch-apply-models` | 批量应用模型到全部账号（组内拉一次、应用到全组；逐账号结果） |
| POST | `/import-credential` | 导入凭证 JSON（`~/.grok/auth.json` 形态或平铺 token） |

## 18.2 号池 `api/admin/account-pools`（类级 OAuth 功能开关，关闭时 404）

生成式路由总包：把多个同厂商账号打包。Codex 套餐为可选候选筛选条件，建池时不传、null 或空值表示全部套餐，允许混合；指定套餐时只纳入匹配账号。同套餐的模型权限也可能不同。
每个成员模型生成一个托管路由入口（ExternalModelName=模型名、对外名透出上游名），对外照常按模型名调用；包括混合套餐在内，池根据各成员站点的启用映射逐模型扇出，只扇出到持有该模型映射的成员。池名只是管理标签，不占用路由命名空间。
转发热路径零改动——池规则就是普通规则，池内静态顺序=InstancePriority 基线，运行时叠加
配额感知排序 / 分级冷却 / 熔断 / 会话亲和（P0 起对 OAuth 账号贯通巡检数据）。
被手工路由/其它池占用的模型名同步时跳过（结果 skippedModels 列出）；托管入口的
有效候选设置会在同步时保留，不再符合条件的池规则会被移除。删除池会清除成员行和明确标记属于该池的规则；托管入口没有剩余规则时一并删除，仍有其他规则时解除托管并保留入口及剩余规则。未标记归属的旧规则会保守保留，需人工检查清理。引用已删除入口的其他路由会保留失效引用，不会自动连接到同名新入口。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `` | 池列表（含成员摘要/托管状态） |
| GET | `/candidates?vendorKey=&planType=` | 同厂商账号候选；Codex 可选传入套餐筛选，不传则返回全部套餐 |
| POST | `` | 建池（名称为管理标签，池之间唯一，创建后不可改；路由入口按托管模型名生成；autoInclude=自动纳入，手动池传 memberAccountIds） |
| PUT | `/{id}/members` | 整体替换成员行（勾选/排序/排除；自动池用排除位控制参与） |
| POST | `/{id}/sync` · `/sync-all` | 同步单池/全部池（重生成规则，事务保护，幂等） |
| POST | `/{id}/claim-legacy-entry` | 管理员核实后显式认领旧入口及指定规则，不自动同步 |
| DELETE | `/{id}` | 删池及成员行和该池规则；无剩余规则的托管入口一并删除，否则解除托管并保留 |

### 无归属旧路由的人工恢复

旧版池规则没有归属标记，可能与手工规则完全相同，系统不会自动认领。即使升级前已排除或删除成员、仅剩单规则，管理员仍可按以下步骤恢复；不要根据规则形态猜测归属。请先备份数据库，结合旧配置、备份或其他可靠记录确认池、入口和每一条规则的来源。无法确认的规则不要认领；无法确认入口归属时整个入口都不要操作。

1. 在路由管理中检查入口与候选，或调用 `GET /api/admin/route-rules/entries` 查找 `entryId` 和未托管入口，调用 `GET /api/admin/route-rules/list?modelName=<URL编码的入口名>` 获取该入口的**全部**规则 ID、站点和配置。已删除站点会显示为「(已删除站点)」。另从池列表获取目标池 ID。注意 `skippedModels` 只列当前成员仍有映射的冲突模型；已无有效成员的旧入口需从路由列表及历史记录中查找。
2. 经核实后调用 `POST /api/admin/account-pools/{池ID}/claim-legacy-entry`，JSON 示例：`{"confirm":true,"entryId":"入口ID","observedRuleIds":["规则1ID","规则2ID"],"claimRuleIds":["规则1ID"]}`。`observedRuleIds` 必须包括当前入口下所有规则（包括手工规则）；`claimRuleIds` 只填确认属于此池的规则。未选规则保持手工归属。该接口仅允许选择未托管的同模型直连规则，不允许接管其他池；入口内有其他池规则时拒绝。规则增删会使快照失效并拒绝请求；提交前应重新检查规则配置，避免并发编辑。
3. 认领只打标，不立即修改或删除规则。再调用该池 `sync`：有效成员规则保留配置，已排除、已删除或不再持有映射的已认领规则将删除；未认领规则保留。若入口不再有符合条件的成员且没有其他规则，入口也会删除，其他入口对它的引用会失效；有其他规则时入口解除托管并保留。同步前应评估引用、记录现有配置，确认实际路由变化后再执行。之后正常同步和删池都会管理已认领规则。

## 19. Hangfire 仪表盘

`/hangfire` — Hangfire Dashboard（InMemory 存储），未登录由中间件重定向 `/login?returnUrl=...`。
