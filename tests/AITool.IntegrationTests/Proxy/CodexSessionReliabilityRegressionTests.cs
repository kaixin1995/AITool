using System.Net;
using System.Net.Sockets;
using System.Net.WebSockets;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using AITool.Application.Proxy;
using AITool.Domain.Codex;
using AITool.Domain.Operations;
using AITool.Domain.Proxy;
using AITool.Domain.Sites;
using AITool.Infrastructure.Persistence;
using AITool.Infrastructure.Proxy;
using AITool.Protocol;
using AITool.Web.Services;
using FluentAssertions;
using Microsoft.AspNetCore.Hosting;
using Microsoft.AspNetCore.Http;
using Microsoft.AspNetCore.Mvc.Testing;
using Microsoft.Extensions.DependencyInjection;
using Microsoft.Extensions.DependencyInjection.Extensions;

namespace AITool.IntegrationTests.Proxy;

/// <summary>
/// 针对 Codex OAuth 账号在 Codex CLI / dsh / Claude Code 中长会话可靠性与默认请求头行为的回归测试。
/// </summary>
public sealed class CodexSessionReliabilityRegressionTests
{
    [Fact]
    public async Task Codex_provisioner_leaves_mapping_emulation_none_while_runtime_defaults_to_desktop_and_honors_override()
    {
        await using var factory = new ReliabilityTestWebApplicationFactory(new WsSequenceProxyForwardService());
        using var _ = factory.CreateClient();
        await using var scope = factory.Services.CreateAsyncScope();
        var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
        var provisioner = scope.ServiceProvider.GetRequiredService<CodexAccountProvisioner>();

        var site = new Site
        {
            Id = Guid.NewGuid(),
            Name = "Codex Hidden Site",
            BaseUrl = "https://chatgpt.com/backend-api/codex",
            ApiKey = "codex-hidden-key",
            ProtocolType = "Responses",
            SupportsResponses = true,
            ManagedSource = "Codex",
            IsEnabled = true
        };
        db.Sites.Add(site);
        db.CodexAccounts.Add(new CodexAccount
        {
            Id = Guid.NewGuid(),
            DisplayName = "codex-test",
            LinkedSiteId = site.Id,
            IsEnabled = true
        });
        await db.SaveChangesAsync();

        await provisioner.UpsertRemoteModelsAsync(site.Id, [("gpt-5.4", "GPT-5.4")], CancellationToken.None);

        var mappings = await db.SiteModelMappings.Where(m => m.SiteId == site.Id).ToListAsync();
        var mapping = mappings.Should().ContainSingle().Subject;
        mapping.ClientEmulation.Should().Be(ClientEmulationConstants.None);

        ProxyRequestMetadataCache.ResolveClientEmulation(mapping.ClientEmulation, null, site.ClientEmulation, "Codex")
            .Should().Be(ClientEmulationConstants.CodexCli);
        ProxyRequestMetadataCache.ResolveClientEmulation(ClientEmulationConstants.CodexVsCode, null, site.ClientEmulation, "Codex")
            .Should().Be(ClientEmulationConstants.CodexVsCode);

        ClientEmulationEngine.ResolveEffectivePreset("None", "Responses", "Codex")
            .Should().Be(ClientEmulationConstants.CodexCli);
        ClientEmulationEngine.ResolveEffectivePreset(ClientEmulationConstants.CodexVsCode, "Responses", "Codex")
            .Should().Be(ClientEmulationConstants.CodexVsCode);
    }

    [Fact]
    public async Task Websocket_responses_reconstructs_empty_completed_output_from_output_item_done_for_append_and_compaction()
    {
        var forwarder = new WsSequenceProxyForwardService(
        [
            [
                "event: response.created",
                "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"model\":\"gpt-5.4\",\"output\":[]}}",
                string.Empty,
                "event: response.output_item.added",
                "data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[]}}",
                string.Empty,
                "event: response.output_text.delta",
                "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"Checking workspace...\"}",
                string.Empty,
                "event: response.output_item.done",
                "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Checking workspace...\"}]}}",
                string.Empty,
                "event: response.output_item.done",
                "data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_exec_1\",\"name\":\"exec_command\",\"arguments\":\"{\\\"cmd\\\":\\\"ls\\\"}\"}}",
                string.Empty,
                "event: response.output_item.done",
                "data: {\"type\":\"response.output_item.done\",\"output_index\":2,\"item\":{\"id\":\"ct_1\",\"type\":\"custom_tool_call\",\"call_id\":\"call_patch_1\",\"name\":\"apply_patch\",\"input\":\"*** Begin Patch\\n*** End Patch\"}}",
                string.Empty,
                "event: response.completed",
                // Codex 上游常见形态：response.completed 里的 output 为空数组。
                "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[]}}",
                string.Empty
            ],
            [
                "event: response.created",
                "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_2\",\"status\":\"in_progress\",\"model\":\"gpt-5.4\",\"output\":[]}}",
                string.Empty,
                "event: response.output_item.done",
                "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"cmp_1\",\"type\":\"compaction\",\"encrypted_content\":\"enc_compact_summary_1\"}}",
                string.Empty,
                "event: response.completed",
                "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[]}}",
                string.Empty
            ],
            [
                "event: response.created",
                "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_3\",\"status\":\"in_progress\",\"model\":\"gpt-5.4\",\"output\":[]}}",
                string.Empty,
                "event: response.output_item.done",
                "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"msg_3\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"All done\"}]}}",
                string.Empty,
                "event: response.completed",
                "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_3\",\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[]}}",
                string.Empty
            ]
        ]);

        await using var factory = new ReliabilityTestWebApplicationFactory(forwarder);
        using var client = factory.CreateClient();
        var wsClient = factory.Server.CreateWebSocketClient();
        wsClient.ConfigureRequest = req => req.Headers.Authorization = "Bearer codex-reliability-key";

        var wsUri = new UriBuilder(client.BaseAddress!) { Scheme = "ws", Path = "/v1/responses" }.Uri;
        using var ws = await wsClient.ConnectAsync(wsUri, CancellationToken.None);

        // Turn 1: response.create
        await SendWsJsonAsync(ws, "{\"type\":\"response.create\",\"model\":\"gpt-5.4\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"hi\"}]}]}");
        await ReceiveUntilTerminalEventAsync(ws);

        // Turn 2: response.append with tool output -> 必须保留 Turn 1 的 assistant message / function_call / custom_tool_call
        await SendWsJsonAsync(ws, "{\"type\":\"response.append\",\"input\":[{\"type\":\"function_call_output\",\"call_id\":\"call_exec_1\",\"output\":\"ok\"}],\"generate\":true}");
        await ReceiveUntilTerminalEventAsync(ws);

        // Turn 3: response.append after compaction with empty response.completed.output -> 必须保留 compaction 摘要项
        await SendWsJsonAsync(ws, "{\"type\":\"response.append\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"continue\"}]}],\"generate\":true}");
        await ReceiveUntilTerminalEventAsync(ws);

        await ws.CloseAsync(WebSocketCloseStatus.NormalClosure, "done", CancellationToken.None);

        forwarder.Requests.Should().HaveCount(3);
        var turn2Objects = JsonNode.Parse(forwarder.Requests[1].PreparedRequestBody!)!["input"]!.AsArray()
            .OfType<JsonObject>()
            .ToList();
        turn2Objects.Select(x => x["call_id"]?.GetValue<string>()).Should().Contain(["call_exec_1", "call_patch_1"]);
        turn2Objects.Should().Contain(x => x["id"] != null && x["id"]!.GetValue<string>() == "msg_1");

        var turn3Objects = JsonNode.Parse(forwarder.Requests[2].PreparedRequestBody!)!["input"]!.AsArray()
            .OfType<JsonObject>()
            .ToList();
        turn3Objects.Should().Contain(x =>
            x["type"] != null && x["type"]!.GetValue<string>() == "compaction"
            && x["encrypted_content"] != null && x["encrypted_content"]!.GetValue<string>() == "enc_compact_summary_1");
    }

