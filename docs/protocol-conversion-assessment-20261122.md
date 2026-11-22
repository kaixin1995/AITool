# AI-Tool 协议转换现状与不足评估

> 评估日期：2026-11-22
>
> 代码基线：`49a7fd6`；评估时 `src/AITool.Web/AITool.Web.csproj` 已有未提交修改，本报告未修改该文件。
>
> 评估性质：面向 OpenAI Chat Completions、OpenAI Responses、Anthropic Messages 与 Gemini/Antigravity 上游的只读审查；本报告不实施修复。

## 1. 执行摘要

**结论：现有协议转换基础值得保留，但部分路径仍存在语义丢失和失败误报成功的风险，不应宣传为所有协议、所有功能的无损互转。**

本次发现的问题主要集中在 Gemini/Antigravity 目标与响应桥，也有跨 Chat、Responses、Anthropic 的共性问题。对编码和 Agent 客户端影响最大的是：

1. Gemini 流中断可能被转换为成功终态。
2. Chat 的 `developer` 指令被降级为普通用户内容。
3. 结构化输出 schema 与 `strict` 不能完整往返。
4. 工具参数的 `null` 被删除，异常历史参数可能被替换为 `{}`。
5. Gemini → Chat 流式工具调用结束原因为 `stop`，而不是 `tool_calls`。
6. Gemini → Chat 出口的缓存输入 token 与 total token 回填错误。
7. 文本尾部空白和纯空白流式分片会丢失，可能破坏代码和 Markdown。

建议先修复**成功终态、指令层级、文本和工具参数保真**，然后处理结构化输出、参数、usage 以及能力声明；在这些问题收敛之前，不建议为所有客户端默认启用跨协议无损兼容承诺。

### 严重级别约定

- **P0**：可能把失败或中断呈现为成功，或明显改变指令层级、工具执行语义；优先处理。
- **P1**：造成数据、结构化输出、计数或常用参数不正确；核心场景上线前处理。
- **P2**：能力边界、可维护性或覆盖不足；应明确限制，并纳入后续计划。

本报告分级用于安排当前项目工作，不代表对线上故障概率、客户影响范围或安全可利用性作出未经验证的断言。

## 2. 审查与验证范围

### 已检查

- `src/AITool.Protocol/ProxyProtocolBridge.*.cs`：请求、非流式响应、流式状态和用量转换。
- `src/AITool.Web/Controllers/Proxy/OpenAiProxyController.GeminiStreaming.cs`、`AnthropicProxyController.cs`：真实流式调用路径和终态处理。
- `tests/AITool.IntegrationTests/Proxy/` 下相关转换和 Gemini 端到端测试。
- 本地 `docs/protocol-sync-report.md` 与 `docs/antigravity-audit-remediation.md`。
- 用临时控制台项目引用当前 `AITool.Protocol` 源码，执行脱敏合成输入的最小复现。

### 本次测试结果

使用已有构建产物运行以下测试筛选，共 **113 项通过**：

```powershell
dotnet test tests/AITool.IntegrationTests/AITool.IntegrationTests.csproj `
  --no-build --no-restore --tl:off `
  --filter 'FullyQualifiedName~ProxyProtocolBridgeGeminiTests|FullyQualifiedName~ProxyProtocolBridgeDirectBridgeTests|FullyQualifiedName~ProxyProtocolBridgeStreamStateTests|FullyQualifiedName~ProxyProtocolBridgeResponseConversionTests|FullyQualifiedName~GeminiProxyEndToEndTests' `
  --verbosity normal
