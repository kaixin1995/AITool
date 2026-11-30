using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using AITool.Application.Proxy;
using AITool.Domain.Proxy;

namespace AITool.Web.Services;

/// <summary>
/// Parses only supported reference-bearing protocol fields; never stores a transcript.
/// <para>
/// Unknown inline item families (client protocol evolution) are policy-driven: Reject fails
/// closed (400); Warn admits them after a cross-scope id probe and reports sanitised shapes via
/// <see cref="UpstreamReferenceResolution.UnknownFamilies"/> so routing can prefer native
/// Responses upstreams — the upstream is the authority on shapes the gateway has not learned yet.
/// Explicit references, untyped id-only items, known-family payload checks, nested references
/// and compaction seals are unaffected and always fail closed.
/// </para>
/// </summary>
public sealed class UpstreamReferenceGuard(IUpstreamReferenceOwnerStore store) : IUpstreamReferenceGuard
{
    private const int MaxIdentifierBytes = 8192;
    private const int MaxUnknownFamilies = 8;
    private const int MaxLabelLength = 64;
    private static readonly UTF8Encoding ExactUtf8 = new(false, true);

    /// <summary>Inline history families with a defined payload whitelist; anything else is an unknown family.</summary>
    private static readonly HashSet<string> KnownInlineItemTypes = new(StringComparer.Ordinal)
    {
        "message", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output",
        "local_shell_call", "local_shell_call_output", "shell_call", "shell_call_output",
        "apply_patch_call", "apply_patch_call_output", "reasoning", "compaction", "compaction_summary",
        "web_search_call", "file_search_call", "code_interpreter_call", "image_generation_call",
        "mcp_call", "mcp_list_tools", "mcp_approval_request", "mcp_approval_response",
        "computer_call", "computer_call_output", "additional_tools", "tool_search_call", "tool_search_output"
    };

    public async Task<UpstreamReferenceRestriction?> ResolveRequestAsync(string clientScope, string originalRawJson,
        CancellationToken ct = default)
        => (await ResolveRequestDetailedAsync(clientScope, originalRawJson, UpstreamUnknownItemPolicy.Reject, ct)).Restriction;

