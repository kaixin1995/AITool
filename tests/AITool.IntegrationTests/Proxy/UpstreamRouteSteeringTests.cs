using AITool.Application.Proxy;
using AITool.Web.Controllers.Proxy;
using AITool.Web.Services;
using FluentAssertions;

namespace AITool.IntegrationTests.Proxy;

/// <summary>
/// 未知条目家族路由引导纯函数测试：存在原生路由时收敛到原生（透传，上游是协议权威）；
/// 全是转换路由时原样返回，由调用方给出 unsupported_item_type_for_conversion 精确错误。
/// </summary>
public sealed class UpstreamRouteSteeringTests
{
    private static CachedProxyRouteTarget Route(bool supportsResponses, string name) => new()
    {
        RouteId = Guid.NewGuid(),
        SiteId = Guid.NewGuid(),
        SiteName = name,
        ProtocolType = "OpenAI",
        SupportsOpenAi = true,
        SupportsResponses = supportsResponses
    };

    private static readonly IReadOnlyList<UpstreamUnknownItemFamily> Families =
        [new UpstreamUnknownItemFamily("future_thing", ["id", "output"])];

    [Fact]
    public void Mixed_routes_collapse_to_native_only()
    {
        var routes = new List<CachedProxyRouteTarget> { Route(false, "chat-site"), Route(true, "native-site"), Route(false, "chat-2") };
        var steered = OpenAiProxyController.PreferNativeResponsesRoutes(routes, Families);
        steered.Should().ContainSingle();
        steered[0].SiteName.Should().Be("native-site");
        OpenAiProxyController.HasNativeResponsesRoute(routes).Should().BeTrue();
    }

    [Fact]
    public void Routes_without_native_are_returned_untouched_for_precise_error()
    {
        var routes = new List<CachedProxyRouteTarget> { Route(false, "chat-a"), Route(false, "chat-b") };
        OpenAiProxyController.PreferNativeResponsesRoutes(routes, Families).Should().BeSameAs(routes);
        OpenAiProxyController.HasNativeResponsesRoute(routes).Should().BeFalse();
    }

    [Fact]
    public void No_unknown_families_leaves_routes_untouched()
    {
        var routes = new List<CachedProxyRouteTarget> { Route(false, "chat-a"), Route(true, "native") };
        OpenAiProxyController.PreferNativeResponsesRoutes(routes, Array.Empty<UpstreamUnknownItemFamily>())
            .Should().BeSameAs(routes);
    }
}
