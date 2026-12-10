# 2026-11-21 Antigravity 审计复核与修复

> 2026-11-23 更新：下文当时实施的 loopback 默认监听已撤回，恢复历史默认 `0.0.0.0`，避免旧部署升级后无法从局域网访问。可显式设置 `Server:BindAddress=127.0.0.1` 限制本机访问；其他认证升级注意事项仍需核对。
>
> 2026-12 更新（Go v2.0+ 演进同步）：下文为 2026-11 `.NET` 审计基线记录；在后续提交与 Go v2.0+ 主工程中，以下三项策略已作明确调整：
> 1. **首次 `/setup` 免 `BootstrapToken`（`2561c844`）**：面向未设密码的全新实例，首次 `/setup` 直接提交新密码完成初始化并永久关闭 `/setup`（同时已修复配置命中历史泄露哈希时既无法登录又无法初始化的 400/409 死锁）。
> 2. **后台排障完整头与 Dump 权限收紧（`f145a1b5`）**：调用追踪与诊断 Dump 为满足线上协议/鉴权排障需求，保留后台管理员可见的完整请求头，并将 Dump 目录权限收紧至 `0700`、文件权限收紧至 `0600`。
> 3. **Antigravity 防风控 CLI 指纹对齐（`f3668698`）**：为规避上游风控，`go/plugins/protocols/gemini/wrap.go` 已对齐 CLI 封套策略（`maxOutputTokens=262144`、剥离采样参数、注入官方 `systemInstruction` 并用 `<USER_REQUEST>` 包装用户指令、注入 UUID `trajectory_id`、严格保持顶层键序 `project → requestId → model → userAgent → requestType → request`），同时兼容 `ManagedSource=Google` 自定义反代域名，并允许显式选用 `AntigravityDesktop` 不被强覆写为 CLI UA。

审计报告针对 `c4a1c0d` 附近并行编辑中的工作区；本次以已提交的 `68c8269` 为基线重新核查。报告中的行号、严重性判断和“官方永远如此”等推断不是协议规范。

## 本次已修复

### 凭据与管理边界

- 分发用 `appsettings.json` 不再含可用的 JWT 签名密钥和管理员密码哈希。缺失签名或匹配历史泄漏值时生成部署独立随机签名，保存在内容根目录 `.aitool-auth.json`，可用 `AuthSecurity:LocalSettingsPath` 改位置；读取失败时停止而非覆盖。签发与校验共用同一份解析结果。环境变量 `Jwt__SigningKey` 可覆盖，但必须至少 32 个 UTF-8 字节且不能使用已泄漏值。
- 历史泄漏管理员密码哈希被明确拒绝。升级运行旧配置前必须由运维设置新的 `AdminAuth__PasswordHash`（PBKDF2），或清空旧哈希后执行带部署初始化令牌的首次设置。不会自动开放一个无保护的远程重置接口，不会猜测、输出或提交新密码。
- 首次 setup 需要内容根目录 `.aitool-auth.json` 中的 `BootstrapToken`（或显式 `AuthSecurity__BootstrapToken`，至少 32 字符），通过 setup 请求体提交。令牌不通过 status 返回、不进日志、不存浏览器配置；Web/Desktop 初始化表单支持输入。单机多并发/多进程用文件锁保证仅一次成功；成功后初始化令牌清除，已有密码时拒绝 setup。单靠 loopback 不是远程来源证明，因此反向代理也不能绕过令牌。
- 本地认证文件加入 Git 忽略和发布排除，Unix 文件权限 0600。Windows 需运维限制 ACL；明文密钥文件不是硬件安全模块，必须与数据库/备份一起限制访问并安全备份。
- 新后台 refresh token 只存签名密钥作用域的 HMAC；轮换签名使旧 refresh 不可用。SQL 条件删除成功数保证跨进程最多一次消费；旧明文 refresh 记录启动清除，升级后需要重新登录。
- 新 AccessKey 明文仅创建响应显示一次，数据库只存哈希。旧 `PlainKey` 列保留 schema 但启动清空；已有客户端密钥继续按原哈希验证，ID/权限/启用状态不变。旧 `/plain` 明确返回 410，不会落到 SPA；前端移除明文回读，模拟器要求手工填写密钥。
- `/api/*` 默认要求后台认证；只有指定 HTTP 方法的 status/login/setup/refresh/logout 被放行，`/v1/*` 保持独立 AccessKey 验证。主要代理 POST 入口先验证 AccessKey，再读取大请求体。
- 历史版本默认监听所有 IPv4 地址；此前审计修复曾改为 loopback，现已撤回并恢复 `0.0.0.0`。需要限制本机访问时显式设置 `Server__BindAddress=127.0.0.1`；也可使用 Kestrel/`ASPNETCORE_URLS`。非回环 HTTP 应置于 HTTPS 反代和适当的网络访问控制后，当前代码不为现有网络自动签发证书。

### 日志与持久化