    public async Task<UpstreamReferenceResolution> ResolveRequestDetailedAsync(string clientScope, string originalRawJson,
        UpstreamUnknownItemPolicy unknownItemPolicy, CancellationToken ct = default)
    {
        ct.ThrowIfCancellationRequested();
        UpstreamReferenceOwnerStore.ValidateScope(clientScope);
        using var doc = Parse(originalRawJson);
        var root = doc.RootElement;
        var references = new HashSet<UpstreamReferenceLookup>();
        var unknownFamilies = new List<UpstreamUnknownItemFamily>();
        if (root.TryGetProperty("previous_response_id", out var previous) && previous.ValueKind != JsonValueKind.Null)
        {
            try { Add(references, UpstreamReferenceKind.Response, previous); }
            catch (UpstreamReferenceException ex) when (ex.Code == "invalid_reference_shape")
            { throw Invalid($"previous_response_id: invalid identifier; kind={previous.ValueKind}"); }
        }
        if (root.TryGetProperty("conversation", out var conversation) && conversation.ValueKind != JsonValueKind.Null)
        {
            if (conversation.ValueKind == JsonValueKind.Object
                && conversation.EnumerateObject().Any(p => p.Name != "id")) throw Invalid("conversation: unsupported fields");
            try { AddConversation(references, conversation); }
            catch (UpstreamReferenceException ex) when (ex.Code == "invalid_reference_shape")
            { throw Invalid($"conversation: invalid identifier; kind={conversation.ValueKind}"); }
        }
        if (root.TryGetProperty("item_reference", out _)) throw Invalid("root: item_reference is unsupported");
        if (root.TryGetProperty("input", out var input))
        {
            if (input.ValueKind == JsonValueKind.Array)
            {
                var itemIndex = -1;
                foreach (var item in input.EnumerateArray())
                {
                    itemIndex++;
                    ct.ThrowIfCancellationRequested();
                    if (item.ValueKind != JsonValueKind.Object) throw Invalid($"input[{itemIndex}]: expected object; kind={item.ValueKind}");
                    var hasType = item.TryGetProperty("type", out var type);
                    var hasId = item.TryGetProperty("id", out var id);
                    var isReference = (hasType && type.ValueKind == JsonValueKind.String
                            && type.GetString() == "item_reference")
                        || (!hasType && hasId);
                    try
                    {
                        if (isReference)
                        {
                            // An untyped object with an id must never bypass ownership checks.
                            if (item.EnumerateObject().Any(p => p.Name is not ("type" or "id"))
                                || !hasId) throw Invalid("invalid reference fields");
                            Add(references, UpstreamReferenceKind.Item, id);
                        }
                        else
                        {
                            var itemType = hasType && type.ValueKind == JsonValueKind.String ? type.GetString() : null;
                            var knownFamily = itemType is not null && KnownInlineItemTypes.Contains(itemType);
                            // Whitelist failure on a KNOWN family is the reference-smuggle shape: always fail closed.
                            if (hasId && (itemType is null || (knownFamily && !IsExplicitInlineItem(item, itemType))))
                                throw Invalid("inline item fields or payload invalid");
                            if (hasId && itemType is not null && !knownFamily)
                            {
                                // Unknown family: reject by policy, or admit with sanitised telemetry
                                // after a cross-scope id probe (foreign-owned ids stay blocked).
                                if (unknownItemPolicy == UpstreamUnknownItemPolicy.Reject)
                                    throw InvalidItem(itemIndex, item, type, "invalid_inline_item");
                                await AdmitUnknownFamilyAsync(itemIndex, item, itemType, id, clientScope, unknownFamilies, ct);
                            }
                            CollectCompaction(item, references);
                            RejectNestedReferences(item, allowToolSchemaKeys: itemType is "additional_tools" or "tool_search_output");
                        }
                    }
                    catch (UpstreamReferenceException ex) when (ex.Code == "invalid_reference_shape")
                    {
                        throw InvalidItem(itemIndex, item, type, isReference ? "invalid_reference_item" : "invalid_inline_item");
                    }
                }
            }
            else if (input.ValueKind is not (JsonValueKind.String or JsonValueKind.Null)) throw Invalid($"input: unsupported kind={input.ValueKind}");
        }
        var restriction = await store.ResolveAsync(clientScope, references.ToArray(), ct);
        return new UpstreamReferenceResolution(restriction, unknownFamilies);
    }

    /// <summary>
    /// Records a sanitised unknown item family and probes the id against the ownership ledger.
    /// Labels pass through a conservative protocol-identifier charset; values are never captured.
    /// A foreign-owned id is a smuggle attempt, not an availability problem: hard reject.
    /// </summary>
    private async Task AdmitUnknownFamilyAsync(int itemIndex, JsonElement item, string itemType, JsonElement id,
        string clientScope, List<UpstreamUnknownItemFamily> unknownFamilies, CancellationToken ct)
    {
        var family = new UpstreamUnknownItemFamily(SanitizeLabel(itemType), item.EnumerateObject()
            .Select(p => SanitizeLabel(p.Name)).Distinct(StringComparer.Ordinal)
            .OrderBy(n => n, StringComparer.Ordinal).Take(8).ToList());
        if (unknownFamilies.Count < MaxUnknownFamilies
            && !unknownFamilies.Any(f => f.Type == family.Type && f.Fields.SequenceEqual(family.Fields, StringComparer.Ordinal)))
            unknownFamilies.Add(family);
        if (id.ValueKind != JsonValueKind.String || string.IsNullOrWhiteSpace(id.GetString())) return;
        var idValue = id.GetString()!;
        byte[] bytes;
        try { bytes = ExactUtf8.GetBytes(idValue); }
        catch (EncoderFallbackException) { return; }
        try
        {
            if (bytes.Length > MaxIdentifierBytes) return;
            var digest = Convert.ToHexString(SHA256.HashData(bytes)).ToLowerInvariant();
            var ownership = await store.ProbeOwnershipAsync(clientScope, new(UpstreamReferenceKind.Item, digest), ct);
            if (ownership == UpstreamReferenceIdOwnership.OwnedByOther)
                throw new UpstreamReferenceException("reference_owner_mismatch",
                    "The request item belongs to a different upstream owner.")
                { Diagnostic = $"input[{itemIndex}]: type={family.Type}; reason=unknown_family_foreign_id" };
        }
        finally { CryptographicOperations.ZeroMemory(bytes); }
    }

