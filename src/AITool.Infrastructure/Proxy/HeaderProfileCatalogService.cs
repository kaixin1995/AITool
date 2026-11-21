using System.Collections.Concurrent;
using System.Text.Json;
using AITool.Application.Google;
using AITool.Application.Kimi;
using AITool.Application.Proxy;
using AITool.Domain.Sites;
using Microsoft.Extensions.Hosting;
using Microsoft.Extensions.Logging;

namespace AITool.Infrastructure.Proxy;

/// <summary>
/// 请求头模板方案本地文件目录服务（直接读写 client-header-profiles.json，脱离数据库存储）。
/// </summary>
public sealed class HeaderProfileCatalogService : IHeaderProfileCatalogService
{
    private const string CatalogFileName = "client-header-profiles.json";

    private static readonly JsonSerializerOptions JsonOptions = new()
    {
        WriteIndented = true,
        PropertyNameCaseInsensitive = true
    };

    private readonly string _catalogPath;
    private readonly string _templateCatalogPath;
    private readonly ILogger<HeaderProfileCatalogService>? _logger;
    /// <summary>
    /// 文件写入串行锁。必须是 static：同一进程可能存在多个宿主实例（如集成测试的并行
    /// WebApplicationFactory）共享同一个 catalog 文件，实例级锁无法跨实例互斥，
    /// 并发写会在 Windows 上抛 IOException。
    /// </summary>
    private static readonly SemaphoreSlim _fileLock = new(1, 1);

    private List<HeaderProfile>? _memoryCache;

    public HeaderProfileCatalogService(IHostEnvironment environment, ILogger<HeaderProfileCatalogService>? logger = null)
    {
        _catalogPath = Path.Combine(AppDomain.CurrentDomain.BaseDirectory, CatalogFileName);
        _templateCatalogPath = Path.Combine(environment.ContentRootPath, CatalogFileName);
        _logger = logger;
    }

    /// <inheritdoc />
    public async Task<IReadOnlyList<HeaderProfile>> GetAllAsync(CancellationToken cancellationToken = default)
    {
        var profiles = await LoadOrInitializeAsync(cancellationToken);
        return profiles.OrderByDescending(x => x.IsBuiltIn).ThenBy(x => x.SortOrder).ThenBy(x => x.Key).ToList();
    }

    /// <inheritdoc />
    public async Task<HeaderProfile?> GetByIdAsync(Guid id, CancellationToken cancellationToken = default)
    {
        var profiles = await LoadOrInitializeAsync(cancellationToken);
        return profiles.FirstOrDefault(x => x.Id == id);
    }

    /// <inheritdoc />
    public async Task<HeaderProfile?> GetByKeyAsync(string key, CancellationToken cancellationToken = default)
    {
        if (string.IsNullOrWhiteSpace(key)) return null;
        var profiles = await LoadOrInitializeAsync(cancellationToken);
        return profiles.FirstOrDefault(x => string.Equals(x.Key, key.Trim(), StringComparison.OrdinalIgnoreCase));
    }

    /// <inheritdoc />
    public async Task<IReadOnlyDictionary<string, string>> GetActiveProfilesDictionaryAsync(CancellationToken cancellationToken = default)
    {
        var profiles = await LoadOrInitializeAsync(cancellationToken);
        var dict = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        foreach (var p in profiles.Where(x => x.IsEnabled && !string.IsNullOrWhiteSpace(x.HeadersJson)))
        {
            dict[p.Key] = p.HeadersJson!;
        }
        return dict;
    }

    /// <inheritdoc />
    public async Task<HeaderProfile> CreateAsync(HeaderProfile profile, CancellationToken cancellationToken = default)
    {
        await _fileLock.WaitAsync(cancellationToken);
        try
        {
            var profiles = await LoadInternalAsync(cancellationToken);
            if (profiles.Any(x => string.Equals(x.Key, profile.Key.Trim(), StringComparison.OrdinalIgnoreCase)))
            {
                throw new InvalidOperationException($"方案标识 Key '{profile.Key}' 已存在");
            }

            profile.Id = profile.Id == Guid.Empty ? Guid.NewGuid() : profile.Id;
            profile.CreatedAt = DateTimeOffset.UtcNow;
            profile.UpdatedAt = null;
            profiles.Add(profile);

            await SaveInternalAsync(profiles, cancellationToken);
            _memoryCache = profiles;
            return profile;
        }
        finally
        {
            _fileLock.Release();
        }
    }