```

`--no-build` 使用已有测试构建产物；这不是对当前全部源码重新编译后的全量测试。最小复现另由临时项目引用并构建当前协议库源码，调用转换 API；其中涉及 HTTP/WebSocket 控制器完整行为的判断还结合了源码阅读，未针对每个缺陷新增完整端到端测试。

**未进行**真实账号登录、在线模型调用、线上部署、真实额度消耗或服务重启。文件行号相对于上述评估基线，后续改动可能使行号变化。

## 3. 问题清单

### PC-01｜P0：Gemini 中断可能产生成功终态

**状态：源码确认；转换状态机链路合成复现。**

**位置：**

- `src/AITool.Web/Controllers/Proxy/OpenAiProxyController.GeminiStreaming.cs:95–115`：Chat 流在检查 `FinishReason` 前发送收尾。
- 同文件 `:245–284`：Responses HTTP 流将 Gemini 收尾桥接为 Responses 终态，但未先检查 Gemini `finishReason`。
- 同文件 `:397–419`：Responses WebSocket 流无条件调用 Gemini 正常收尾，再根据 Responses 状态处理结果。
- `src/AITool.Protocol/ProxyProtocolBridge.GeminiResponse.cs:543–546、769–771`：转换异常被吞掉，没有可供调用方判断的转换失败标记。

**复现：**给 Gemini→Anthropic 状态机一段带 `partial` 文本、但不含 `finishReason` 的合成分片；调用 `CompleteGeminiToAnthropicStream` 后，再把结果输入 Anthropic→Responses 转换，可得到 `response.completed`，而 Gemini 状态的 `FinishReason` 仍为 null。

该复现证明状态机组合可产生伪成功；上面所列控制器行为依据源码判断，尚未单独完成断流 HTTP/WS 端到端复现。

**影响：**截断的代码或回答可能被客户端视为完整结果；写出成功终态后，服务端事后记失败无法撤回客户端已收到的内容。

**建议与验收：**

- 明确区分正常完成、上游失败、协议转换失败、取消、中断；只有上游终态及转换状态满足完成条件时才发送成功终态。
- 已发送部分正文时，以目标协议允许的失败/中断语义终止，不得继续生成 `response.completed` 或等价成功消息；尚未发送正文时保留安全 fallback 机会。
- 覆盖 HTTP 和 WebSocket、空流、无 `finishReason`、损坏 JSON、上游错误、断连和取消；断言不会错误发出成功终态，也不会因 fallback 重复执行有副作用的工作。
- 验证在收到 Gemini `finishReason` 后继续接收尾部 usage 的行为，不要为了尽早收尾丢失最终用量。

### PC-02｜P0：Chat `developer` 指令被降级为 user

**状态：最小复现。**

**位置：**`src/AITool.Protocol/ProxyProtocolBridge.RequestConvert.cs:320–330、429–449`；`ProxyProtocolBridge.Gemini.cs:1163–1167、1222、1364–1379`。

输入 Chat `role=developer` 的文本后：

- Chat→Anthropic：进入普通 user 消息内容，而非 system 字段。
- Chat→Gemini：进入普通 `role=user` 内容，没有进入 `systemInstruction`。

**影响：**高优先级指令可能失去原有约束地位，编码客户端即使表面可用，也可能表现不同。目标协议不一定有完全等价的角色层级，不能声称简单映射后严格等价。

**建议与验收：**定义 `system`/`developer`/`user` 的目标协议映射策略，保留顺序与明确优先级语义；无法安全表达的情况明确报错或标注降级。针对两种目标分别测试多条混合角色、空内容、多模态和重复轮次。

### PC-03｜P0：工具参数被静默修改

**状态：Gemini→Anthropic 的 null 删除已最小复现；OpenAI→Gemini 的无效 JSON 回退由源码确认。**

**位置：**`src/AITool.Protocol/ProxyProtocolBridge.GeminiResponse.cs:166、523、1033–1065`；`ProxyProtocolBridge.Gemini.cs:1241–1264`。

Gemini→Anthropic 工具参数复现：

```json
// 输入
{"clear":null,"items":[1,null,2]}
// 当前转换结果
{"items":[1,2]}
```

`RemoveNullFields` 同时删除对象属性和数组元素。另一方向中，OpenAI 历史工具调用的 `arguments` JSON 解析失败时，代码将参数替换为 `{}`。

**影响：**`null` 可能代表清空字段；移除数组元素改变索引。异常历史参数被替换为空对象也可能改变下一轮上下文。不能认为这些修改只是 JSON 格式规范化。

**建议与验收：**默认保留可表达的原始参数值和顺序；无效或无法安全表达的参数应明确拒绝，而非静默替换。若确有客户端需要删除 null，只能作为明确启用的兼容策略。测试嵌套对象、数组 null、空对象、特殊字符、非法 JSON 和工具结果往返。

### PC-04｜P1：结构化输出和工具 strict 丢失

**状态：最小复现。**

**位置：**`src/AITool.Protocol/ProxyProtocolBridge.Responses.cs:344–359、513–555`；`ProxyProtocolBridge.Core.cs:149–157`；`ProxyProtocolBridge.BridgeAnthropicResponses.cs:229–328`。

- Responses→Chat：当前读取嵌套 `text.format.json_schema`；对 `text.format` 下直接提供 `name`、`strict`、`schema` 的输入，实际得到 `response_format.json_schema={}`。
- Chat→Responses：`response_format` 未转换到 `text.format`。
- Responses→Gemini：当前经 Anthropic 中转后，示例中的 `text.format` 约束未进入 Gemini 输出配置。
- Chat↔Responses 示例中的函数工具 `strict` 未保留。

现有 `ProxyProtocolBridgeDirectBridgeTests.cs:639–657` 使用的是嵌套 `json_schema` 形状，因此该测试通过不能证明扁平格式正确。

**影响：**上游可能拒绝请求，或者返回不满足调用者 schema 的内容。具体支持范围还依赖目标上游和模型。

**建议与验收：**以固定版本的目标协议规范和真实脱敏请求 fixture 定义输入形状；对可表达的 schema/strict 双向映射，对无法等价表达的约束显式拒绝或提供可见降级。测试两方向、所有 Gemini 路径、递归/引用/联合类型及严格工具参数。

### PC-05｜P1：Gemini→Chat 流式工具调用结束原因为 stop

**状态：最小复现。**

**位置：**`src/AITool.Protocol/ProxyProtocolBridge.GeminiResponse.cs:707–720、778–807`。

上游提供 `functionCall` 和 `finishReason=STOP` 时，非流式分支可生成 `finish_reason=tool_calls`；流式完成分支实际生成 `finish_reason=stop`。

**影响：**依赖结束原因判断是否执行工具的客户端可能不进入工具循环。具体影响取决于客户端实现。

**建议与验收：**状态中记录是否出现工具调用；结合上游终态、异常与工具状态生成一致的结束原因。以同一 fixture 对比流式和非流式，包括多工具、工具与文本混合、截断和错误。

### PC-06｜P1：Gemini→Chat 的缓存 token 输出口径错误

**状态：最小复现。**

**位置：**`src/AITool.Protocol/ProxyProtocolBridge.GeminiResponse.cs:323–334、787–795、954–965`；相关已有断言位于 `tests/AITool.IntegrationTests/Proxy/ProxyProtocolBridgeGeminiTests.cs:525–554`。

```text
Gemini 上游：promptTokenCount=50, cachedContentTokenCount=10, candidatesTokenCount=5
当前 Chat：prompt_tokens=40, cached_tokens=10, total_tokens=45
按 Chat 输入包含缓存的口径：prompt_tokens=50, cached_tokens=10, total_tokens=55
```

非流式和流式收尾均把内部“新输入不含缓存”的值直接作为 Chat `prompt_tokens`。另一个合成序列先收到 `prompt=50`、后收到独立 `cached=10` 时，状态保留了 fresh=50、cached=10，没有重新计算 fresh=40。

**影响：**客户端统计和基于返回值的计算可能不正确。不能据此断言所有内部账单都错误，应分别检查内部日志、价格模型和各响应出口。

**建议与验收：**内部保留原始总输入、缓存读/写和新输入的明确口径；输出时按目标协议还原。测试缓存为 0、缓存存在、usage 缺失、分片分开到达、覆盖更新及异常值。无法得知用量时标识未知，不把未知当成已确认的零。

**文档提醒：**当前 `ProxyProtocolBridge.Helpers.cs:1394–1405` 的 Anthropic 分支将原生 `input_tokens` 与缓存分桶独立处理；`docs/protocol-bridge.md` 中关于提取时扣减缓存的部分描述已落后于代码，需单独校正文档并验证其他出口。

### PC-07｜P1：请求尾部空白和流式空白分片丢失

**状态：最小复现。**

**位置：**`src/AITool.Protocol/ProxyProtocolBridge.Gemini.cs:171–194`；`ProxyProtocolBridge.GeminiResponse.cs:459–470`。

- Gemini 请求规范化对每个文本 part 执行 `TrimEnd()`；输入 `"preserve spaces \n\n"` 实际变成 `"preserve spaces"`。
- Gemini→Anthropic 流中，纯空白 `"\n    "` 被当作空内容跳过，未产生 `text_delta`。
- Gemini→Responses 流经 Anthropic 状态机，可能继承相同损失。

**影响：**代码缩进、换行、Markdown 和对精确文本敏感的应用可能被破坏。

**建议与验收：**严格区分空字符串与空白字符串；除目标协议确实禁止且已明确提示外，不改变有效文本。使用空格、制表符、CR/LF、Unicode 空白和分片边界测试逐字节或逐字符一致性。

### PC-08｜P1：部分参数生成无效结构或被静默丢弃

**状态：部分最小复现，部分源码确认。**

**位置：**`src/AITool.Protocol/ProxyProtocolBridge.RequestConvert.cs:482–488、509–528`；`ProxyProtocolBridge.Gemini.cs:480–485`。

- Chat `stop:"END"` → Anthropic 后为字符串 `stop_sequences:"END"`，而非数组。
- Chat 请求未提供输出上限时，当前 Chat→Anthropic 分支不补 `max_tokens`，对要求该字段的原生上游会有兼容风险。
- `max_tokens=100` 与 `reasoning_effort=high` 的最小复现产生 `thinking.budget_tokens=4096`；该组合是否接受取决于实际上游契约，但明显需要校验和明确策略。
- Antigravity 包装阶段删除 `stopSequences`、`presencePenalty`、`frequencyPenalty`。

**建议与验收：**对类型进行规范转换；按目标模型/协议验证参数范围。仅在调用者允许的兼容模式下进行有损降级，默认对不支持的关键语义明确报错，不能悄悄删除。覆盖参数缺省、字符串/数组、预算冲突、模型差异和真实上游错误 fixture。

### PC-09｜P2：内置工具与多模态能力边界不明确

**状态：源码确认；完整目标能力需按上游验证。**

**位置：**`src/AITool.Protocol/ProxyProtocolBridge.Responses.cs:284–320`；`ProxyProtocolBridge.Gemini.cs:731–750、1099–1115、1298–1355`；`ProxyProtocolBridge.GeminiResponse.cs:169–181、279–283、405–533、680–723`。

- Responses→Chat 当前会丢弃部分 Responses 内置工具，例如 web search、file search、computer use，普通 Chat 函数工具不自动等价于上游内置工具。
- Gemini 请求桥对部分 document、远程图片、非文本工具结果明确拒绝；这是合理的安全边界，但不构成完整多模态支持。
- Gemini 非流式输出对 `inlineData` 有处理，审查到的流式分支未见对应完整处理；需要针对目标客户端协议确认能否表示，再决定映射或明确拒绝。

**建议与验收：**建立方向与模型级能力矩阵。调用者明确请求搜索、文件或其他内置能力时，优先路由到支持的上游；无合适上游时给出可理解的错误，不应假装已执行。为图像、文档、工具结果和未知内容类型覆盖请求及响应测试。

### PC-10｜P2：thinking / 签名不能保证无损往返

**状态：源码确认；真实签名规则和账号绑定未进行在线验证。**

**位置：**`src/AITool.Protocol/ProxyProtocolBridge.Gemini.cs:20–25、715–720、764–768、1272–1276`；`docs/antigravity-audit-remediation.md:38`。

当前从 Anthropic 客户端回传的 thinking/redacted thinking 不送回 Gemini；转换后的工具调用使用 `skip_thought_signature_validator` 兼容占位。代码已明确说明此占位不是所有 Gemini 上游都保证支持的有效真实签名。

**影响：**涉及 thinking、工具调用、多轮、换账号或换模型的交互可能失败或发生语义变化；不能承诺无损或跨账号可回放。

**建议与验收：**先建立账号、provider、模型和会话绑定策略，并评估签名载体的信任边界；对无法验证来源的签名拒绝或明确降级。只使用授权、脱敏的真实 fixture 验证；不伪造真实签名，也不为复现特征绕过上游限制。

### PC-11｜P1：错误封套可能被转换为空成功响应

**状态：转换 API 最小复现；完整转发条件待端到端验证。**

**位置：**`src/AITool.Protocol/ProxyProtocolBridge.GeminiResponse.cs:98–205、212–343、878–896`。

直接调用 Gemini→Chat 非流式转换，输入：

```json
{"error":{"code":500,"message":"oops"}}
```

实际可得到空 `content`、`finish_reason=stop` 的 Chat 成功响应。转发层通常还会处理 HTTP 非 2xx，因此不能据此断言真实 500 HTTP 响应一定会到达该转换函数；HTTP 200 内含错误封套、候选为空和内容阻断等情况需要端到端验证。

**建议与验收：**区分错误对象、无候选、`promptFeedback` 阻断、正常空输出、候选异常终止和未知 finish reason；映射到适合目标协议的错误/过滤语义，并保留脱敏诊断。流式和非流式均覆盖。

## 4. 共性工程问题

### 4.1 测试通过不等于协议语义正确

- usage 测试把 `prompt=50, cache=10` 对应 `prompt_tokens=40` 作为期望，固化了本次发现的出口口径问题。
- Responses JSON Schema 测试仅覆盖嵌套 `json_schema` 样本，未覆盖本报告中的扁平输入。
- 现有测试具备相当覆盖，不应忽视；但需要增加文本、参数、指令、失败和用量的**协议不变量**，以及同一语料在流式/非流式之间的对比。

### 4.2 协议同步报告的证据边界

本地 `docs/protocol-sync-report.md` 显示 CLIProxyAPI 基准下：**4 个未实现目录路由、4 个已实现但字段不全的路由、19 个未检测到的字段**。不能把前两项合称为“8 个完全缺失路由”。

本地缺少 cc-switch，反向推导向量为 0；扫描报告中字段出现与否也不能证明语义等价。报告属于旧时间点、本地参考版本的静态比较，既不是在线协议规范认证，也不能用来推断本次列出的每个缺陷。

### 4.3 失败与降级策略不一致

有的路径对不安全内容抛出 `ProtocolConversionException`，有的路径继续使用占位文本、空对象或直接丢弃字段。建议定义一致的三种结果：

1. **精确支持**：保留目标协议能表达的语义。
2. **显式降级**：需要调用方或管理员选择，且可观察；不可伪装为等价。
3. **不支持**：在提交上游或输出首字节前给出可诊断错误；禁止静默丢失关键指令、工具或约束。

不能因为降级失败就无条件跨账号/路由重试：流式首字节、工具副作用和账单状态都需要纳入重试边界。

## 5. 推荐修复与验收计划

### 第一批：保护关键语义

- PC-01、PC-02、PC-03：正确区分终态；保留或明确处理 developer；工具参数不静默改写。
- PC-05、PC-07、PC-11：工具结束原因、空白保真和错误对象。
- 验收：同一组 fixture 在真实控制器 HTTP、WebSocket、流式与非流式路径检查输出；错误不得包装成成功；发送首字节前后的 fallback 行为分别覆盖。

### 第二批：请求能力与统计

- PC-04、PC-06、PC-08：结构化输出、严格工具、usage 和参数校验。
- 验收：按目标协议版本保存 request/response fixture；检查 schema 的真实约束、input/cached/output 总量，以及无 usage 与零 usage 的区别。

### 第三批：能力与多轮交互

- PC-09、PC-10：形成按来源协议、目标协议、模型和功能分类的能力矩阵；处理多轮、签名和账号绑定。
- 验收：未知和不支持的能力不会静默丢弃；多工具并发、换账号、错误工具结果和跨轮上下文均有明确结果。

### 第四批：持续回归

- 建立版本固定且脱敏的官方协议样例、授权真实交互 fixture 和参考项目向量；缺失参考或 0 向量不得标为通过。
- 使用参数化差分测试和状态机测试，覆盖截断、重复事件、延迟 usage、取消和异常顺序；评估输出限制、耗时和内存边界。
- 小流量验证应在用户明确授权下进行，关注兼容性、可靠性和成本，不以伪造遥测、指纹或规避服务限制为目标。

## 6. 最低上线门槛

在将某条协议桥用于依赖工具的生产客户端之前，至少满足：

1. **终态可信：**失败、中断和取消不能冒充成功；首字节后不得进行不安全重试。
2. **内容保真：**文本空白、工具参数、工具 ID 及多轮结果不静默损坏。
3. **指令可解释：**system/developer 的映射与降级行为明确；不把重要指令悄悄降级为 user。
4. **能力可声明：**结构化输出、内置工具、图片/文档、thinking 和采样参数按目标模型和协议标明支持或拒绝。
5. **统计不伪造：**输入、缓存、输出分桶定义清楚；未知用量不假装精确。
6. **测试可复现：**目标路径有流式/非流式、错误、并发、取消、完整工具循环和真实客户端版本的脱敏回归证据。

## 7. 本次未覆盖与注意事项

- 本报告是针对发现问题的优先级评估，不是完整的全仓库安全审计，也不保证列出所有协议缺陷。
- 没有实时核验所有厂商最新协议版本；正式实现前应固定目标协议和模型版本，并以对应规范和授权测试复核。
- 没有证明每个合成输入都会经过真实网络转发到转换器；报告已区分 API 最小复现、源码判断与待端到端验证的部分。
- 与 ACP/官方客户端方案相比，协议转换能提供更直接的请求和响应控制，但仍受上游私有封套变化、账号权限、模型支持、签名和计费差异约束；不保证输出与官方客户端完全相同。