    /// <summary>Protocol-identifier charset passthrough; anything else collapses to "unknown".</summary>
    private static string SanitizeLabel(string? value)
    {
        if (string.IsNullOrEmpty(value) || value.Length > MaxLabelLength || !char.IsAsciiLetterLower(value[0])
            || value.Any(c => !(char.IsAsciiLetterOrDigit(c) || c is '_' or '.')))
            return "unknown";
        return value;
    }

    public async Task CommitOutputAsync(UpstreamReferenceContext context, string bodyOrEventJson, bool native,
        CancellationToken ct = default)
    {
        ct.ThrowIfCancellationRequested();
        UpstreamReferenceOwnerStore.ValidateContext(context);
        using var doc = Parse(bodyOrEventJson);
        var root = doc.RootElement;
        var references = new HashSet<UpstreamReferenceLookup>();
        if (root.TryGetProperty("response", out var response))
        {
            if (response.ValueKind != JsonValueKind.Object) throw Invalid();
            CollectResponse(response, references, native);
        }
        else
        {
            // Only the protocol response root, never every arbitrary nested `id` field.
            var eventType = root.TryGetProperty("type", out var t) && t.ValueKind == JsonValueKind.String
                ? t.GetString() : null;
            if (eventType is null || eventType == "response"
                || eventType is "response.created" or "response.in_progress" or "response.completed"
                    or "response.incomplete" or "response.failed"
                || (root.TryGetProperty("object", out var obj) && obj.ValueKind == JsonValueKind.String && obj.GetString() == "response"))
                // Legacy flat lifecycle events carry the response itself at the root. Only
                // these known lifecycle shapes qualify; delta/event correlation ids do not.
                CollectResponse(root, references, native);
            else if (eventType is "response.output_item.added" or "response.output_item.done")
            {
                if (!root.TryGetProperty("item", out var item) || item.ValueKind != JsonValueKind.Object) throw Invalid();
                if (item.TryGetProperty("id", out var id)) Add(references, UpstreamReferenceKind.Item, id);
                if (native && eventType == "response.output_item.done") CollectCompaction(item, references);
            }
            if (eventType is not null && root.TryGetProperty("conversation", out var conversation)
                && conversation.ValueKind != JsonValueKind.Null)
                AddConversation(references, conversation);
        }
        await store.CommitAsync(context, references.ToArray(), native, ct);
    }

    private static void CollectResponse(JsonElement response, HashSet<UpstreamReferenceLookup> references, bool native)
    {
        if (response.TryGetProperty("id", out var id)) Add(references, UpstreamReferenceKind.Response, id);
        if (response.TryGetProperty("conversation", out var conversation) && conversation.ValueKind != JsonValueKind.Null)
            AddConversation(references, conversation);
        if (response.TryGetProperty("output", out var output))
        {
            if (output.ValueKind != JsonValueKind.Array) throw Invalid();
            foreach (var item in output.EnumerateArray())
            {
                if (item.ValueKind != JsonValueKind.Object) throw Invalid();
                if (item.TryGetProperty("id", out var itemId)) Add(references, UpstreamReferenceKind.Item, itemId);
                if (native) CollectCompaction(item, references);
            }
        }
    }

