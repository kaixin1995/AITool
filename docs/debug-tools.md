# 调试工具（/developer/invocations 九页签）

Claude Code Desktop 请求头方案以实际抓取的客户端头为初始值。版本查询分别读取 Claude Code 官方更新日志、npm 和第三方 Desktop 发布目录，展示来源并由用户选择应用；Desktop 来源的平台可能与本机不同，SDK、Node、Stainless 与 beta 不能由版本号自动推断。Claude 订阅账号新导入模型默认使用该方案；旧账号首次升级时迁移未配置方案的映射。公开模型目录只使用模板的 User-Agent，不发送账号凭据。上游 Claude 订阅转发保留 Bearer 鉴权并补充 OAuth beta。

> 本文是 [README.md](../README.md) 的调试工具细节篇。入口：管理后台「监控运维 → 调试工具」（`/developer/invocations`）。
> - 前七个开发者页签需开启 `DeveloperFeaturesEnabled`（前后端双重门控，关闭时对应 API 返回 404）：调用调试（`#developerInvocationsPane`）、诊断抓包与样本（`#developerDiagnosticDumpsPane`）、客户端模拟（`#developerSimulatorPane`）、协议诊断（`#developerProtocolDiagnosticsPane`）、请求头模板库（`#developerHeaderPresetsPane`）、网络代理池（`#developerProxyProfilesPane`）、SQL 迁移（`#developerSqlMigrationsPane`）。
> - 末尾两个共享网关增强页签不受 `DeveloperFeaturesEnabled` 开关限制：网关搜索与识图（`#search-tools`）、共享 MCP（`#shared-mcp`）。
> - 原「当前模型并发数检测」「熔断监控」已迁入「模型健康」（`/model-health` 的 `#concurrency` / `#circuit-breaker`），同样受 `DeveloperFeaturesEnabled` 与后端能力双重门控。
> - **排障完整头与文件权限说明**：调用追踪（Trace）与失败诊断抓包（Dumps）面向后台管理员排障，保留完整请求头以便定位协议与鉴权问题；Dump 落盘目录权限已收紧为 `0700`、单个 Dump 文件权限为 `0600`。

---

## 1. 调用调试（invocations）

**后端**：`DeveloperInvocationTraceStore`（`src/AITool.Web/Services/DeveloperInvocationTraceStore.cs`，Singleton，内存环形缓冲）：
- `AddRequest(DeveloperInvocationTraceRequest)`（L37）→ traceId；`AddAttempt(traceId, attempt)`（L69）→ attemptId（记录 `PreparedRequestBody` 转换后请求体，排查上游 400 的关键）；`CompleteAttempt(traceId, attemptId, result)`（L106）回写状态/token/耗时
- 容量：最多 **40 条**（L16），保留 **20 分钟**（L20）自动清理；`List()`/`Get(traceId)`（深拷贝）；静态 `CaptureHeaders`/`FormatBody`（JSON 缩进）/`SummarizeBody`（长字符串值收缩为「前100…(省略N字符)后20」）

**前端**（`DeveloperInvocationsView.vue`）：概览卡（记录数/失败/等待返回）；自动刷新 5s 开关、精简显示开关（summarize 重新加载）、立即刷新；记录手风琴（状态 pill、协议、来源、请求模型→尝试模型、路径/站点/HTTP/耗时/尝试统计）；展开详情含**每段尝试卡**：转发方式（direct 直接透传 / bridge 兼容中转）、上游协议、Token 三项、转换后请求体与返回体（复制 + 「诊断」按钮）；整体请求/响应体带「诊断此请求/诊断此响应」→ 通过 `setProtocolDiagnosticsPrefill` + provide/inject 信号**一键跳转协议诊断台并预填自动执行**。

## 2. 客户端模拟（simulator，ClientSimulator.vue）

按真实代理 URL 模拟客户端（不走管理 API）。配置：代理根地址、访问密钥（自动带入 `getDeveloperInit` 的 defaultBaseUrl/defaultAccessKey）、模型 tag 可输入、测试消息。**8 个端点页签**：

`GET /v1/models` · OpenAI 聊天 `/v1/chat/completions` · Anthropic 聊天 `/v1/messages`（x-api-key + anthropic-version 头） · Responses `/v1/responses` · Completions `/v1/completions` · Embeddings · Count Tokens · Responses Compact

每页签展示请求示例 JSON（密钥脱敏）+ 响应结果（流式逐 chunk 追加、自动滚动）；AbortController 停止（`SimulatorRequestRegistry` 管理每页签请求）；协议不匹配时自动切换支持的模型；`buildModelSupportLabels` 标注 原生/兼容。

## 3. 当前模型并发数检测（concurrency）

`GET /api/admin/developer/invocations/concurrency` → `ModelConcurrencyLimiter.ListActive()/ListRecent(6h)`。进入页签自动 5s 轮询；表格列：模型名/站点/并发数徽标/最大并发（不限）/排队数；提示仅展示最近 6 小时出现过的站点模型。

