# Google 账号托管（Antigravity）

把 Google 账号的 Antigravity 订阅接入 AITool 代理链路。移植自 [gcli2api](https://github.com/su-kaka/gcli2api)（`reference-projects/gcli2api`），与 Codex 账号托管（见 [codex.md](codex.md)）共用「隐藏 Site 复用」方案。

> 历史说明：早期版本支持 GeminiCLI（cloudcode-pa.googleapis.com）接入方式，现已下线。存量数据中的 `AccountKind='GeminiCli'` 行、`ClientEmulation='GeminiCli'` 映射值均由应用层 `GoogleAccountKinds.Normalize` / `ClientEmulationConstants.Normalize` 归一化为 Antigravity；旧 GeminiCLI refresh_token 无法用 Antigravity 客户端凭据刷新，相关账号需重新登录。

## 总体架构

```
Google 账号登录 / 导入凭证
        │ GoogleAccountsApiController (api/admin/google-accounts)
        ▼
GoogleAccountProvisioner ──► GoogleAccount（GoogleAccounts 表）
        │                        │
        │                        └─ LinkedSiteId ──► 隐藏 Site（ProtocolType=Gemini, ManagedSource=Google）
        │                                            └─ SiteModelMapping ×N（模型映射）
        ▼
转发链路（OpenAI / Anthropic / Responses 客户端）
        │ ProxyProtocolResolver：Gemini 站点对三种客户端协议统一桥接到 "Gemini"
        ▼
ProxyProtocolBridge（Gemini 桥）──► daily-cloudcode-pa v1internal 端点
```

## 接入方式（AccountKind）

| | Antigravity |
|---|---|
| 上游端点 | `https://daily-cloudcode-pa.googleapis.com` |
| 客户端身份 | OAuth 托管站点与模型拉取默认使用 **Google Antigravity CLI**（`Antigravity` 档案）；同时也保留 **Antigravity Desktop**（`AntigravityDesktop` 档案）供在路由/模型/站点中显式手动选择（显式选中 `AntigravityDesktop` 时不会被强覆写为 CLI UA） |
| OAuth scope | cloud-platform + userinfo + cclog + experimentsandconfigs（5 个） |
| project 来源 | loadCodeAssist → cloudaicompanionProject（含 onboardUser 轮询回退） |
| 模型清单 | 动态 `v1internal:fetchAvailableModels`（含 claude-sonnet-4-6-thinking 与 gemini 分层别名补齐） |
| 额度查询 | fetchAvailableModels → 按前缀聚合为两个额度桶：`claude`/`gpt-oss*` 一桶、`gemini*` 一桶（其余模型的 quotaInfo 为上游噪声）；桶内取最大已用，自动禁用/恢复**只看 Gemini 桶** |
| 额外元信息 | 订阅 tier（free/pro/ultra）+ 积分（availableCredits） |

常量定义：`src/AITool.Application/Google/GoogleAccountKinds.cs`（`Normalize` 把任意历史值归一为 Antigravity）。

## 登录流程（粘贴回调 URL，同 Codex）

1. `POST start-oauth {kind}` → `GoogleOAuthClient.CreateSession()`（state，10 分钟有效）+ `BuildAuthorizeUrl`（`access_type=offline` + `prompt=consent` 保证签发 refresh_token；回跳地址固定 `http://localhost:17891`，Google 桌面客户端允许任意本地回环端口——浏览器显示"无法访问"属正常，地址栏携带 code/state）。
2. 用户在浏览器完成授权后复制地址栏 URL。
3. `POST complete-oauth {kind, callbackUrl}` → 校验 state → `ExchangeCodeAsync` → 探测元信息（邮箱 userinfo / loadCodeAssist 取项目与 tier）→ `ProvisionFromTokensAsync` 建账号。

凭证导入：`POST import-credential?kind=Antigravity`（gcli2api 凭证 JSON，需含 `refresh_token`；导入即用 refresh_token 换新 access_token）。

## 协议桥（AITool.Protocol）

- **请求**：`ProxyProtocolBridge.Gemini.cs`。Anthropic / OpenAI 客户端直转 Gemini 内层 GenerateContent；Responses 客户端先经既有 Responses→Anthropic 直转桥再转 Gemini。产出 `{model, project, request}` 封套（`WrapGeminiUpstreamBody`），project 取自路由目标的 `GoogleProjectId`（由 `ProxyRequestMetadataCache` 从 GoogleAccounts 注入）。
- **规范化**（`NormalizeGeminiInner`，位于 `go/plugins/protocols/gemini/`）：safetySettings 全类 BLOCK_NONE（flash-lite 用 5 类精简表）、thinkingConfig 归一（gemini-3/4 用 thinkingLevel，2.5 用 thinkingBudget）、part 清理（空 part 剔除 / text 非 string 转字符串，保留纯空白有效增量分片）。
- **Antigravity CLI 防风控封套**（`go/plugins/protocols/gemini/wrap.go`）：为规避上游风控，统一写入 `maxOutputTokens=262144` 并剥离采样参数（`temperature`/`topP`/`topK` 等），替换为官方 `systemInstruction` 并将原系统指令与用户输入按 `<USER_REQUEST>` 包装，注入 `sessionId`、UUID `trajectory_id`、`labels`、toolConfig 默认 `VALIDATED` 与 `requestId`（`agent/{uuid}/{ms}/{trajectory}/1`），剥离 safetySettings/stopSequences/presencePenalty/frequencyPenalty 及 opus/sonnet 末尾 model 预填充消息；经过兼容规则与会话隔离改写后仍严格维持顶层 JSON 键序 `project → requestId → model → userAgent → requestType → request`。同时支持 `ManagedSource=Google` 的自定义反代域名站点（不再仅依赖硬编码 `daily-cloudcode-pa` 域名触发封套与探活）。
- **thoughtSignature**：请求侧 functionCall 部件带官方跳过校验占位符 `skip_thought_signature_validator`（中转/换号后真实签名不可信）；响应侧过滤该占位符产生的 `...` 文本部件。
- **响应**：`ProxyProtocolBridge.GeminiResponse.cs`。Gemini → Anthropic（非流式 + SSE 状态机，thinking/text/tool_use 块与签名切块）、Gemini → OpenAI（非流式 + 流式 chunk）、Responses 客户端经 Anthropic 桥链转。usage 口径：input = promptTokenCount − cachedContentTokenCount（新输入）、cached = cachedContentTokenCount、output = candidatesTokenCount + thoughtsTokenCount（思考 token 计费）；流式块若只携带部分 usage 字段，会沿用前一块已知分量。
- **思考等级强覆盖（受保护功能）**：`ApplyGeminiThinkingEffort` 在 Gemini 目标以 thinkingConfig 表达（low→1024 / medium→8192 / high→16000 / xhigh·max→24576·32768；gemini-3 转 thinkingLevel），覆盖客户端 thinking/reasoning_effort 原值。

## Web 层接入点

- **TargetPath**：Gemini 上游不走 `SiteEndpointPathResolver`，由控制器按流式选择 `/v1internal:streamGenerateContent?alt=sse` 或 `/v1internal:generateContent`（`ResolveGeminiTargetPath`）。鉴权为 Bearer（`ProxyForwardService.BuildRequestMessage` 的非 Anthropic 分支）。
- **请求头**：OAuth Antigravity 托管站点与模型拉取默认使用 `Antigravity` CLI Header Profile；若用户在站点/模型/映射中显式选择 `AntigravityDesktop`，则会保留 `AntigravityDesktop` 身份而不被强覆写为 CLI UA；401 重试按实时档案重新生成头。档案不可覆盖 OAuth Authorization 或 `Host` / Content-Length / Transfer-Encoding 等传输字段；只通告 gzip 编码并仅解压 Google gzip 响应；清空或删除 Accept-Encoding 后不再主动通告压缩。
- **流式桥**：`OpenAiProxyController.GeminiStreaming.cs`（Gemini→OpenAI、Gemini→Responses、Gemini→Responses-WebSocket）与 `AnthropicProxyController.ForwardGeminiStreamAsAnthropicAsync`。Gemini 流无 [DONE]/message_stop 标记：candidates[0].finishReason 出现即视为正常完成（`ProxyForwardService` 流式解析与各桥的状态机均按此判定）。
- **401 实时刷新**：`GoogleCredentialRefreshService`（同 Codex 模式，`CreateCredentialRefreshCallback` 按 ManagedSource 分派）。
- **后台刷新**：`GoogleTokenRefreshService` 覆盖全部 Google 账号（access_token 约 1 小时有效：扫描 5 分钟 / 提前 10 分钟 / 同账号最小间隔 5 分钟 / invalid_grant 退避 30 分钟；历史 GeminiCli 行同样按 Antigravity 凭据刷新，失败即进入退避）。
- **使用中兜底**：代理上游返回 401 时由 `GoogleCredentialRefreshService` 按隐藏站点 single-flight 刷新，并同步账号与隐藏站点；普通临时刷新失败不会阻塞后台循环，`invalid_grant` 按 30 分钟退避，避免短暂网络故障直接导致账号永久失效。
- **额度**：`GoogleAccountQuotaService : IAccountQuotaProvider`（ProviderKey=`google`，自动纳入通用巡检、自动禁用阈值与 OAuth 总开关）。`GoogleQuotaParser` 把 fetchAvailableModels 按前缀聚合为两个额度桶（`claude`/`gpt-oss*` → Claude/GPT-OSS 桶，`gemini*` → Gemini 桶，其余模型的 quotaInfo 为上游噪声直接忽略）；自动禁用/恢复覆写 `SelectDisablePercent` **只看 Gemini 桶**（Claude/GPT-OSS 桶耗尽不禁用账号），卡片与巡检页展示两桶剩余进度条。
- **调试聊天页**：`ChatApiController` 对 Gemini 目标走同一协议桥（非流式 + 流式），SSE 块先转 OpenAI chunk 再复用既有解析。

## 数据与缓存

- `GoogleAccounts` 表（`Domain/Google/GoogleAccount.cs`，CodeFirst 自动建表/补列，`AccountKind` 默认 `Antigravity`）。账号去重键：(AccountKind, Email)。
- `ProxyRequestMetadataCache`：`GetGoogleAccountsAsync`（30s 兜底缓存 + Clone，管理写入显式失效）、`InvalidateGoogleAccounts`（同时失效路由缓存，因路由目标携带 GoogleProjectId）。
- 站点管理页对 `ManagedSource=Google` 的隐藏 Site 与 Codex 一致自动过滤（删除保护同样生效）。

## 前端

- `frontend/src/views/OAuthView.vue`「账号额度」tab 统一展示 Codex 与 Google 账号（卡片带厂商标签：Codex / Antigravity，Google 卡片额外显示订阅等级、积分与项目 ID）；默认显示全部账号，也可按厂商筛选。所有卡片操作（刷新额度/启停/编辑/拉取模型/删除）按厂商分派对应 API。重置 credits 与凭证导出仅 Codex 可用。
- 头部「＋ OAuth 登录」与「上传凭证」为厂商下拉：选择 Codex / Antigravity 后进入对应流程（OAuth 弹窗按厂商展示回调地址提示；Google 凭证导入仅支持粘贴含 refresh_token 的 gcli2api JSON）。
- 模型拉取弹窗展示远端 slug 与友好名称；已有映射按当前状态回显勾选，若账号当前没有任何已启用映射则默认全选本次拉取结果。Codex 保持“仅导入勾选项”语义（弹窗提示文案按厂商区分：Codex 提示只增语义并给出模型库站点映射停用入口）；Google 按本次完整模型清单同步，未勾选的既有映射会禁用，允许通过全不选清理该账号的路由模型。聊天页优先展示远端 slug，并在名称不同时附带友好名供排查。
- API 模块：`frontend/src/api/oauth.ts`（`listGoogleAccounts` / `startGoogleOAuth` / `completeGoogleOAuth` / `importGoogleCredential` / `refreshGoogleQuota` / `toggleGoogleAccount` / `deleteGoogleAccount` / `updateGoogleAccount` / `fetchGoogleModels` / `importSelectedGoogleModels`）。

## 测试

- `tests/AITool.IntegrationTests/Proxy/ProxyProtocolBridgeGeminiTests.cs`（26 个）：请求三方向转换、封套/CLI 封套、思考覆盖（含 gemini-3 等级表达）、响应块/usage/stop_reason 映射、SSE 状态机（签名切块/跨块工具索引/收尾幂等）、空内容兜底、schema $ref/allOf 清理、usage 提取口径与部分 usage 跨块保留。
- `tests/AITool.ApplicationTests/Google/GoogleAccountBasicsTests.cs`（16 个）：kinds 常量与归一化、Antigravity 端点/scope、授权 URL 构造（offline/consent/state/scope）、额度解析（remainingFraction→两桶聚合、无数据返回 null）、协议解析器 Gemini 分支与历史行为回归、Antigravity 模型拉取的 slug 与友好名解析。
- `tests/AITool.ApplicationTests/Proxy/ProxyForwardServiceResponseTests.cs` 覆盖 Gemini `usage: null` 回退到 `response.usageMetadata`、字符串/null 数值容错；`tests/AITool.IntegrationTests/Chat/ChatApiTests.cs` 覆盖 Antigravity 最后一块 SSE 携带 usage 时聊天结果与 usage log 的 token 统计；`tests/AITool.IntegrationTests/Google/GoogleQuotaMatchingTests.cs` 覆盖额度两桶聚合（前缀归类、桶内最大已用、重置时间透出、噪声模型忽略）。

## Desktop 请求头与版本更新（2026-11-21）

- 调试工具「请求头模板库」新增 `AntigravityDesktop`，既有 catalog 自动补齐；不会覆盖用户编辑过的 CLI 档案。
- 默认档案只有 User-Agent、Content-Type、Accept-Encoding。Bearer 由本次操作账号提供，不保存抓包报告中的 token 或本地 sidecar/CSRF 凭据。HTTP 协商和分帧仍由客户端处理，本次不宣称复刻 TLS/HTTP2 指纹。
- `AntigravityDesktopHeaders` 每次操作读取启用档案；缺失/禁用/非法 JSON 退回 Desktop 默认身份。模型/路由缓存不缓存 Google 档案自定义头，删除档案头后不会被旧缓存重新带回；显式额外业务头仍保留，但账号身份头以实时档案为准。User-Agent/Content-Type 缺失时仍使用必需的 Desktop/JSON 兜底；Accept-Encoding 和其他可选头以档案内容为准。
- Desktop 的官方版本源是 `https://antigravity.google/docs/changelog`（`rel-hub-*`）；CLI 的官方版本源是 `https://antigravity.google/docs/changelog?tab=cli`（`rel-cli-*`）。不混用导航、SDK 或正文中出现的其他版本。识别失败明确报错，不回退 AI 记忆。更新 UA 仅替换产品版本，`cl` 构建号不会自动推算。
- 自动化验证：`AntigravityDesktopHeaderTests` 覆盖档案编辑、字段删除、账号 token 不串用、同步/流式/gzip 模型调用、账号状态、401 后重读、非法配置与压缩协商；`DedicatedOAuthNetworkTests` 使用 recording transport 验证生产网络绑定工厂拉模型/额度仍读取相同档案及账号策略；`HeaderProfilesApiTests` 和 `HeaderProfileCatalogUpgradeTests` 验证目录可见性与存量补齐；`AntigravityReleaseFeedTests` 验证 App/CLI 发布条目隔离。
- 公网核实仅获取官方 changelog 页面，并核对 App/CLI 发布条目结构；上述账号与模型调用测试使用本地录制式假 HTTP，不消耗真实账号额度，也不代表已完成 Google 实网推理验收。代码构建/自动化通过不等于运行中的服务已部署，部署状态应单独确认。

## 独立 CLI 请求头

- 「Google Antigravity CLI」保留档案 Key `Antigravity`。默认头对齐 agy 1.5.14 抓包：`User-Agent: antigravity/cli/1.5.14 (aidev_client; os_type=windows; arch=amd64; cl=1026970498; auth_method=consumer)`、`Content-Type: application/json`、`Accept-Encoding: gzip`。缺失或原样保留 1.1.20 默认头的未编辑内置档案会升级；已有自定义头/版本、档案 ID 和启用状态保留。
- 以 CLI 身份转发时可读取 gzip JSON 或 SSE；显式将 `Accept-Encoding` 置空可停止通告。认证仍由站点的实际凭据提供，Host、Content-Length、Transfer-Encoding 由 HTTP 客户端处理，不复制个人凭据、安装/会话 ID。`requestId` 是请求体字段，不加入默认头。
- CLI 预设与 `AntigravityDesktop` 独立，不改变 OAuth 账号使用 Desktop 的规则。「AI 查最新版」按 CLI 官方日志确认版本，只建议向上更新，不因日志尚未列出已抓到的版本而降级，也不推算 `cl`。

## 与 gcli2api 的取舍

- 不移植：假流式/抗截断模型名前缀（`假流式/`、`流式抗截断/`）、多凭证轮换重试（AITool 用路由多站点 + 熔断 + fallback 表达）、`stream2nostream` 配置、`enabledCreditTypes`（默认关闭）、MongoDB/PostgreSQL 存储、GeminiCLI 接入方式（上游演进后已随 gcli2api 一并移除）。
- 保留核心语义：Antigravity 防风控 CLI 封套（含固定顶层键序、官方 `systemInstruction` + `<USER_REQUEST>` 包装、`maxOutputTokens=262144` 与采样参数剥离）、`ManagedSource=Google` 反代域名兼容、thoughtSignature 跳过校验占位符、usage 三段口径、额度两桶聚合。

## 审计修复

安全配置、首次初始化令牌、AccessKey 明文下线和流式超时行为有兼容性变化，发布前请阅读 [审计复核与升级步骤](antigravity-audit-remediation.md)。