    [Fact]
    public async Task Upstream_reference_guard_accepts_codex_inline_calls_and_tool_schemas_with_conversation_field()
    {
        await using var factory = new ReliabilityTestWebApplicationFactory(new WsSequenceProxyForwardService());
        using var _ = factory.CreateClient();
        await using var scope = factory.Services.CreateAsyncScope();
        var guard = scope.ServiceProvider.GetRequiredService<IUpstreamReferenceGuard>();

        var validPayload = JsonSerializer.Serialize(new
        {
            model = "gpt-5.4",
            tools = new object[]
            {
                new
                {
                    type = "function",
                    name = "lookup_history",
                    parameters = new
                    {
                        type = "object",
                        properties = new
                        {
                            conversation = new { type = "string" },
                            previous_response_id = new { type = "string" }
                        }
                    }
                }
            },
            input = new object[]
            {
                new
                {
                    type = "message",
                    role = "assistant",
                    channel = "final",
                    content = new object[] { new { type = "output_text", text = "checking" } }
                },
                new
                {
                    type = "local_shell_call",
                    call_id = "call_ls_1",
                    action = new { type = "exec", command = new[] { "pwd" } }
                },
                new
                {
                    type = "local_shell_call_output",
                    call_id = "call_ls_1",
                    output = "/repo"
                },
                new
                {
                    type = "shell_call",
                    call_id = "call_sh_1",
                    action = new { commands = new[] { "ls" } }
                },
                new
                {
                    type = "shell_call_output",
                    call_id = "call_sh_1",
                    output = new object[] { new { stdout = "README.md" } }
                },
                new
                {
                    type = "apply_patch_call",
                    call_id = "call_ap_1",
                    operation = new { type = "update_file", path = "README.md", diff = "@@" }
                },
                new
                {
                    type = "apply_patch_call_output",
                    call_id = "call_ap_1",
                    status = "completed",
                    output = "patched"
                }
            }
        });

        var restriction = await guard.ResolveRequestAsync("key:codex-test", validPayload, CancellationToken.None);
        restriction.Should().BeNull();

        var actNested = () => guard.ResolveRequestAsync(
            "key:codex-test",
            "{\"model\":\"gpt-5.4\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"conversation\":\"conv_123\",\"content\":\"hi\"}]}",
            CancellationToken.None);
        await actNested.Should().ThrowAsync<UpstreamReferenceException>()
            .Where(ex => ex.Code == "invalid_reference_shape");
    }

    [Fact]
    public void Account_session_isolation_capture_recognizes_legacy_claude_session_id_and_fallback_seed()
    {
        var headers = new HeaderDictionary();
        var bodyWithLegacySession = "{\"model\":\"claude-opus\",\"metadata\":{\"user_id\":\"user_h999_account_a111_session_sess-42\"}}";

        var first = AccountSessionIsolationService.Capture("key:claude", headers, bodyWithLegacySession);
        var second = AccountSessionIsolationService.Capture("key:claude", headers, bodyWithLegacySession);
        first.SessionSeed.Should().NotBeNullOrWhiteSpace();
        first.SessionSeed.Should().Be(second.SessionSeed);

        var opaqueBody = "{\"model\":\"claude-opus\",\"metadata\":{\"user_id\":\"plain-user-42\"}}";
        var randomA = AccountSessionIsolationService.Capture("key:claude", headers, opaqueBody);
        var randomB = AccountSessionIsolationService.Capture("key:claude", headers, opaqueBody);
        randomA.SessionSeed.Should().NotBe(randomB.SessionSeed);

        var withFallback = AccountSessionIsolationService.Capture("key:claude", headers, opaqueBody, fallbackSeed: "conv-fallback-1");
        var withSameFallback = AccountSessionIsolationService.Capture("key:claude", headers, opaqueBody, fallbackSeed: "conv-fallback-1");
        withFallback.SessionSeed.Should().Be(withSameFallback.SessionSeed);
    }