    /// <inheritdoc />
    public async Task<HeaderProfile?> UpdateAsync(Guid id, Action<HeaderProfile> updateAction, CancellationToken cancellationToken = default)
    {
        await _fileLock.WaitAsync(cancellationToken);
        try
        {
            var profiles = await LoadInternalAsync(cancellationToken);
            var target = profiles.FirstOrDefault(x => x.Id == id);
            if (target == null)
            {
                return null;
            }

            updateAction(target);
            target.UpdatedAt = DateTimeOffset.UtcNow;

            await SaveInternalAsync(profiles, cancellationToken);
            _memoryCache = profiles;
            return target;
        }
        finally
        {
            _fileLock.Release();
        }
    }

    /// <inheritdoc />
    public async Task<bool> DeleteAsync(Guid id, CancellationToken cancellationToken = default)
    {
        await _fileLock.WaitAsync(cancellationToken);
        try
        {
            var profiles = await LoadInternalAsync(cancellationToken);
            var target = profiles.FirstOrDefault(x => x.Id == id);
            if (target == null)
            {
                return false;
            }

            if (target.IsBuiltIn)
            {
                throw new InvalidOperationException("系统内置预设方案不支持删除，如不需要可将其停用");
            }

            profiles.Remove(target);
            await SaveInternalAsync(profiles, cancellationToken);
            _memoryCache = profiles;
            return true;
        }
        finally
        {
            _fileLock.Release();
        }
    }

    /// <inheritdoc />
    public async Task<IReadOnlyList<HeaderProfile>> ResetBuiltInsAsync(CancellationToken cancellationToken = default)
    {
        await _fileLock.WaitAsync(cancellationToken);
        try
        {
            var profiles = await LoadInternalAsync(cancellationToken);
            var defaults = GetDefaultBuiltInProfiles();

            // 保留所有用户自定义的方案
            var customs = profiles.Where(x => !x.IsBuiltIn).ToList();

            // 用默认的内置方案替换
            var merged = defaults.Concat(customs).ToList();

            await SaveInternalAsync(merged, cancellationToken);
            _memoryCache = merged;
            return merged.OrderByDescending(x => x.IsBuiltIn).ThenBy(x => x.SortOrder).ThenBy(x => x.Key).ToList();
        }
        finally
        {
            _fileLock.Release();
        }
    }

    private async Task<List<HeaderProfile>> LoadOrInitializeAsync(CancellationToken cancellationToken)
    {
        if (_memoryCache != null)
        {
            return _memoryCache;
        }

        await _fileLock.WaitAsync(cancellationToken);
        try
        {
            if (_memoryCache != null)
            {
                return _memoryCache;
            }

            var profiles = await LoadInternalAsync(cancellationToken);
            _memoryCache = profiles;
            return profiles;
        }
        finally
        {
            _fileLock.Release();
        }
    }

    private async Task<List<HeaderProfile>> LoadInternalAsync(CancellationToken cancellationToken)
    {
        var targetFile = File.Exists(_catalogPath) ? _catalogPath : (File.Exists(_templateCatalogPath) ? _templateCatalogPath : null);

        if (targetFile != null)
        {
            try
            {
                var json = await File.ReadAllTextAsync(targetFile, cancellationToken);
                if (!string.IsNullOrWhiteSpace(json))
                {
                    var list = JsonSerializer.Deserialize<List<HeaderProfile>>(json, JsonOptions);
                    if (list != null && list.Count > 0)
                    {
                        // 确保全部内置预设均存在（新版本新增预设如 CodexVsCode/ZCode 时自动补齐，并清理由旧版本下线的预设）
                        EnsureBuiltInDefaults(list);
                        return list;
                    }
                }
                throw new JsonException("The existing header catalog is empty or invalid.");
            }
            catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested) { throw; }
            catch (Exception ex)
            {
                // Never destroy customized headers by silently overwriting a corrupt catalog.
                _logger?.LogError(ex, "读取请求头配置文件 {Path} 异常；保留原文件并拒绝覆盖", targetFile);
                throw new InvalidOperationException("The header catalog could not be read; restore the file from a backup before editing.");
            }
        }