## 4. 熔断监控（circuit-breaker，CircuitBreakerTab.vue）

`GET .../circuit-breaker` → `RouteCircuitStateStore.GetAllCircuitStates()`（5s 轮询、页面可见才刷）。每行：**路由入口 entryName + 上游模型 tag + 站点名**（熔断键为站点+站点Key+模型维度，合成 Guid 兜底反查归属）；状态 tag：已熔断（error，含剩余时间）/ 失败累计（warning）+ 失败次数。操作：单条解除（`POST /{circuitKey}/reset`）、全部解除（`/reset-all`，Popconfirm 确认）。

## 5. 协议诊断（protocol-diagnostics，ProtocolDiagnosticsTab.vue）

**定位**：双工作台协议诊断，支持一键切换：
1. **🤖 AI 实操自愈调试台**：结合故障现场（失败状态码/错误正文/转换后请求体）运行单轮 AI 诊断或多轮自动试探自愈，可自动提出并验证兼容规则补丁。
2. **🧪 离线协议转换诊断**：纯内存调用任意协议组合转换（`POST /api/admin/developer/invocations/protocol-diagnostics`）——不调上游、不用密钥、不写调用记录，支持请求转换（客户端→上游）与响应转换（上游→客户端）、流式/非流式、兼容规则集试运行、转换链路与事件/字段映射、缺失字段提示、JSON Diff 与 cURL 导出。

**离线模式表单与结果**：
- **表单**：方向（请求转换 / 响应转换）、源/目标协议（OpenAI Chat / Anthropic Messages / OpenAI Responses / Gemini）、流式片段 checkbox、模型名；请求方向支持加载兼容规则集试运行，响应方向支持填写 `input/cached/output` token 校验 usage 还原；payload textarea（JSON 或 SSE 片段）。
- **结果展示**：转换成功/失败元信息、conversionPath、事件数、完成标志、失败原因、**转换链路可视化（chain）**、**流式事件矩阵（eventMappings）**、缺失字段提醒（missingFields）、**字段级对比（fieldMappings）**、**转换前后 JSON diff（`JsonDiffView`）**、转换后输出（`JsonTreeView`）与**一键复制 cURL / 保存为兼容规则**。

**联动**：`takeProtocolDiagnosticsPrefill` + `resolveDiagnosticsWorkspaceForPrefill` + inject 信号，从「调用调试」页签预填跳转：
- 点击「诊断此响应」（`direction === 'response'`）自动切入「🧪 离线协议转换诊断」的响应模式并填充到离线响应框，不会覆盖或污染 AI 实操请求框；
- 点击含失败状态码或错误正文的请求预填时自动切入「🤖 AI 实操自愈调试台」；无失败上下文的纯请求转换预填默认切入「🧪 离线协议转换诊断」。

## 6. SQL 迁移（sql-migrations，SqlMigrationsTab.vue，236 行）

**用途**：执行部署机上 `sql-migrations/` 目录的手工 SQL 修复脚本（如 `docs/usage-token语义修复SQL.md` 这类历史数据修正），**不用于 Schema 变更**（建表/补列由 SqlSugar CodeFirst 自动完成）。

**后端 `SqlMigrationRunnerService`**（`src/AITool.Web/Services/SqlMigrationRunnerService.cs`，479 行，Scoped）：
- 目录：`SqlMigrations:Directory` 配置可覆盖（测试用），默认 `{ContentRootPath}/sql-migrations`（部署后由管理员手工放 .sql；目录不存在时列表返回 `directoryExists=false` 提示）
- 限制：单文件 ≤1MB（L53）、语句 ≤500 条（L58）、静态 `SemaphoreSlim(1,1)` 全局串行（L68）
- `ListScriptsAsync`（L101）：目录 .sql 清单 + `SqlMigrationExecution` 审计表汇总（预览 64KB）
- `ExecuteAsync(fileName, password, dryRun, operatorIp, ct)`（L165）：文件名防穿越校验（L173-179）→ `AdminAuthService.VerifyPassword`（失败抛异常且**不写审计**）→ `RunStatementsAsync`（L230）用 `CopyNew()` 独立连接 + **事务**逐条执行，**dryRun 完成后回滚** → `RecordAsync`（L294）写审计表（FileName/SHA256 FileHash/DryRun/Success/RowsAffected/StatementCount/DurationMs/ErrorMessage/OperatorIp）+ NLog Warning
- `SplitStatements(sql)`（L344，internal static 供测试）：分号拆分器，识别 `--`/`/* */` 注释、`''`/`""`/`[]` 转义，注释内分号不拆

**前端**：列表（状态 tag：未执行 / 最近试运行成功 / 已成功执行 N 次 / 最近执行失败；文件名/大小/hash 前 8 位/最近执行时间）；选中后内容预览（超 64KB 截断提示、超 1MB 无法预览执行）+「试运行」「执行」按钮；**执行确认弹窗**必须输入管理员密码，正式执行且已成功过 N 次时红色警告「脚本已成功执行过 N 次，请确认幂等或已备份」；结果区 tag（试运行成功（已回滚）/执行成功/执行失败（已回滚））+ 语句数/影响行数/耗时/错误信息，完成后刷新列表。

