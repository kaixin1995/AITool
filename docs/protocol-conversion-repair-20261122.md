# 协议转换修复与兼容说明（2026-11-22）

本次以 `protocol-conversion-assessment-20261122.md` 和随后复审意见为依据，修复 Gemini 错误/中断终态、结构化输出、usage 和部分参数。原报告保留为修复前的审查快照，不能直接视为当前状态。

## 本次处理

- Gemini 的 Chat、Anthropic 和 Responses 流式桥识别 JSON 错误封套及无候选的 prompt 阻断，转换异常标记失败；聚合转换不为失败或缺失 finishReason 的流构造成功终态。
- Anthropic 已输出部分内容时以 error 事件结束失败，不合成正常 message_stop。Chat/Responses 收尾需要上游完成和转换成功。
- Gemini→Chat 返回的 prompt_tokens 包含缓存输入；流式分片分别到达 prompt 和 cache 时保留原始 prompt 值。没有可识别用量时 Chat 流终态 usage 为 null。
- Chat 与 Responses 之间转换结构化输出的 schema/name/strict，函数工具 strict 往返；Responses→Gemini 仅支持可安全表示的非严格 schema，严格或无法保真的约束显式拒绝。Anthropic 跨协议目标无法保证该结构化输出时显式拒绝，而不是静默丢弃。
- Chat→Anthropic 将字符串 stop 转为数组，对缺省 max_tokens 设置 8192；thinking 预算不得超过 max_tokens，小预算无法满足 thinking 的请求明确拒绝。Antigravity 包装不保留显式 stop/presence/frequency 参数时明确拒绝。
- Responses 无法在目标执行的内置工具不再静默丢弃；Gemini/Anthropic 不能保证的严格工具请求明确拒绝。
- Chat→Gemini 无效历史工具参数不再被替换成空对象；非文本 developer/system 内容不能转换时明确拒绝。

## 按用户要求保留

Gemini→Anthropic 工具参数递归删除 null 字段和数组元素的既有行为**暂时保留**，不属于本次修改。这是有损转换：例如 `[1,null,2]` 会变成 `[1,2]`；使用该路径的工具调用方应知悉此兼容行为。

## 已知边界

严格 schema 和目标上游功能的支持取决于模型与协议版本；本次未调用真实上游。部分 usage 字段缺失时内部日志仍使用现有整数分桶，无法充分表达各字段未知；Anthropic 的必需 usage 分桶也沿用现有格式。签名/换账号、多模态流式输出及服务端工具的完整等价能力不在本次修复范围，不能据此承诺无损兼容。JSON Schema 关键字支持仍应对照具体 Gemini 版本持续验证。