    [Fact]
    public void Protocol_bridge_dsh_and_claude_roundtrips_handle_tool_result_arrays_long_names_empty_schemas_and_custom_tool_calls()
    {
        const string longToolName = "mcp__very_long_namespace_server__perform_complex_workspace_verification_and_edit_step";

        // 1. dsh (OpenAI Chat Completions <-> Responses)
        var chatRequest = JsonSerializer.Serialize(new
        {
            model = "gpt-5.4",
            stream = true,
            tools = new object[]
            {
                new
                {
                    type = "function",
                    function = new
                    {
                        name = longToolName,
                        description = "Run check",
                        parameters = new { type = "object" }
                    }
                }
            },
            messages = new object[]
            {
                new { role = "user", content = "run tool" },
                new
                {
                    role = "assistant",
                    tool_calls = new object[]
                    {
                        new { id = "call_1", type = "function", function = new { name = longToolName, arguments = "{}" } }
                    }
                },
                new
                {
                    role = "tool",
                    tool_call_id = "call_1",
                    content = new object[]
                    {
                        new { type = "text", text = "check passed" },
                        new { type = "image_url", image_url = new { url = "data:image/png;base64,iVBORw0KGgo=" } }
                    }
                }
            }
        });

        var preparedResponses = ProxyProtocolBridge.ConvertChatRequestToResponses(chatRequest, "gpt-5.4", enableStreaming: true);
        string shortToolName;
        using (var parsed = JsonDocument.Parse(preparedResponses))
        {
            var tool = parsed.RootElement.GetProperty("tools")[0];
            shortToolName = tool.GetProperty("name").GetString()!;
            shortToolName.Length.Should().BeLessThanOrEqualTo(64);
            tool.GetProperty("parameters").TryGetProperty("properties", out _).Should().BeTrue();
            var toolOutput = parsed.RootElement.GetProperty("input").EnumerateArray()
                .Single(i => i.GetProperty("type").GetString() == "function_call_output");
            toolOutput.GetProperty("output").ValueKind.Should().Be(JsonValueKind.Array);
        }

        var responsesSse = string.Join("\n\n",
        [
            "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"custom_tool_call\",\"call_id\":\"call_c1\",\"name\":\"" + shortToolName + "\",\"input\":\"{\\\"x\\\":1}\"}}",
            "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_chat\",\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":4}}}",
            "data: [DONE]\n"
        ]);
        var bridgedChatSse = ProxyProtocolBridge.AdaptResponseBodyForClient(
            "OpenAI", "Responses", responsesSse, isStreaming: true, "gpt-5.4", 5, 0, 4, chatRequest);
        bridgedChatSse.Should().Contain(longToolName);
        bridgedChatSse.Should().Contain("call_c1");

        // 2. Claude Code (Anthropic Messages <-> Responses): non-text tool_result + tool_reference
        var anthropicRequest = JsonSerializer.Serialize(new
        {
            model = "claude-sonnet",
            max_tokens = 128,
            messages = new object[]
            {
                new
                {
                    role = "user",
                    content = new object[]
                    {
                        new
                        {
                            type = "tool_result",
                            tool_use_id = "toolu_1",
                            content = new object[]
                            {
                                new { type = "tool_reference", tool_name = "mcp__foo__bar" }
                            }
                        }
                    }
                }
            }
        });

        var preparedFromAnthropic = ProxyProtocolBridge.PrepareRequestBody("Anthropic", "Responses", anthropicRequest, "gpt-5.4", enableStreaming: false);
        preparedFromAnthropic.Should().Contain("tool_reference");
        preparedFromAnthropic.Should().Contain("mcp__foo__bar");
    }

    [Fact]
    public async Task Upstream_reference_guard_accepts_null_reasoning_content_end_turn_text_parts_and_mcp_items()
    {
        await using var factory = new ReliabilityTestWebApplicationFactory(new WsSequenceProxyForwardService());
        using var _ = factory.CreateClient();
        await using var scope = factory.Services.CreateAsyncScope();
        var guard = scope.ServiceProvider.GetRequiredService<IUpstreamReferenceGuard>();

        var payload = JsonSerializer.Serialize(new
        {
            model = "gpt-5.4",
            input = new object[]
            {
                new
                {
                    type = "reasoning",
                    id = "rs_null_content",
                    summary = Array.Empty<object>(),
                    content = (object?)null,
                    encrypted_content = (string?)null
                },
                new
                {
                    type = "message",
                    id = "msg_end_turn",
                    role = "assistant",
                    end_turn = true,
                    content = new object[] { new { type = "text", text = "checking files" } }
                },
                new
                {
                    type = "mcp_list_tools",
                    id = "mcpl_1",
                    server_label = "fs",
                    tools = new object[] { new { name = "read_file" } }
                },
                new
                {
                    type = "mcp_call",
                    id = "mcp_1",
                    server_label = "fs",
                    name = "read_file",
                    arguments = "{\"path\":\"README.md\"}",
                    output = "ok",
                    status = "completed"
                },
                new
                {
                    type = "file_search_call",
                    id = "fs_1",
                    queries = new[] { "program" },
                    status = "completed"
                },
                new
                {
                    type = "code_interpreter_call",
                    id = "ci_1",
                    container_id = "cntr_1",
                    code = "print(1)",
                    status = "completed"
                }
            }
        });

        var restriction = await guard.ResolveRequestAsync("key:codex-test", payload, CancellationToken.None);
        restriction.Should().BeNull();
    }

    [Fact]
    public void Protocol_bridge_handles_hybrid_chat_content_no_arg_tools_text_docs_and_completed_only_sse()
    {
        // 1. dsh: 非标准/混合 Chat 内容块 + JSON object arguments + 无参函数空字符串 arguments 归一化
        var hybridChatRequest = JsonSerializer.Serialize(new
        {
            model = "gpt-5.4",
            messages = new object[]
            {
                new
                {
                    role = "user",
                    content = new object[]
                    {
                        new { type = "input_text", text = "hello" },
                        new { type = "file", file = new { filename = "note.txt", file_data = "data:text/plain;base64,aGk=" } }
                    }
                },
                new
                {
                    role = "assistant",
                    content = new object[]
                    {
                        new { type = "thinking", thinking = "internal thought" },
                        new { type = "output_text", text = "calling tool" },
                        new { type = "refusal", refusal = "partial note" }
                    },
                    tool_calls = new object[]
                    {
                        new
                        {
                            id = "call_obj_args",
                            type = "function",
                            function = new { name = "get_status", arguments = new { verbose = true } }
                        }
                    }
                }
            }
        });

        var responsesReq = ProxyProtocolBridge.ConvertChatRequestToResponses(hybridChatRequest, "gpt-5.4", enableStreaming: false);
        using (var doc = JsonDocument.Parse(responsesReq))
        {
            var fc = doc.RootElement.GetProperty("input").EnumerateArray()
                .Single(i => i.GetProperty("type").GetString() == "function_call");
            fc.GetProperty("arguments").ValueKind.Should().Be(JsonValueKind.String);
            fc.GetProperty("arguments").GetString().Should().Contain("verbose");
        }

        // 无参函数流式与非流式返回空 arguments 时补为 "{}" + output_text.done 兜底
        var noArgSse = string.Join("\n\n",
        [
            "event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"text\":\"done-without-delta\"}",
            "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"call_id\":\"call_empty\",\"name\":\"list_files\",\"arguments\":\"\"}}",
            "event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"output_index\":1,\"arguments\":\"\"}",
            "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}}",
            "data: [DONE]\n"
        ]);
        var chatSse = ProxyProtocolBridge.ConvertResponsesStreamingToChat(noArgSse, "gpt-5.4", 3, 0, 2);
        chatSse.Should().Contain("done-without-delta");
        chatSse.Should().Contain("\"{}\"");

        var noArgJson = """{"id":"resp_ns","status":"completed","model":"gpt-5.4","output":[{"type":"function_call","call_id":"c1","name":"pwd","arguments":""}]}""";
        ProxyProtocolBridge.ConvertResponsesResponseToChat(noArgJson, "gpt-5.4", 1, 0, 1).Should().Contain("\"arguments\":\"{}\"");

        // 2. Claude Code: document (text / content) + compaction + mcp_tool_use/result；响应仅有 output_text.done 或 completed.output
        var anthropicRichReq = JsonSerializer.Serialize(new
        {
            model = "claude-sonnet",
            max_tokens = 256,
            messages = new object[]
            {
                new
                {
                    role = "assistant",
                    content = new object[]
                    {
                        new { type = "compaction", content = "Earlier summary context" },
                        new { type = "mcp_tool_use", id = "mcptu_1", name = "read_file", input = new { path = "a.txt" } }
                    }
                },
                new
                {
                    role = "user",
                    content = new object[]
                    {
                        new { type = "mcp_tool_result", tool_use_id = "mcptu_1", content = "ok" },
                        new { type = "document", title = "spec.md", source = new { type = "text", data = "hello doc" } },
                        new
                        {
                            type = "document",
                            source = new
                            {
                                type = "content",
                                content = new object[] { new { type = "text", text = "sub doc text" } }
                            }
                        }
                    }
                }
            }
        });

        var preparedClaude = ProxyProtocolBridge.PrepareRequestBody("Anthropic", "Responses", anthropicRichReq, "gpt-5.4", enableStreaming: false);
        preparedClaude.Should().Contain("Earlier summary context")
            .And.Contain("hello doc")
            .And.Contain("sub doc text")
            .And.Contain("mcptu_1");

        var completedOnlyState = new ProxyProtocolBridge.ResponsesToAnthropicStreamState { Model = "claude-sonnet" };
        var completedOnlyChunk = ProxyProtocolBridge.ConvertResponsesSseEventToAnthropic(
            "response.completed",
            """{"type":"response.completed","response":{"id":"resp_only","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"from-completed"}]},{"type":"function_call","call_id":"call_fb","name":"bash","arguments":"{\"cmd\":\"pwd\"}"}]}}""",
            completedOnlyState);
        completedOnlyChunk.Should().Contain("from-completed").And.Contain("call_fb").And.Contain("bash");
        completedOnlyState.Core.StopReason.Should().Be("tool_use");
    }

    [Fact]
    public async Task Loopback_responses_stream_ending_without_trailing_blank_line_still_succeeds_at_eof()
    {
        using var listener = new TcpListener(IPAddress.Loopback, 0);
        listener.Start();
        var port = ((IPEndPoint)listener.LocalEndpoint).Port;
        var serverTask = Task.Run(async () =>
        {
            using var socket = await listener.AcceptTcpClientAsync();
            await using var stream = socket.GetStream();
            var buf = new byte[4096];
            _ = await stream.ReadAsync(buf);
            // 故意省略最后一行 response.completed 末尾的 \n\n，模拟代理提前在 EOF 关闭流。
            const string ssePayload =
                "data: {\"type\":\"response.output_text.delta\",\"delta\":\"eof-ok\"}\n\n" +
                "event: response.completed\n" +
                "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_eof\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"eof-ok\"}]}],\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}}";
            var response = $"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\n{ssePayload}";
            var bytes = Encoding.UTF8.GetBytes(response);
            await stream.WriteAsync(bytes);
            await stream.FlushAsync();
        });

        await using var factory = new LoopbackForwardWebApplicationFactory(port);
        using var client = factory.CreateClient();
        using var request = new HttpRequestMessage(HttpMethod.Post, "/v1/responses")
        {
            Content = new StringContent("{\"model\":\"gpt-5.4\",\"stream\":true,\"input\":\"hi\"}", Encoding.UTF8, "application/json")
        };
        request.Headers.Add("Authorization", "Bearer codex-reliability-key");

        var resp = await client.SendAsync(request);
        var body = await resp.Content.ReadAsStringAsync();
        await serverTask;

        resp.StatusCode.Should().Be(HttpStatusCode.OK, body);
        body.Should().Contain("eof-ok");
        body.Should().NotContain("upstream_stream_interrupted");

        await using var scope = factory.Services.CreateAsyncScope();
        var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
        var logs = await db.ProxyUsageLogs.ToListAsync();
        logs.Should().ContainSingle();
        logs[0].Status.Should().Be("success");
        logs[0].InputTokens.Should().Be(12);
        logs[0].OutputTokens.Should().Be(3);
    }

    [Fact]
    public void Codex_normalize_cleans_tool_schemas_item_ids_orphan_outputs_and_history_web_search()
    {
        var longCallId = "call_" + new string('x', 80);
        var longItemId = "custom_" + new string('y', 80) + ":bad";
        var oneOfBranches = Enumerable.Range(0, 8)
            .Select(i => new { @const = $"mode_{i}", description = $"Mode {i}" })
            .ToArray();
        var req = JsonSerializer.Serialize(new
        {
            model = "gpt-5.4",
            service_tier = "fast",
            parallel_tool_calls = true,
            tools = new object[]
            {
                new
                {
                    type = "function",
                    name = "artifact_upload",
                    parameters = new Dictionary<string, object?>
                    {
                        ["type"] = "object",
                        ["$schema"] = "https://json-schema.org/draft/2020-12/schema",
                        ["uniqueItems"] = true,
                        ["properties"] = new Dictionary<string, object?>
                        {
                            ["paths"] = new Dictionary<string, object?>
                            {
                                ["type"] = "array",
                                ["uniqueItems"] = true,
                                ["items"] = new { type = "string", pattern = @"^[^\0]*$" }
                            },
                            ["unicode_pat"] = new { type = "string", pattern = @"^\p{L}+$" },
                            ["huge_bound"] = new { type = "number", maximum = 1e30, minimum = 0 },
                            ["mode"] = new { oneOf = oneOfBranches }
                        }
                    }
                },
                new { type = "web_search_preview" }
            },
            input = new object[]
            {
                new { type = "message", id = "raw_id:1", role = "system", content = new[] { new { type = "input_text", text = "sys" } } },
                new { type = "web_search_call", id = "ws_1", status = "completed", action = new { type = "search", query = "q" } },
                new { type = "function_call", id = longItemId, call_id = longCallId, name = "artifact_upload", arguments = "" },
                new { type = "function_call_output", call_id = longCallId, output = "paired" },
                new { type = "function_call_output", name = "companion_page", output = new object[] { new { type = "input_text", text = "page info" } } },
                new { type = "function_call_output", @namespace = "codex_app", name = "create_thread", output = "<codex_delegation>ok</codex_delegation>" }
            }
        });

        var normalized = ProxyProtocolBridge.NormalizeResponsesBody(req, isCodex: true);
        var root = JsonNode.Parse(normalized)!.AsObject();

        root["service_tier"]!.ToString().Should().Be("priority");
        root["tools"]![1]!["type"]!.ToString().Should().Be("web_search");

        var fnParams = root["tools"]![0]!["parameters"]!.AsObject();
        fnParams.ContainsKey("$schema").Should().BeFalse();
        fnParams.ContainsKey("uniqueItems").Should().BeFalse();
        var props = fnParams["properties"]!.AsObject();
        props["paths"]!.AsObject().ContainsKey("uniqueItems").Should().BeFalse();
        props["paths"]!["items"]!.AsObject().ContainsKey("pattern").Should().BeFalse();
        props["unicode_pat"]!.AsObject().ContainsKey("pattern").Should().BeFalse();
        props["huge_bound"]!.AsObject().ContainsKey("maximum").Should().BeFalse();
        props["huge_bound"]!["minimum"]!.GetValue<int>().Should().Be(0);
        props["mode"]!.AsObject().ContainsKey("oneOf").Should().BeFalse();
        props["mode"]!["enum"]!.AsArray().Should().HaveCount(8);

        var input = root["input"]!.AsArray();
        input[0]!["role"]!.ToString().Should().Be("developer");
        input[0]!["id"]!.ToString().Should().Be("msg_raw_id_1");
        input[2]!["arguments"]!.ToString().Should().Be("{}");
        input[2]!["id"]!.ToString().Length.Should().BeLessThanOrEqualTo(64);
        var shortCallId = input[2]!["call_id"]!.ToString();
        shortCallId.Length.Should().BeLessThanOrEqualTo(64);
        input[3]!["call_id"]!.ToString().Should().Be(shortCallId);
        // 真正的无 call_id 孤立 output 被改写为用户消息，codex_app 委派项保持不变。
        input[4]!["type"]!.ToString().Should().Be("message");
        input[4]!["role"]!.ToString().Should().Be("user");
        input[4]!["content"]![0]!["text"]!.ToString().Should().Contain("companion_page").And.Contain("page info");
        input[5]!["type"]!.ToString().Should().Be("function_call_output");

        // 无 tools 时删除 parallel_tool_calls 并补齐历史 web_search 声明。
        var noToolsReq = """{"input":[{"type":"web_search_call","status":"completed","action":{"type":"search","query":"hi"}}],"parallel_tool_calls":true}""";
        var noToolsNorm = JsonNode.Parse(ProxyProtocolBridge.NormalizeResponsesBody(noToolsReq, isCodex: true))!.AsObject();
        noToolsNorm["tools"]![0]!["type"]!.ToString().Should().Be("web_search");
    }

    [Fact]
    public void Chat_dsh_bridge_fixes_null_reasoning_effort_multi_message_stream_and_nonstream_reasoning()
    {
        var reqJson = JsonSerializer.Serialize(new
        {
            model = "gpt-5.4",
            reasoning_effort = (string?)null,
            messages = new object[]
            {
                new { role = "user", content = "check" },
                new
                {
                    role = "assistant",
                    content = (string?)null,
                    tool_calls = new object[]
                    {
                        new { id = "", type = "function", function = new { name = "list_dir", arguments = "" } }
                    }
                },
                new { role = "tool", tool_call_id = "", content = "a.txt" }
            },
            tools = new object[]
            {
                new { type = "function", function = new { name = "list_dir", parameters = new { type = "object" } } }
            }
        });
        var blankEffortReq = reqJson.Replace("\"reasoning_effort\":null", "\"reasoning_effort\":\"   \"");
        var respReq = JsonNode.Parse(ProxyProtocolBridge.ConvertChatRequestToResponses(blankEffortReq, "gpt-5.4", false))!.AsObject();
        respReq.ContainsKey("reasoning").Should().BeFalse("空白/null reasoning_effort 不能生成无效 reasoning.effort");
        respReq["tools"]![0]!["strict"]!.GetValue<bool>().Should().BeFalse();
        var fcCallId = respReq["input"]![1]!["call_id"]!.ToString();
        fcCallId.Should().NotBeNullOrEmpty();
        respReq["input"]![2]!["call_id"]!.ToString().Should().Be(fcCallId, "无 ID 的 tool_call 与 tool result 应确定性配对");

        // 非流式提取所有 reasoning summary + incomplete(max_output_tokens) → length
        const string nonStreamResp = """
        {
          "id":"resp_multi_reason",
          "model":"gpt-5.4",
          "status":"incomplete",
          "incomplete_details":{"reason":"max_output_tokens"},
          "output":[
            {"type":"reasoning","summary":[{"type":"summary_text","text":"Step 1."},{"type":"summary_text","text":"Step 2."}]},
            {"type":"message","content":[{"type":"output_text","text":"Answer"}]}
          ]
        }
        """;
        var chatNonStream = JsonNode.Parse(ProxyProtocolBridge.ConvertResponsesResponseToChat(nonStreamResp, "gpt-5.4", 1, 0, 2))!;
        chatNonStream["choices"]![0]!["message"]!["reasoning_content"]!.ToString().Should().Be("Step 1.Step 2.");
        chatNonStream["choices"]![0]!["finish_reason"]!.ToString().Should().Be("length");

        // 流式多段 message（commentary 带 delta，第二段 final_answer 仅在 output_item.done 给正文）不可丢弃第二段！
        var streamState = new ResponsesToChatStreamState { Model = "gpt-5.4" };
        var sse1 = ProxyProtocolBridge.ConvertResponsesStreamingToChat(
            "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\"}}\n\n" +
            "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"delta\":\"Preamble \"}\n\n" +
            "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"Preamble \"}]}}\n\n" +
            "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"msg_2\",\"type\":\"message\",\"role\":\"assistant\"}}\n\n" +
            "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"id\":\"msg_2\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"Final answer\"}]}}\n\n" +
            "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n",
            streamState);
        sse1.Should().Contain("Preamble ").And.Contain("Final answer");
    }

    [Fact]
    public void Claude_bridge_aligns_tool_results_fixes_tool_input_and_serializes_concurrent_tools()
    {
        var claudeReq = JsonNode.Parse("""
        {
          "model": "claude-sonnet",
          "speed": "fast",
          "system": [{"type":"text","text":"Real system prompt"},{"type":"text","text":"x-anthropic-billing-header: abc"}],
          "tools": [{"name":"read","input_schema":{"type":"object"}}],
          "messages": [
            {
              "role": "assistant",
              "content": [
                {"type":"tool_use","id":"call_1","name":"read","input":{"p":"a"}},
                {"type":"tool_use","id":"call_2","name":"read","input":{"p":"b"}}
              ]
            },
            {
              "role": "user",
              "content": [
                {"type":"tool_result","tool_use_id":"call_2","content":"res_2"},
                {"type":"text","text":"note"},
                {"type":"tool_result","tool_use_id":"call_1","content":"res_1"}
              ]
            }
          ]
        }
        """)!.AsObject();
        var convertedReq = JsonNode.Parse(ProxyProtocolBridge.BuildResponsesRequestFromAnthropic(claudeReq, "gpt-5.4", false))!;
        convertedReq["instructions"]!.ToString().Should().Be("Real system prompt");
        convertedReq["service_tier"]!.ToString().Should().Be("priority");
        convertedReq["tools"]![0]!["strict"]!.GetValue<bool>().Should().BeFalse();
        var reqInput = convertedReq["input"]!.AsArray();
        reqInput[2]!["call_id"]!.ToString().Should().Be("call_1", "逆序 tool_result 应按 tool_use 顺序重排");
        reqInput[3]!["type"]!.ToString().Should().Be("message", "非 tool_result 文本应保持原插槽位置");
        reqInput[4]!["call_id"]!.ToString().Should().Be("call_2");

        // 非流式 empty/non-object arguments 必须降级为空对象 {} 且 sanitize id
        const string badArgsResp = """{"id":"resp_a","model":"gpt-5.4","status":"completed","output":[{"type":"function_call","call_id":"call:1/2","name":"read","arguments":""}]}""";
        var claudeNonStream = JsonNode.Parse(ProxyProtocolBridge.BuildAnthropicResponseFromResponses(badArgsResp, "gpt-5.4", 1, 0, 1))!;
        claudeNonStream["content"]![0]!["id"]!.ToString().Should().Be("call_1_2");
        claudeNonStream["content"]![0]!["input"]!.AsObject().Count.Should().Be(0);

        // 流式多个并行 tool_use 时必须严格先关闭前一个 content_block_stop 再开启下一个 content_block_start
        var anthState = new ProxyProtocolBridge.ResponsesToAnthropicStreamState { Model = "claude-sonnet" };
        var sseOut = new StringBuilder();
        sseOut.Append(ProxyProtocolBridge.ConvertResponsesSseEventToAnthropic("response.output_item.added",
            """{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"read"}}""", anthState));
        sseOut.Append(ProxyProtocolBridge.ConvertResponsesSseEventToAnthropic("response.output_item.added",
            """{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"call_2","name":"write"}}""", anthState));
        sseOut.Append(ProxyProtocolBridge.ConvertResponsesSseEventToAnthropic("response.function_call_arguments.delta",
            """{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"a\":1}"}""", anthState));
        sseOut.Append(ProxyProtocolBridge.ConvertResponsesSseEventToAnthropic("response.function_call_arguments.delta",
            """{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"b\":2}"}""", anthState));
        sseOut.Append(ProxyProtocolBridge.ConvertResponsesSseEventToAnthropic("response.output_item.done",
            """{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"read","arguments":"{\"a\":1}"}}""", anthState));
        sseOut.Append(ProxyProtocolBridge.ConvertResponsesSseEventToAnthropic("response.output_item.done",
            """{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"call_2","name":"write","arguments":"{\"b\":2}"}}""", anthState));
        var sseStr = sseOut.ToString();
        var stop0 = sseStr.IndexOf("\"type\":\"content_block_stop\",\"index\":0", StringComparison.Ordinal);
        var start1 = sseStr.IndexOf("\"type\":\"content_block_start\",\"index\":1", StringComparison.Ordinal);
        stop0.Should().BeGreaterThanOrEqualTo(0);
        start1.Should().BeGreaterThan(stop0, "Anthropic SSE 必须先结束 block 0 再开始 block 1");
        sseStr.Should().Contain("\"partial_json\":\"{\\u0022b\\u0022:2}\"");
    }

    private static async Task SendWsJsonAsync(WebSocket ws, string json)
    {
        var bytes = Encoding.UTF8.GetBytes(json);
        await ws.SendAsync(new ArraySegment<byte>(bytes), WebSocketMessageType.Text, true, CancellationToken.None);
    }

    private static async Task ReceiveUntilTerminalEventAsync(WebSocket ws)
    {
        var buffer = new byte[4096];
        using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));
        while (!cts.IsCancellationRequested)
        {
            using var ms = new MemoryStream();
            WebSocketReceiveResult result;
            do
            {
                result = await ws.ReceiveAsync(new ArraySegment<byte>(buffer), cts.Token);
                if (result.MessageType == WebSocketMessageType.Close)
                {
                    return;
                }

                ms.Write(buffer, 0, result.Count);
            } while (!result.EndOfMessage);

            var payload = Encoding.UTF8.GetString(ms.ToArray());
            using var doc = JsonDocument.Parse(payload);
            if (doc.RootElement.TryGetProperty("type", out var typeProp)
                && typeProp.GetString() is "response.completed" or "response.incomplete" or "response.failed" or "error")
            {
                return;
            }
        }
    }
}

