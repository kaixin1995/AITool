using AITool.Application.Networking;
using AITool.Domain.Proxy;

namespace AITool.Application.Proxy;

/// <summary>Digests only: raw upstream identifiers must never enter persistence or diagnostics.</summary>
public sealed record UpstreamReferenceLookup(UpstreamReferenceKind Kind, string LookupDigest);

/// <summary>Hard routing restriction, applied before candidate policy/ranking and every retry.</summary>
public sealed record UpstreamReferenceRestriction(AccountIdentity Owner, string UpstreamNamespace);

/// <summary>
/// How the guard treats input items whose type is not in the inline whitelist.
/// Reject is today's fail-closed behaviour; Warn admits the item for passthrough while
/// recording sanitised shape telemetry (values are never captured).
/// </summary>
public enum UpstreamUnknownItemPolicy
{
    Reject = 0,
    Warn = 1,
}

/// <summary>
/// Sanitised shape of one unknown item family: type and field names pass through only a
/// conservative protocol-identifier charset and become "unknown" otherwise; values never appear.
/// </summary>
public sealed record UpstreamUnknownItemFamily(string Type, IReadOnlyList<string> Fields);

public sealed record UpstreamReferenceResolution(
    UpstreamReferenceRestriction? Restriction,
    IReadOnlyList<UpstreamUnknownItemFamily> UnknownFamilies)
{
    public static readonly UpstreamReferenceResolution Empty = new(null, Array.Empty<UpstreamUnknownItemFamily>());
}

/// <summary>Non-throwing single-id ownership probe result for lenient unknown-family items.</summary>
public enum UpstreamReferenceIdOwnership
{
    Unknown = 0,
    OwnedByScope = 1,
    OwnedByOther = 2,
}

/// <summary>
/// Trusted forwarding context, not client JSON. Owner is the actual provider local row, or
/// AccountIdentity("site", credential-key Guid when available, otherwise site Guid).
/// ClientScope is an authenticated stable client-key identity, never a bearer secret.
/// OwnerKeyGeneration is a one-way generation digest of the HMAC derivation key used for site owner derivation,
/// not a credential; null for managed accounts or compatibility paths.
/// </summary>
public sealed record UpstreamReferenceContext(
    string ClientScope,
    AccountIdentity Owner,
    string UpstreamNamespace,
    UpstreamReferenceRestriction? Restriction = null,
    string? OwnerKeyGeneration = null);

public interface IUpstreamReferenceOwnerStore
{
    Task<UpstreamReferenceRestriction?> ResolveAsync(string clientScope,
        IReadOnlyCollection<UpstreamReferenceLookup> references, CancellationToken ct = default);

    /// <summary>
    /// Non-throwing single-id ownership probe (cross-scope aware) for lenient unknown-family
    /// admission. Store failures degrade to Unknown rather than blocking availability.
    /// </summary>
    Task<UpstreamReferenceIdOwnership> ProbeOwnershipAsync(string clientScope,
        UpstreamReferenceLookup reference, CancellationToken ct = default);

    /// <summary>Atomic durable pre-exposure commit. Failure MUST prevent body/event exposure.</summary>
    Task CommitAsync(UpstreamReferenceContext context, IReadOnlyCollection<UpstreamReferenceLookup> references,
        bool native, CancellationToken ct = default);
}

public interface IUpstreamReferenceGuard
{
    /// <summary>Call on ORIGINAL JSON, before normalization/removal/rewriting of reference fields. Reject policy.</summary>
    Task<UpstreamReferenceRestriction?> ResolveRequestAsync(string clientScope, string originalRawJson,
        CancellationToken ct = default);

    /// <summary>
    /// Same reference resolution with an explicit unknown-family policy. Under Warn, input items
    /// whose type is not whitelisted are admitted after a cross-scope id probe and reported via
    /// UnknownFamilies (sanitised labels only) so routing can prefer native Responses upstreams.
    /// </summary>
    Task<UpstreamReferenceResolution> ResolveRequestDetailedAsync(string clientScope, string originalRawJson,
        UpstreamUnknownItemPolicy unknownItemPolicy, CancellationToken ct = default);

    /// <summary>
    /// Await before exposing each output body/event. JSON only; the caller owns SSE framing.
    /// native=false means locally generated/converted identifiers that cannot be replayed upstream.
    /// No transcript is stored. A restriction must be carried from request resolution into this context.
    /// </summary>
    Task CommitOutputAsync(UpstreamReferenceContext context, string bodyOrEventJson, bool native,
        CancellationToken ct = default);
}

/// <summary>
/// Safe fixed messages only; never attach raw JSON, reference values, or DB inner exceptions.
/// PartialResult carries aggregate stats only (status code, token usage, duration, retry count);
/// it must NEVER contain ResponseBody, raw upstream JSON, or reference values.
/// </summary>
public sealed class UpstreamReferenceException(string code, string message) : InvalidOperationException(message)
{
    public string Code { get; } = code;

    /// <summary>Safe structural diagnostic only; never raw content or reference values.</summary>
    public string? Diagnostic { get; init; }

    public ProxyForwardResult? PartialResult { get; private set; }

    /// <summary>Whether the downstream writer successfully exposed output before rejecting this event.</summary>
    public bool HasExposedOutput { get; private set; }

    public void SetHasExposedOutput(bool hasExposedOutput) => HasExposedOutput = hasExposedOutput;

    public void AttachPartialResult(ProxyForwardResult partialResult)
    {
        PartialResult = partialResult;
    }
}

public static class UpstreamReferenceNamespace
{
    /// <summary>Origin (including non-default port) plus protocol. No credentials, path, query or fragment.</summary>
    public static string Create(string origin, string protocol)
    {
        if (!Uri.TryCreate(origin, UriKind.Absolute, out var uri)
            || (uri.Scheme != "https" && uri.Scheme != "http") || !string.IsNullOrEmpty(uri.UserInfo)
            || string.IsNullOrWhiteSpace(protocol) || protocol.Length > 64
            || protocol.Any(c => !(char.IsAsciiLetterOrDigit(c) || c is '-' or '_' or '.')))
            throw new UpstreamReferenceException("invalid_reference_context", "The upstream reference context is invalid.");
        return uri.GetLeftPart(UriPartial.Authority).ToLowerInvariant() + "|" + protocol.ToLowerInvariant();
    }
}