    private static void CollectCompaction(JsonElement item, HashSet<UpstreamReferenceLookup> references)
    {
        if (!item.TryGetProperty("type", out var type) || type.ValueKind != JsonValueKind.String
            || type.GetString() is not ("compaction" or "compaction_summary")) return;
        if (!item.TryGetProperty("encrypted_content", out var encrypted) || encrypted.ValueKind != JsonValueKind.String) throw Invalid();
        var value = encrypted.GetString()!;
        if (value.StartsWith("aitool-compact-v1:", StringComparison.Ordinal)
            || value.StartsWith("magpie1:", StringComparison.Ordinal)) return;
        Add(references, UpstreamReferenceKind.Compaction, encrypted);
    }

    private static void AddConversation(HashSet<UpstreamReferenceLookup> references, JsonElement conversation)
    {
        if (conversation.ValueKind == JsonValueKind.Object)
        {
            if (!conversation.TryGetProperty("id", out var id)) throw Invalid();
            Add(references, UpstreamReferenceKind.Conversation, id);
        }
        else Add(references, UpstreamReferenceKind.Conversation, conversation);
    }

    private static void Add(HashSet<UpstreamReferenceLookup> references, UpstreamReferenceKind kind, JsonElement value)
    {
        if (value.ValueKind != JsonValueKind.String) throw Invalid();
        var id = value.GetString()!;
        var limit = kind == UpstreamReferenceKind.Compaction ? 16 * 1024 * 1024 : MaxIdentifierBytes;
        if (string.IsNullOrWhiteSpace(id) || id.Length > limit) throw Invalid();
        byte[] bytes;
        try { bytes = ExactUtf8.GetBytes(id); }
        catch (EncoderFallbackException) { throw Invalid(); }
        try
        {
            if (bytes.Length > limit) throw Invalid();
            references.Add(new(kind, Convert.ToHexString(SHA256.HashData(bytes)).ToLowerInvariant()));
            if (references.Count > UpstreamReferenceOwnerStore.MaxReferences) throw Invalid();
        }
        finally { CryptographicOperations.ZeroMemory(bytes); }
    }