internal sealed class ReliabilityTestWebApplicationFactory(IProxyForwardService forwardService) : WebApplicationFactory<Program>
{
    private readonly string _databasePath = Path.Combine(Path.GetTempPath(), $"aitool-codex-reliability-{Guid.NewGuid():N}.db");

    protected override void ConfigureWebHost(IWebHostBuilder builder)
    {
        builder.UseEnvironment("Testing");
        builder.ConfigureServices(services =>
        {
            IntegrationTestDbHelper.ReplaceWithSqlSugar(services, _databasePath);
            services.RemoveAll<IProxyForwardService>();
            services.AddSingleton(forwardService);
        });
    }

    protected override void ConfigureClient(HttpClient client)
    {
        base.ConfigureClient(client);
        using var scope = Services.CreateScope();
        var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
        SqlSugarSetup.InitializeDatabase(db.Client);

        var siteId = Guid.Parse("abababab-abab-abab-abab-abababababab");
        var keyRaw = "codex-reliability-key";
        db.Sites.Add(new Site
        {
            Id = siteId,
            Name = "Codex WS Site",
            BaseUrl = "https://chatgpt.com/backend-api/codex",
            ApiKey = "site-codex-key",
            ProtocolType = "Responses",
            SupportsResponses = true,
            ManagedSource = "Codex",
            IsEnabled = true
        });
        db.ProxyAccessKeys.Add(new ProxyAccessKey
        {
            Id = Guid.Parse("cdcdcdcd-cdcd-cdcd-cdcd-cdcdcdcdcdcd"),
            KeyName = "codex-ws-key",
            PlainKey = keyRaw,
            AccessKeyHash = Convert.ToHexString(SHA256.HashData(Encoding.UTF8.GetBytes(keyRaw))),
            MaskedValue = "sk-***codex",
            IsEnabled = true
        });
        db.ProxyRouteEntries.Add(new ProxyRouteEntry { EntryName = "gpt-5.4" });
        db.ProxyRouteRules.Add(new ProxyRouteRule
        {
            Id = Guid.Parse("efefefef-efef-efef-efef-efefefefefef"),
            ExternalModelName = "gpt-5.4",
            UpstreamModelName = "gpt-5.4",
            SiteId = siteId,
            SiteModelName = "gpt-5.4",
            IsEnabled = true
        });
        db.Client.Deleteable<SystemRuntimeSettings>().Where(x => x.Id == 1).ExecuteCommand();
        db.SystemRuntimeSettings.Add(new SystemRuntimeSettings
        {
            Id = 1,
            ProxyRequestTimeoutSeconds = 15,
            ProxyRetryCount = 0,
            DetectionRequestTimeoutSeconds = 30,
            DetectionRetryCount = 0,
            DetectionConcurrency = 1,
            CircuitBreakerFailureThreshold = 5,
            CircuitBreakerRecoveryMinutes = 2,
            UsageLogRetentionDays = 7,
            UsageLogAutoCleanupEnabled = true
        });
        db.SaveChangesAsync().GetAwaiter().GetResult();
    }
}