- 调用追踪在存入内存和详情返回时都使用小型头白名单。Authorization、API Key、Cookie、自定义秘密头默认 `[REDACTED]`；不再引用调用方可变字典，大小写重复头安全合并。诊断 dump 复用同一策略。
- 登录、setup、refresh 与 OAuth 凭据管理的请求正文和异常详情不进入 HTTP 异常日志。Google token 错误仅保留状态码和有限错误枚举，不传播任意上游错误正文。
- Google 后台退避表只保存重试时间，不再无用地驻留访问/刷新令牌。
- 上游所有错误正文限读取前 8KB、最长 1 秒，避免普通 4xx/5xx 巨大或挂起响应体扩大内存和等待。
- HeaderProfile 文件损坏时不再静默默认覆盖；保留原文件并报告失败。管理员配置头中的 CR/LF/NUL 会在解析/出站阶段被拒绝，不以 strip 方式悄悄改变凭据。

### 协议与流式

- Gemini 3/4 在相应模型判定中使用 `thinkingLevel`，旧 Antigravity 包装不再删掉等级并写回预算哨兵。Gemini 2.5 的预算路径保持分离。
- 不再无条件把调用者的 `maxOutputTokens` 改成 64000 或注入 `topK=64`。保留客户端显式输出限制和采样参数，只在缺失时给输出上限默认值；不会将所有模型硬设为 262144。
- Antigravity sessionId 使用 HMAC 的完整有符号 Int64，保持 client/provider/account/domain 隔离与固定字节序，不改变其他协议的 HMAC 派生格式。
- 真实流式入口在成功响应头后停止建立阶段总超时，后续由空闲超时/客户端取消控制；已有空闲设置 0 时沿用请求超时作为空闲阈值，而不是永久占用。非流式仍保留总超时。管理聊天独立流式入口也采用空闲超时，另有 30 分钟生命周期和累计响应大小限制。

## 未采纳或尚未完成（不能报告为已修复）

1. **OAuth 厂商凭据静态加密**：Google/Codex/Kimi/xAI 的 token 和隐藏 Site.ApiKey 仍需使用持久化密钥环的完整数据迁移，当前未做半套 getter 加密，避免破坏 SQL stale-token 原子比较、账号刷新与镜像一致性。需单独设计各厂商/设备 OAuth 的兼容迁移与恢复测试。
2. **私有封套 labels、trajectory/requestId 步进、全局 model_enum**：报告未提供可复核的完整线级结构/厂商契约，不根据单个样本伪造枚举、轨迹 ACL 或遥测字段；当前仍有历史封套行为，需完整脱敏 fixture 与受控互操作验证。sessionId 值域修复不等于已修复全部轨迹标签。
3. **systemInstruction/用户文本包装**：保留调用者系统指令，不把官方身份词冒充成代理自身身份，不将系统指令降级成用户文本来匹配客户端特征。
4. **thoughtSignature**：不生成随机“真签名”；既有兼容占位策略仍保留，不声称其是密码学有效签名。同账号原签名安全回放需要完整账号/会话绑定策略。
5. **非流式强制 SSE、伴随 fetchConfig/ACL/quota 请求**：抓包未观测某端点不代表它不受支持。没有功能需求或明确上游错误证据时，不增加后台副作用、不为模仿流量而 fire-and-forget。
6. **普通站点代理全局关闭时 fail-open、403 自动禁用扩展、空轮次占位、WebSocket 单帧/累计历史上限**：尚未更改，需独立兼容性和端到端用例；不能为满足审计列表而统一禁用合法账户/破坏会话。

## 上线前必须做的运维动作

- 先备份配置、数据库、`.aitool-auth.json` 及已有 Data Protection 密钥环；不要把这些备份提交到 Git。
- 轮换历史泄漏的管理员密码与 JWT 签名；已有可疑后台 refresh 也应全部作废。密钥已进入 Git 历史，删当前值不能恢复保密性；此补丁不重写仓库历史、不触碰线上部署。
- 审核 AccessKey 是否曾因数据库/追踪/备份泄露而需整体轮换。启动清空 PlainKey 只清逻辑值，不抹除 SQLite 旧页、WAL、日志或备份。完成正常维护停机和一致备份后再做 WAL checkpoint/VACUUM/备份生命周期清理；不可在线盲删 WAL 或声称 secure-delete 能撤回已分发副本。
- 默认 loopback 已撤回；setup 初始化令牌与 `/plain` 下线仍是安全兼容变化。远端运维请先核对监听、防火墙和新密码哈希后发布，避免升级后管理入口不可达。

## 验证范围

自动化只使用本地临时文件、SQLite 和假 HTTP/loopback SSE；没有调用真实 Google 账号、消耗真实额度、修改线上密码或重启 `192.168.3.8:5029`。协议同步扫描仅针对本地已有参考代码；参考仓库缺失的部分不能标为通过。

本次验证：ApplicationTests 全量 466 项通过；相关 IntegrationTests 1,147 项通过；前端 Vitest 263 项、类型检查及生产前端构建通过；Web Release 和 Desktop 构建通过。`ProtocolSyncCheck --skip-pull` 已重跑，因 CLIProxyAPI 基准中有 8 个路由及 19 个字段缺口而退出 1；本地缺少 cc-switch，提取的反向向量为 0，不能作为互操作通过的证据。

全量 IntegrationTests 已随后结束：2,357 项全部通过，TRX 为 Completed，持续 8 分 14 秒。构建与测试日志保留在本机临时目录 `aitool-audit-20261121233400`。协议同步扫描的参考缺口仍未通过，不受这些测试通过结果替代。