    private static bool IsExplicitInlineItem(JsonElement item, string? type)
    {
        // An explicit type alone is not an escape hatch for an id-only reference. Admit
        // known inline history families only when their actual payload is present and valid.
        if (!HasString(item, "id") || !ValidOptionalStatus(item)) return false;
        return type switch
        {
            "message" => HasOnly(item, "type", "id", "role", "content", "status", "phase", "channel", "end_turn")
                && HasString(item, "role")
                && item.GetProperty("role").GetString() is "user" or "assistant" or "system" or "developer"
                && HasTextOrContent(item, "content")
                && OptionalString(item, "phase")
                && OptionalString(item, "channel")
                && OptionalBoolean(item, "end_turn"),
            "function_call" => HasOnly(item, "type", "id", "call_id", "name", "namespace", "arguments", "status")
                && OptionalString(item, "namespace") && HasString(item, "call_id") && HasString(item, "name") && HasString(item, "arguments", allowEmpty: true),
            // Codex 0.171 alpha namespace tools correlate outputs by name (+namespace) instead of call_id.
            "function_call_output" => HasOnly(item, "type", "id", "call_id", "name", "namespace", "output", "status")
                && (HasString(item, "call_id") || (HasString(item, "name") && OptionalString(item, "namespace")))
                && HasTextOrContent(item, "output"),
            "custom_tool_call" => HasOnly(item, "type", "id", "call_id", "name", "namespace", "input", "status")
                && OptionalString(item, "namespace") && HasString(item, "call_id") && HasString(item, "name") && HasString(item, "input", allowEmpty: true),
            "custom_tool_call_output" => HasOnly(item, "type", "id", "call_id", "name", "output", "status")
                && OptionalString(item, "name") && HasString(item, "call_id") && HasTextOrContent(item, "output"),
            "local_shell_call" => HasOnly(item, "type", "id", "call_id", "action", "status")
                && HasString(item, "call_id")
                && item.TryGetProperty("action", out var localShellAction) && localShellAction.ValueKind == JsonValueKind.Object,
            "local_shell_call_output" => HasOnly(item, "type", "id", "call_id", "output", "status")
                && HasString(item, "call_id") && HasTextOrContent(item, "output"),
            "shell_call" => HasOnly(item, "type", "id", "call_id", "action", "environment", "status")
                && HasString(item, "call_id")
                && item.TryGetProperty("action", out var shellAction) && shellAction.ValueKind == JsonValueKind.Object,
            "shell_call_output" => HasOnly(item, "type", "id", "call_id", "output", "max_output_length", "status")
                && HasString(item, "call_id") && HasShellOutput(item),
            "apply_patch_call" => HasOnly(item, "type", "id", "call_id", "operation", "status")
                && HasString(item, "call_id")
                && item.TryGetProperty("operation", out var patchOperation) && patchOperation.ValueKind == JsonValueKind.Object,
            "apply_patch_call_output" => HasOnly(item, "type", "id", "call_id", "output", "status")
                && HasString(item, "call_id")
                && (OptionalString(item, "output", nullable: true) || HasTextOrContent(item, "output")),
            "reasoning" => HasOnly(item, "type", "id", "summary", "content", "encrypted_content", "status")
                && ((item.TryGetProperty("summary", out var summaryNode) && summaryNode.ValueKind == JsonValueKind.Array) || HasString(item, "encrypted_content"))
                && OptionalTypedTextArray(item, "summary", "summary_text")
                && OptionalTypedTextArray(item, "content", "reasoning_text", "text")
                && OptionalString(item, "encrypted_content", nullable: true),
            "compaction" or "compaction_summary" => HasOnly(item, "type", "id", "encrypted_content", "status")
                && HasString(item, "encrypted_content"),
            "web_search_call" => HasOnly(item, "type", "id", "status", "action")
                && item.TryGetProperty("action", out var action) && action.ValueKind == JsonValueKind.Object
                && HasString(action, "type"),
            "file_search_call" => HasOnly(item, "type", "id", "queries", "results", "status")
                && item.TryGetProperty("queries", out var queries) && queries.ValueKind == JsonValueKind.Array,
            "code_interpreter_call" => HasOnly(item, "type", "id", "container_id", "code", "outputs", "status")
                && OptionalString(item, "container_id", nullable: true) && OptionalString(item, "code", nullable: true)
                && (HasString(item, "code", allowEmpty: true) || HasString(item, "container_id") || item.TryGetProperty("outputs", out _)),
            "image_generation_call" => HasOnly(item, "type", "id", "result", "status")
                && OptionalString(item, "result", nullable: true)
                && (item.TryGetProperty("result", out _) || HasString(item, "status")),
            "mcp_call" => HasOnly(item, "type", "id", "server_label", "name", "arguments", "output", "error", "status")
                && HasString(item, "server_label") && HasString(item, "name") && HasString(item, "arguments", allowEmpty: true)
                && OptionalString(item, "output", nullable: true),
            "mcp_list_tools" => HasOnly(item, "type", "id", "server_label", "tools", "error", "status")
                && HasString(item, "server_label") && item.TryGetProperty("tools", out var mcpTools) && mcpTools.ValueKind == JsonValueKind.Array,
            "mcp_approval_request" => HasOnly(item, "type", "id", "server_label", "name", "arguments", "status")
                && HasString(item, "server_label") && HasString(item, "name") && HasString(item, "arguments", allowEmpty: true),
            "mcp_approval_response" => HasOnly(item, "type", "id", "approval_request_id", "approve", "reason", "status")
                && HasString(item, "approval_request_id")
                && item.TryGetProperty("approve", out var approve) && approve.ValueKind is JsonValueKind.True or JsonValueKind.False
                && OptionalString(item, "reason", nullable: true),
            "computer_call" => HasOnly(item, "type", "id", "call_id", "action", "pending_safety_checks", "status")
                && HasString(item, "call_id") && item.TryGetProperty("action", out var ccAction) && ccAction.ValueKind == JsonValueKind.Object,
            "computer_call_output" => HasOnly(item, "type", "id", "call_id", "output", "acknowledged_safety_checks", "status")
                && HasString(item, "call_id") && item.TryGetProperty("output", out var cco)
                && cco.ValueKind is JsonValueKind.Object or JsonValueKind.String or JsonValueKind.Array,
            "additional_tools" => HasOnly(item, "type", "id", "role", "tools")
                && HasString(item, "role") && item.TryGetProperty("tools", out var tools)
                && tools.ValueKind == JsonValueKind.Array,
            "tool_search_call" => HasOnly(item, "type", "id", "call_id", "execution", "arguments", "status")
                && HasString(item, "call_id") && item.TryGetProperty("arguments", out var args)
                && args.ValueKind is JsonValueKind.Object or JsonValueKind.String,
            "tool_search_output" => HasOnly(item, "type", "id", "call_id", "execution", "tools", "status")
                && HasString(item, "call_id") && item.TryGetProperty("tools", out var found)
                && found.ValueKind == JsonValueKind.Array,
            _ => false
        };
    }