internal sealed class WsSequenceProxyForwardService(IReadOnlyList<string[]>? turns = null) : IProxyForwardService
{
    private int _turnIndex;
    public List<ProxyForwardRequest> Requests { get; } = [];

    public Task<ProxyForwardResult> ForwardAsync(ProxyForwardRequest request, CancellationToken cancellationToken = default)
        => Task.FromResult(new ProxyForwardResult { Success = true, StatusCode = 200, ResponseBody = "{}" });

    public async Task<ProxyForwardResult> ForwardStreamingAsync(
        ProxyForwardRequest request,
        Func<string, CancellationToken, Task> onSseDataAsync,
        CancellationToken cancellationToken = default)
    {
        Requests.Add(new ProxyForwardRequest
        {
            TargetBaseUrl = request.TargetBaseUrl,
            ProtocolType = request.ProtocolType,
            TargetModelName = request.TargetModelName,
            RequestBody = request.RequestBody,
            PreparedRequestBody = request.PreparedRequestBody,
            ForwardHeaders = new Dictionary<string, string>(request.ForwardHeaders, StringComparer.OrdinalIgnoreCase)
        });

        var index = Math.Min(_turnIndex++, (turns?.Count ?? 1) - 1);
        var lines = turns is { Count: > 0 } ? turns[index] : [];
        foreach (var line in lines)
        {
            await onSseDataAsync(line, cancellationToken);
        }

        return new ProxyForwardResult
        {
            Success = true,
            StatusCode = 200,
            ResponseBody = string.Join("\n", lines),
            InputTokens = 10,
            OutputTokens = 5,
            IsStreaming = true,
            HasStartedStreaming = true
        };
    }
}