**API**：`GET /api/admin/sql-migrations`（列表）、`POST /{fileName}/execute`（请求体仅 `{Password, DryRun}`，不接收 SQL 文本）。开发者开关关闭时整体 404。

**测试**：`tests/AITool.IntegrationTests/Developer/SqlMigrationApiTests.cs`（9 用例：事务提交/回滚、密码确认、重复执行、路径穿越拒绝、试运行）。

---

## 7. 请求头模板库（`go/plugins/devtools/headers`，`HeaderProfilesTab.vue`）

**内置 11 套客户端指纹方案**（定义于 `go/internal/headerprofile/defaults.json`，运行文件 `client-header-profiles.json`；内置档案不展示冗长旧版描述文字）：

| Key | 名称 | 默认绑定的 OAuth 来源 |
|---|---|---|
| `OpenCode` | OpenCode CLI 终端 | — |
| `ClaudeCode` | Claude Code 官方命令行 | — |
| `ClaudeCodeDesktop` | Claude Code Desktop | Device OAuth `claude` |
| `CodexCli` | Codex Desktop 官方客户端 (默认) | Codex OAuth（托管站点与拉取模型默认绑定） |
| `CodexVsCode` | Codex VS Code 插件 | — |
| `ZCode` | ZCode / GLM 客户端 | Device OAuth `zcode` |
| `Antigravity` | Google Antigravity CLI | Google / Antigravity OAuth（托管站点与拉取模型默认绑定） |
| `AntigravityDesktop` | Antigravity Desktop | — |
| `Kimi` | Kimi Code CLI (Moonshot) | Kimi OAuth（托管站点与拉取模型默认绑定） |
| `WorkBuddy` | WorkBuddy 官方客户端 | Device OAuth `workbuddy-cn`（国内版） |
| `WorkBuddyGlobal` | WorkBuddy AI 国际版 | Device OAuth `workbuddy-global`（国际版） |

> OAuth 拉取模型默认绑定对应模板，且 `WorkBuddy` / `WorkBuddyGlobal` / `ZCode` / `Claude` / `Kimi` 站点级自定义头不再硬编码静态 `User-Agent`，模板升级后所有账号自动生效。

### 版本检查与每日凌晨 03:00 自动升级

- **官方发布源**（`go/plugins/devtools/headers/releasefeed.go`，进程内 30 分钟缓存）：
  - `OpenCode` / `CodexCli` / `CodexVsCode`：npm + GitHub Releases（含 prerelease tag）
  - `ClaudeCode`：npm；`ClaudeCodeDesktop`：Claude Code 官方更新日志 + npm + 第三方 Desktop 目录
  - `Kimi`：GitHub Releases；`ZCode`：`zcode.z.ai/en/changelog`
  - `Antigravity` / `AntigravityDesktop`：`antigravity.google/docs/changelog`
  - `WorkBuddy`：`https://www.workbuddy.cn/docs/workbuddy/Changelog`（专用正文提取器剔除侧边栏导航，UTF-8 rune 安全截断）
  - `WorkBuddyGlobal`：`https://www.workbuddy.ai/docs/workbuddy/Changelog`
- **允许灰度/测试版升级**（`admin.go`）：手动「AI 查最新版」与定时升级均允许灰度版（如 `[灰度中]`）、测试版、beta、alpha、rc、preview 等预发布版本升级，同步替换 `User-Agent` 版本段与独立版本头（如 `X-IDE-Version`、`x-zcode-app-version`、`X-Msh-Version`）。
- **每日凌晨 03:00 后台静默自动升级**（`go/plugins/devtools/headers/autoupdate.go`）：
  - 由插件生命周期 `Start`/`Stop` 管理的独立后台 goroutine，每天服务器本地时间 `03:00` 触发一次；
  - 带 `recover()` 防崩溃、单模板 45 秒超时、相邻模板间隔 2 秒串行处理，不持有全局锁，不阻塞主链路与代理流量；
  - 仅在官方发布源抓取成功（`feed.Success == true`）时才自动落盘更新（优先直接确定性解析最高版本号，零 AI Token 消耗；官方源抓取失败时跳过自动落盘，绝不盲信纯 AI 记忆覆盖生产模板），发现新版本后自动落盘并刷新元数据缓存。
- **端点权限门控与预览行为**（`go/plugins/devtools/headers/admin.go`）：
  - `GET /api/admin/developer/header-profiles` 保持对已登录管理员开放（不加 `DeveloperFeaturesEnabled` 404 门控），以支撑「模型库」默认下拉渲染客户端仿真方案；
  - 其余详情、写操作、重置、预览与 `ai-latest-version` 均受 `DeveloperFeaturesEnabled` 404 门控；
  - `POST /preview` 传入编辑器草稿 `headersJson` 时直接求值编辑器内容，不再把用户手动删除的内置默认头重新合并回预览结果。