    private static bool OptionalBoolean(JsonElement item, string name) =>
        !item.TryGetProperty(name, out var value) || value.ValueKind is JsonValueKind.True or JsonValueKind.False;

    private static bool HasShellOutput(JsonElement item)
    {
        if (!item.TryGetProperty("output", out var output)) return false;
        if (output.ValueKind == JsonValueKind.String) return true;
        return output.ValueKind == JsonValueKind.Array && output.EnumerateArray().All(entry =>
            entry.ValueKind == JsonValueKind.Object);
    }

    private static bool HasOnly(JsonElement item, params string[] fields) =>
        item.EnumerateObject().All(p => fields.Contains(p.Name, StringComparer.Ordinal));

    private static bool HasString(JsonElement item, string name, bool allowEmpty = false) =>
        item.TryGetProperty(name, out var value) && value.ValueKind == JsonValueKind.String
        && (allowEmpty || !string.IsNullOrWhiteSpace(value.GetString()));

    private static bool OptionalString(JsonElement item, string name, bool nullable = false) =>
        !item.TryGetProperty(name, out var value) || value.ValueKind == JsonValueKind.String
        || (nullable && value.ValueKind == JsonValueKind.Null);

    private static bool ValidOptionalStatus(JsonElement item) =>
        !item.TryGetProperty("status", out var status) || (status.ValueKind == JsonValueKind.String
            && status.GetString() is "in_progress" or "completed" or "incomplete" or "calling" or "failed");

    private static bool HasTextOrContent(JsonElement item, string name)
    {
        if (!item.TryGetProperty(name, out var content)) return false;
        if (content.ValueKind == JsonValueKind.String) return true;
        return content.ValueKind == JsonValueKind.Array && content.EnumerateArray().All(IsInlineContentPart);
    }

    private static bool IsInlineContentPart(JsonElement part)
    {
        if (part.ValueKind != JsonValueKind.Object || !HasString(part, "type")) return false;
        return part.GetProperty("type").GetString() switch
        {
            "input_text" or "output_text" or "text" => HasString(part, "text", allowEmpty: true),
            "refusal" => HasString(part, "refusal", allowEmpty: true),
            "input_image" => HasString(part, "image_url") || HasString(part, "file_id"),
            "input_file" => HasString(part, "file_data") || HasString(part, "file_id") || HasString(part, "file_url"),
            "input_audio" => part.TryGetProperty("input_audio", out var audio)
                && audio.ValueKind == JsonValueKind.Object && HasString(audio, "data") && HasString(audio, "format"),
            _ => false
        };
    }

    private static bool OptionalTypedTextArray(JsonElement item, string name, params string[] expectedTypes)
    {
        if (!item.TryGetProperty(name, out var values) || values.ValueKind == JsonValueKind.Null) return true;
        return values.ValueKind == JsonValueKind.Array && values.EnumerateArray().All(part =>
            part.ValueKind == JsonValueKind.Object && HasOnly(part, "type", "text")
            && HasString(part, "type") && expectedTypes.Contains(part.GetProperty("type").GetString(), StringComparer.Ordinal)
            && HasString(part, "text", allowEmpty: true));
    }