        // 初始化默认配置
        var defaults = GetDefaultBuiltInProfiles();
        try
        {
            await SaveInternalAsync(defaults, cancellationToken);
        }
        catch (Exception ex) when (!cancellationToken.IsCancellationRequested)
        {
            // 并发初始化竞争（多个宿主实例共享同一目录，如测试并行工厂）：
            // 写入失败通常意味着另一实例已抢先写出文件，尝试直接读取现成配置。
            _logger?.LogWarning(ex, "写入默认请求头配置 {Path} 失败，尝试读取并发实例写入的文件", _catalogPath);
            if (File.Exists(_catalogPath))
            {
                try
                {
                    var json = await File.ReadAllTextAsync(_catalogPath, cancellationToken);
                    var list = JsonSerializer.Deserialize<List<HeaderProfile>>(json, JsonOptions);
                    if (list is { Count: > 0 })
                    {
                        EnsureBuiltInDefaults(list);
                        return list;
                    }
                }
                catch (Exception readEx)
                {
                    _logger?.LogWarning(readEx, "读取并发实例写入的 {Path} 失败", _catalogPath);
                }
            }

            throw;
        }

        return defaults;
    }

    private async Task SaveInternalAsync(List<HeaderProfile> profiles, CancellationToken cancellationToken)
    {
        try
        {
            var dir = Path.GetDirectoryName(_catalogPath);
            if (!string.IsNullOrWhiteSpace(dir) && !Directory.Exists(dir))
            {
                Directory.CreateDirectory(dir);
            }

            var json = JsonSerializer.Serialize(profiles, JsonOptions);
            var tempPath = _catalogPath + "." + Guid.NewGuid().ToString("N") + ".tmp";
            await File.WriteAllTextAsync(tempPath, json, cancellationToken);
            try
            {
                File.Move(tempPath, _catalogPath, overwrite: true);
            }
            catch
            {
                await File.WriteAllTextAsync(_catalogPath, json, cancellationToken);
                try { File.Delete(tempPath); } catch { }
            }
        }
        catch (Exception ex)
        {
            _logger?.LogError(ex, "写入请求头配置文件 {Path} 失败", _catalogPath);
            throw;
        }
    }

    private static void EnsureBuiltInDefaults(List<HeaderProfile> list)
    {
        // 清理已下线的内置预设死条目（GeminiCLI 接入方式已移除；仅清内置项，用户自定义 Key 同名不受影响）。
        // 仅从内存列表移除，文件在下次任意写操作时自然重写为干净版本。
        list.RemoveAll(x => x.IsBuiltIn && string.Equals(x.Key, "GeminiCli", StringComparison.OrdinalIgnoreCase));

        var defaults = GetDefaultBuiltInProfiles();
        foreach (var def in defaults)
        {
            var existing = list.FirstOrDefault(x => string.Equals(x.Key, def.Key, StringComparison.OrdinalIgnoreCase));
            if (existing == null)
            {
                list.Add(def);
            }
            else if (existing.IsBuiltIn)
            {
                // 同步内置预设的名称、排序与描述
                existing.Name = def.Name;
                existing.Description = def.Description;
                existing.SortOrder = def.SortOrder;
                // CLI's old release had only a UA. Upgrade only that exact known default;
                // the generic legacy substring heuristics must not overwrite edited CLI profiles.
                if (string.Equals(existing.Key, ClientEmulationConstants.Antigravity, StringComparison.OrdinalIgnoreCase))
                {
                    if (string.IsNullOrWhiteSpace(existing.HeadersJson) || (existing.UpdatedAt is null && IsLegacyAntigravityCliDefault(existing.HeadersJson)))
                        existing.HeadersJson = def.HeadersJson;
                    continue;
                }
                // Desktop is also user-editable; old generic header heuristics must not reset it.
                if (string.Equals(existing.Key, ClientEmulationConstants.AntigravityDesktop, StringComparison.OrdinalIgnoreCase))
                {
                    if (string.IsNullOrWhiteSpace(existing.HeadersJson)) existing.HeadersJson = def.HeadersJson;
                    continue;
                }
                // 若内置请求头发生升级且用户未修改过，同步最新请求头
                // （各标记为对应预设旧版本的特征值；Kimi 预设旧版曾用 claude-cli UA，升级后指纹换为 KimiCLI/{版本}，
                //   后续版本升级时需把 outgoing 版本串追加为标记）
                if (string.IsNullOrWhiteSpace(existing.HeadersJson)
                    || existing.HeadersJson.Contains("codex_cli_rs")
                    || existing.HeadersJson.Contains("opencode/1.15.0")
                    || existing.HeadersJson.Contains("antigravity/1.10.4")
                    || existing.HeadersJson.Contains("x-goog-api-client")
                    || existing.HeadersJson.Contains("claude-cli/2.1.161")
                    || existing.HeadersJson.Contains("Codex Desktop/0.149.0"))
                {
                    existing.HeadersJson = def.HeadersJson;
                }

                // WorkBuddy 内置预设存量回填：仅补缺失的 X-AITool-Force-Stream 内部标记，保留用户已编辑的其他头及显式 false 开关
                if (string.Equals(existing.Key, ClientEmulationConstants.WorkBuddy, StringComparison.OrdinalIgnoreCase))
                {
                    EnsureBuiltInHeaderPresent(existing, ProxyForwardService.ForceStreamHeader, "true");
                }
            }
        }
    }

    /// <summary>
    /// 为内置方案的 HeadersJson 补充缺失的头键值对。
    /// 仅在键不存在时追加；若键已存在（含显式 false 或空值）、HeadersJson 为空、反序列化结果为 null 或 JSON 非法，均不作改动并返回 false。
    /// </summary>
    internal static bool EnsureBuiltInHeaderPresent(HeaderProfile profile, string name, string value)
    {
        if (profile == null || string.IsNullOrWhiteSpace(name) || string.IsNullOrWhiteSpace(profile.HeadersJson))
        {
            return false;
        }

        try
        {
            var headers = JsonSerializer.Deserialize<Dictionary<string, string>>(profile.HeadersJson, JsonOptions);
            if (headers == null)
            {
                return false;
            }

            var comparer = StringComparer.OrdinalIgnoreCase;
            var dict = new Dictionary<string, string>(headers, comparer);
            if (dict.ContainsKey(name))
            {
                return false;
            }

            dict[name] = value;
            profile.HeadersJson = JsonSerializer.Serialize(dict, JsonOptions);
            return true;
        }
        catch
        {
            return false;
        }
    }

    private static bool IsLegacyAntigravityCliDefault(string json)
    {
        try
        {
            var parsed = JsonSerializer.Deserialize<Dictionary<string, string>>(json);
            return parsed is { Count: 1 } && parsed.Any(x =>
                x.Key.Equals("User-Agent", StringComparison.OrdinalIgnoreCase)
                && string.Equals(x.Value, "antigravity/cli/1.1.20 (aidev_client; os_type=windows; arch=amd64; cl=970154694; auth_method=consumer)", StringComparison.Ordinal));
        }
        catch (JsonException) { return false; }
    }

    public static List<HeaderProfile> GetDefaultBuiltInProfiles()
    {
        return
        [
            new HeaderProfile
            {
                Id = Guid.Parse("10000000-0000-0000-0000-000000000009"),
                Key = ClientEmulationConstants.ClaudeCodeDesktop,
                Name = "Claude Code Desktop",
                Description = "Claude Code Desktop 客户端请求头（基于实际请求）",
                HeadersJson = JsonSerializer.Serialize(ClientEmulationEngine.ClaudeDesktopHeaders(), JsonOptions),
                IsBuiltIn = true,
                IsEnabled = true,
                SortOrder = 2,
                CreatedAt = DateTimeOffset.UtcNow
            },
            new HeaderProfile
            {
                Id = Guid.Parse("10000000-0000-0000-0000-000000000001"),
                Key = ClientEmulationConstants.OpenCode,
                Name = "OpenCode CLI 终端",
                Description = "OpenCode CLI 终端工具官方特征指纹",
                HeadersJson = JsonSerializer.Serialize(new Dictionary<string, string>
                {
                    ["User-Agent"] = "opencode/1.18.18 ai-sdk/provider-utils/4.0.23 runtime/node.js/24",
                    ["x-session-affinity"] = "ses_${nanoid:20}",
                    ["x-session-id"] = "ses_${nanoid:20}",
                    ["x-opencode-client"] = "cli",
                    ["x-opencode-project"] = "global",
                    ["x-opencode-request"] = "msg_${nanoid:12}",
                }, JsonOptions),
                IsBuiltIn = true,
                IsEnabled = true,
                SortOrder = 1,
                CreatedAt = DateTimeOffset.UtcNow
            },
            new HeaderProfile
            {
                Id = Guid.Parse("10000000-0000-0000-0000-000000000002"),
                Key = ClientEmulationConstants.ClaudeCode,
                Name = "Claude Code 官方命令行",
                Description = "Anthropic Claude Code CLI 官方特征指纹",
                HeadersJson = JsonSerializer.Serialize(new Dictionary<string, string>
                {
                    ["User-Agent"] = "claude-cli/2.1.241 (external, claude-vscode, agent-sdk/0.3.241)",
                    ["X-Claude-Code-Session-Id"] = "${guid}",
                    ["X-Stainless-Arch"] = "x64",
                    ["X-Stainless-Lang"] = "js",
                    ["X-Stainless-OS"] = "Windows",
                    ["X-Stainless-Package-Version"] = "0.112.1",
                    ["X-Stainless-Retry-Count"] = "0",
                    ["X-Stainless-Runtime"] = "node",
                    ["X-Stainless-Runtime-Version"] = "v26.3.0",
                    ["X-Stainless-Timeout"] = "600",
                    ["anthropic-beta"] = "claude-code-20250219,context-1m-2025-08-07,interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,mid-conversation-system-2026-04-07,advanced-tool-use-2025-11-20,effort-2025-11-24",
                    ["anthropic-dangerous-direct-browser-access"] = "true",
                    ["anthropic-version"] = "2023-06-01",
                    ["x-app"] = "cli",
                }, JsonOptions),
                IsBuiltIn = true,
                IsEnabled = true,
                SortOrder = 2,
                CreatedAt = DateTimeOffset.UtcNow
            },
            new HeaderProfile
            {
                Id = Guid.Parse("10000000-0000-0000-0000-000000000003"),
                Key = ClientEmulationConstants.CodexCli,
                Name = "Codex Desktop 官方客户端 (默认)",
                Description = "OpenAI Codex Desktop 客户端真实特征指纹",
                HeadersJson = JsonSerializer.Serialize(new Dictionary<string, string>
                {
                    ["User-Agent"] = "Codex Desktop/0.153.3 (Windows 10.0.19045; x86_64) unknown (Codex Desktop; 26.818.61809)",
                    ["Originator"] = "Codex Desktop",
                    ["Session-Id"] = "${guid}",
                    ["Thread-Id"] = "${guid}",
                    ["X-Client-Request-Id"] = "${guid}",
                    ["X-Codex-Beta-Features"] = "remote_compaction_v2",
                    ["X-Codex-Turn-Metadata"] = "{\"installation_id\":\"${guid}\",\"session_id\":\"${guid}\",\"thread_id\":\"${guid}\",\"agent_name\":\"/root\",\"turn_id\":\"${guid}\",\"window_id\":\"${guid}:0\",\"request_kind\":\"turn\",\"root_turn_id\":\"${guid}\",\"thread_source\":\"user\",\"sandbox\":\"none\",\"sandbox_mode\":\"danger-full-access\",\"auto_review_enabled\":false,\"node_repl_auto_review_required\":false,\"node_repl_disabled\":false,\"turn_started_at_unix_ms\":${timestamp_ms},\"workspace_kind\":\"project\"}",
                    ["X-Codex-Window-Id"] = "${guid}:0",
                    ["X-Oai-Attestation"] = "{\"v\":1,\"s\":0,\"t\":\"v1.o2plcnJvcl9jb2RlAWlidW5kbGVfaWRwY29tLm9wZW5haS5jb2RleGFmWE6nAAEBgWV6aC1DTgJlemgtQ04DbUFzaWEvU2hhbmdoYWkEGQu4BQEGeCRmYTYxN2M0Yi0wMzhiLTQwYmMtOTk0OC0xNTE5ZWY2ODQ0NmE\"}"
                }, JsonOptions),
                IsBuiltIn = true,
                IsEnabled = true,
                SortOrder = 3,
                CreatedAt = DateTimeOffset.UtcNow
            },
            new HeaderProfile
            {
                Id = Guid.Parse("10000000-0000-0000-0000-000000000004"),
                Key = ClientEmulationConstants.CodexVsCode,
                Name = "Codex VS Code 插件",
                Description = "OpenAI Codex in VS Code 插件真实特征指纹",
                HeadersJson = JsonSerializer.Serialize(new Dictionary<string, string>
                {
                    ["User-Agent"] = "codex_vscode/0.149.0-alpha.4.1 (Windows 10.0.19045; x86_64) unknown (VS Code; 26.818.41705)",
                    ["Originator"] = "codex_vscode",
                    ["Session-Id"] = "${guid}",
                    ["Thread-Id"] = "${guid}",
                    ["X-Client-Request-Id"] = "${guid}",
                    ["X-Codex-Beta-Features"] = "remote_compaction_v2",
                    ["X-Codex-Turn-Metadata"] = "{\"installation_id\":\"${guid}\",\"session_id\":\"${guid}\",\"thread_id\":\"${guid}\",\"agent_name\":\"/root\",\"turn_id\":\"${guid}\",\"window_id\":\"${guid}:0\",\"request_kind\":\"turn\",\"thread_source\":\"system\",\"sandbox\":\"windows_elevated\",\"sandbox_mode\":\"read-only\",\"auto_review_enabled\":false,\"node_repl_auto_review_required\":false,\"node_repl_disabled\":false,\"turn_started_at_unix_ms\":${timestamp_ms}}",
                    ["X-Codex-Window-Id"] = "${guid}:0"
                }, JsonOptions),
                IsBuiltIn = true,
                IsEnabled = true,
                SortOrder = 4,
                CreatedAt = DateTimeOffset.UtcNow
            },
            new HeaderProfile
            {
                Id = Guid.Parse("10000000-0000-0000-0000-000000000005"),
                Key = ClientEmulationConstants.ZCode,
                Name = "ZCode / GLM 客户端",
                Description = "智谱 GLM / ZCode Electron 客户端真实特征指纹",
                HeadersJson = JsonSerializer.Serialize(new Dictionary<string, string>
                {
                    ["User-Agent"] = "ZCode/3.9.1 ai-sdk/provider-utils/4.0.27 runtime/node.js/24",
                    ["http-referer"] = "https://zcode.z.ai",
                    ["x-client-language"] = "zh-CN",
                    ["x-client-timezone"] = "Asia/Shanghai",
                    ["x-os-category"] = "windows",
                    ["x-os-version"] = "10.0.17763",
                    ["x-platform"] = "win32-x64",
                    ["x-query-id"] = "${guid}",
                    ["x-release-channel"] = "production",
                    ["x-request-id"] = "${guid}",
                    ["x-session-id"] = "${guid}",
                    ["x-title"] = "Z Code@electron",
                    ["x-zcode-agent"] = "glm",
                    ["x-zcode-app-version"] = "3.9.1",
                    ["x-zcode-session-type"] = "main",
                    ["x-zcode-trace-id"] = "${guid}"
                }, JsonOptions),
                IsBuiltIn = true,
                IsEnabled = true,
                SortOrder = 5,
                CreatedAt = DateTimeOffset.UtcNow
            },
            new HeaderProfile
            {
                Id = Guid.Parse("10000000-0000-0000-0000-000000000006"),
                Key = ClientEmulationConstants.Antigravity,
                Name = "Google Antigravity CLI",
                Description = "Google Antigravity CLI agy 1.5.14 真实抓包特征（cl=1026970498）；CLI 更新源独立，OAuth 默认仍为 Desktop",
                HeadersJson = JsonSerializer.Serialize(ClientEmulationEngine.AntigravityCliHeaders(), JsonOptions),
                IsBuiltIn = true,
                IsEnabled = true,
                SortOrder = 6,
                CreatedAt = DateTimeOffset.UtcNow
            },
            new HeaderProfile
            {
                Id = Guid.Parse("10000000-0000-0000-0000-000000000010"),
                Key = ClientEmulationConstants.AntigravityDesktop,
                Name = "Antigravity Desktop (OAuth 默认)",
                Description = "Antigravity App 2.34.0 language_server hub 抓包特征；OAuth 拉模型、额度和模型调用共用此档案；cl 构建号不自动推算",
                HeadersJson = JsonSerializer.Serialize(ClientEmulationEngine.AntigravityDesktopHeaders(), JsonOptions),
                IsBuiltIn = true,
                IsEnabled = true,
                SortOrder = 7,
                CreatedAt = DateTimeOffset.UtcNow
            },
            new HeaderProfile
            {
                Id = Guid.Parse("10000000-0000-0000-0000-000000000007"),
                Key = ClientEmulationConstants.Kimi,
                Name = "Kimi Code CLI (Moonshot)",
                Description = "官方 Kimi Code CLI 1.49.0 真实抓包指纹（Python/OpenAI SDK）；X-Msh-Device-Id/Name/Model/Os-Version 由账号供给按账号与部署机写入站点自定义头",
                HeadersJson = JsonSerializer.Serialize(new Dictionary<string, string>
                {
                    ["User-Agent"] = KimiConstants.ClientUserAgent,
                    ["X-Msh-Platform"] = "kimi_cli",
                    ["X-Msh-Version"] = KimiConstants.ClientVersion,
                    ["X-Stainless-Lang"] = "python",
                    ["X-Stainless-Package-Version"] = "2.14.0",
                    ["X-Stainless-OS"] = "Windows",
                    ["X-Stainless-Arch"] = "other:amd64",
                    ["X-Stainless-Runtime"] = "CPython",
                    ["X-Stainless-Runtime-Version"] = "3.13.15",
                    ["X-Stainless-Async"] = "async:asyncio",
                    ["X-Stainless-Retry-Count"] = "0",
                    ["X-Stainless-Read-Timeout"] = "600"
                }, JsonOptions),
                IsBuiltIn = true,
                IsEnabled = true,
                SortOrder = 7,
                CreatedAt = DateTimeOffset.UtcNow
            },
            new HeaderProfile
            {
                Id = Guid.Parse("10000000-0000-0000-0000-000000000008"),
                Key = ClientEmulationConstants.WorkBuddy,
                Name = "WorkBuddy 官方客户端",
                Description = "官方客户端 5.9.3 / CLI 2.165.0 真实抓包指纹；已内置强制流式；目标兼容非流式时可在站点/模型/映射自定义头设 false 关闭；X-User-Id / X-Domain / X-Machine-ID / X-Session-ID 为账号级身份头，需在站点自定义头中补充或由设备 OAuth 托管站点自动注入",
                HeadersJson = JsonSerializer.Serialize(new Dictionary<string, string>
                {
                    ["User-Agent"] = WorkBuddyClientConstants.ChatUserAgent("WorkBuddy"),
                    ["Accept-Language"] = "zh-CN",
                    ["X-Requested-With"] = "XMLHttpRequest",
                    ["X-Agent-Intent"] = "craft",
                    ["X-Agent-Purpose"] = "conversation",
                    ["X-Agent-Runtime"] = "local-agent",
                    ["X-Agent-Type"] = "main",
                    ["X-CodeBuddy-Request"] = "1",
                    ["X-Conversation-ID"] = "${guid}",
                    ["X-Conversation-Message-ID"] = "${guid}",
                    ["X-Conversation-Request-ID"] = "${guid}",
                    ["X-Root-Request-ID"] = "${guid}",
                    ["acp-connection-id"] = "${guid}",
                    ["X-IDE-Type"] = "WorkBuddy",
                    ["X-IDE-Name"] = "WorkBuddy",
                    ["X-IDE-Version"] = WorkBuddyClientConstants.ClientVersion,
                    ["X-Product"] = "SaaS",
                    ["X-Request-ID"] = "${guid}",
                    ["x-stainless-arch"] = "x64",
                    ["x-stainless-lang"] = "js",
                    ["x-stainless-os"] = "Windows",
                    ["x-stainless-package-version"] = WorkBuddyClientConstants.StainlessPackageVersion,
                    ["x-stainless-retry-count"] = "0",
                    ["x-stainless-runtime"] = "node",
                    ["x-stainless-runtime-version"] = WorkBuddyClientConstants.StainlessRuntimeVersion,
                    // 内部标记（不透传）：转发层据此做渠道校验 11128 的请求体内容适配。
                    ["X-AITool-Rewrite-Channel"] = "workbuddy",
                    // 内部标记（不透传）：WorkBuddy 上游只接受流式（11101），转发层改写请求体并在非流式客户端时聚合 SSE。
                    ["X-AITool-Force-Stream"] = "true"
                }, JsonOptions),
                IsBuiltIn = true,
                IsEnabled = true,
                SortOrder = 8,
                CreatedAt = DateTimeOffset.UtcNow
            }
        ];
    }
}