internal sealed class LoopbackForwardWebApplicationFactory(int port) : WebApplicationFactory<Program>
{
    private readonly string _databasePath = Path.Combine(Path.GetTempPath(), $"aitool-codex-eof-{Guid.NewGuid():N}.db");

    private sealed class LoopbackCredentialResolver : IForwardCredentialResolver
    {
        public Task<ForwardCredentialLease> ResolveAsync(ProxyForwardRequest request, CancellationToken cancellationToken = default)
            => Task.FromResult(new ForwardCredentialLease("synthetic"));
    }

    private sealed class LoopbackNetworkResolver : IForwardNetworkPolicyResolver
    {
        public Task<ForwardNetworkPolicyResolution> ResolveAsync(ProxyForwardRequest request, CancellationToken cancellationToken = default)
            => Task.FromResult(new ForwardNetworkPolicyResolution(AITool.Application.Networking.ResolvedNetworkConfiguration.Legacy, "loopback-test", true));
    }

    protected override void ConfigureWebHost(IWebHostBuilder builder)
    {
        builder.UseEnvironment("Testing");
        builder.ConfigureServices(services =>
        {
            IntegrationTestDbHelper.ReplaceWithSqlSugar(services, _databasePath);
            services.RemoveAll<IForwardCredentialResolver>();
            services.AddSingleton<IForwardCredentialResolver, LoopbackCredentialResolver>();
            services.RemoveAll<IForwardNetworkPolicyResolver>();
            services.AddSingleton<IForwardNetworkPolicyResolver, LoopbackNetworkResolver>();
        });
    }