    private static void RejectNestedReferences(JsonElement element, bool allowToolSchemaKeys = false, int depth = 0)
    {
        if (element.ValueKind == JsonValueKind.Object)
        {
            if (element.TryGetProperty("type", out var type) && type.ValueKind == JsonValueKind.String
                && type.GetString() == "item_reference") throw Invalid();
            foreach (var property in element.EnumerateObject())
            {
                if (property.Name is "item_reference" or "previous_response_id" or "conversation") throw Invalid();
                // Tool declaration schemas inside additional_tools / tool_search_output legitimately define parameter names like "conversation".
                if (allowToolSchemaKeys && depth == 0 && property.Name == "tools") continue;
                RejectNestedReferences(property.Value, allowToolSchemaKeys, depth + 1);
            }
        }
        else if (element.ValueKind == JsonValueKind.Array)
            foreach (var item in element.EnumerateArray()) RejectNestedReferences(item, allowToolSchemaKeys, depth + 1);
    }

    private static JsonDocument Parse(string json)
    {
        JsonDocument doc;
        try { doc = JsonDocument.Parse(json); }
        catch (Exception ex) when (ex is JsonException or ArgumentException) { throw Invalid("json: invalid syntax"); }
        try
        {
            if (doc.RootElement.ValueKind != JsonValueKind.Object) throw Invalid("json: root must be an object");
            RejectDuplicates(doc.RootElement);
            return doc;
        }
        catch { doc.Dispose(); throw; }
    }

    private static void RejectDuplicates(JsonElement element)
    {
        if (element.ValueKind == JsonValueKind.Object)
        {
            var names = new HashSet<string>(StringComparer.Ordinal);
            foreach (var property in element.EnumerateObject())
            {
                if (!names.Add(property.Name)) throw Invalid("json: duplicate property");
                RejectDuplicates(property.Value);
            }
        }
        else if (element.ValueKind == JsonValueKind.Array)
            foreach (var child in element.EnumerateArray()) RejectDuplicates(child);
    }

    private static UpstreamReferenceException InvalidItem(int index, JsonElement item, JsonElement type, string reason)
    {
        // Names and values are client-controlled: report only fixed protocol field names and value kinds.
        var name = type.ValueKind == JsonValueKind.String ? type.GetString() : null;
        name = name is "message" or "function_call" or "function_call_output" or "custom_tool_call"
            or "custom_tool_call_output" or "local_shell_call" or "local_shell_call_output"
            or "shell_call" or "shell_call_output" or "apply_patch_call" or "apply_patch_call_output"
            or "reasoning" or "compaction" or "compaction_summary"
            or "web_search_call" or "file_search_call" or "code_interpreter_call" or "image_generation_call"
            or "mcp_call" or "mcp_list_tools" or "mcp_approval_request" or "mcp_approval_response"
            or "computer_call" or "computer_call_output" or "additional_tools" or "tool_search_call" or "tool_search_output"
            or "item_reference" ? name : "unknown";
        string[] knownFields = ["type", "id", "role", "content", "status", "phase", "channel", "end_turn", "call_id", "name",
            "namespace", "arguments", "input", "output", "summary", "encrypted_content", "action", "environment", "operation",
            "tools", "execution", "max_output_length", "server_label", "error", "approval_request_id", "approve", "reason",
            "queries", "results", "container_id", "code", "outputs", "result", "pending_safety_checks", "acknowledged_safety_checks"];
        var fields = new List<string>();
        var unknown = 0;
        foreach (var property in item.EnumerateObject())
        {
            if (knownFields.Contains(property.Name, StringComparer.Ordinal))
                fields.Add($"{property.Name}:{property.Value.ValueKind}");
            else unknown++;
        }
        fields.Sort(StringComparer.Ordinal);
        return Invalid($"input[{index}]: type={name}; reason={reason}; fields=[{string.Join(",", fields)}]; unknown_field_count={unknown}");
    }

    private static UpstreamReferenceException Invalid(string? diagnostic = null) =>
        new("invalid_reference_shape", "The upstream reference shape is invalid or unsupported.") { Diagnostic = diagnostic };
}
