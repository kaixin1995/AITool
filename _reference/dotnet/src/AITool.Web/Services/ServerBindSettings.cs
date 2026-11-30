using Microsoft.Extensions.Configuration;

namespace AITool.Web.Services;

/// <summary>Resolve the listener address without breaking existing port-only deployments.</summary>
public static class ServerBindSettings
{
    public static string ResolveAddress(IConfiguration configuration) =>
        configuration["Server:BindAddress"] ?? "0.0.0.0";

    /// <summary>Explicit ASP.NET Core URL configuration takes precedence over Server:Port.</summary>
    public static string? ResolveDefaultUrl(IConfiguration configuration, int port) =>
        string.IsNullOrWhiteSpace(configuration["urls"])
            ? $"http://{ResolveAddress(configuration)}:{port}"
            : null;
}