    protected override void ConfigureClient(HttpClient client)
    {
        base.ConfigureClient(client);
        using var scope = Services.CreateScope();
        var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
        SqlSugarSetup.InitializeDatabase(db.Client);

        var siteId = Guid.Parse("12121212-1212-1212-1212-121212121212");
        const string keyRaw = "codex-reliability-key";
        db.Sites.Add(new Site
        {
            Id = siteId,
            Name = "Loopback Responses Site",
            BaseUrl = $"http://127.0.0.1:{port}",
            ApiKey = "site-loopback-key",
            ProtocolType = "Responses",
            SupportsResponses = true,
            IsEnabled = true
        });
        db.ProxyAccessKeys.Add(new ProxyAccessKey
        {
            Id = Guid.Parse("34343434-3434-3434-3434-343434343434"),
            KeyName = "loopback-key",
            PlainKey = keyRaw,
            AccessKeyHash = Convert.ToHexString(SHA256.HashData(Encoding.UTF8.GetBytes(keyRaw))),
            MaskedValue = "sk-***loop",
            IsEnabled = true
        });
        db.ProxyRouteEntries.Add(new ProxyRouteEntry { EntryName = "gpt-5.4" });
        db.ProxyRouteRules.Add(new ProxyRouteRule
        {
            Id = Guid.Parse("56565656-5656-5656-5656-565656565656"),
            ExternalModelName = "gpt-5.4",
            UpstreamModelName = "gpt-5.4",
            SiteId = siteId,
            SiteModelName = "gpt-5.4",
            IsEnabled = true
        });
        db.Client.Deleteable<SystemRuntimeSettings>().Where(x => x.Id == 1).ExecuteCommand();
        db.SystemRuntimeSettings.Add(new SystemRuntimeSettings
        {
            Id = 1,
            ProxyRequestTimeoutSeconds = 15,
            ProxyRetryCount = 0,
            DetectionRequestTimeoutSeconds = 30,
            DetectionRetryCount = 0,
            DetectionConcurrency = 1,
            CircuitBreakerFailureThreshold = 5,
            CircuitBreakerRecoveryMinutes = 2,
            UsageLogRetentionDays = 7,
            UsageLogAutoCleanupEnabled = true
        });
        db.SaveChangesAsync().GetAwaiter().GetResult();
    }
}
