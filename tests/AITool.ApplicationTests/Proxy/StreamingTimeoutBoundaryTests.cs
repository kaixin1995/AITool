using System.Net;
using System.Net.Sockets;
using System.Text;
using AITool.Application.Proxy;
using AITool.Infrastructure.Proxy;
using Microsoft.Extensions.Logging.Abstractions;

namespace AITool.ApplicationTests.Proxy;

public sealed class StreamingTimeoutBoundaryTests
{
    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public async Task Healthy_SSE_outlives_establishment_budget_with_real_HttpClient(bool bufferedEntryPoint)
    {
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(12));
        using var listener = new TcpListener(IPAddress.Loopback, 0);
        listener.Start();
        var port = ((IPEndPoint)listener.LocalEndpoint).Port;
        var server = Task.Run(async () =>
        {
            using var socket = await listener.AcceptTcpClientAsync(deadline.Token);
            await using var stream = socket.GetStream();
            using var reader = new StreamReader(stream, Encoding.ASCII, leaveOpen: true);
            string? line;
            do { line = await reader.ReadLineAsync(deadline.Token); } while (!string.IsNullOrEmpty(line));
            await stream.WriteAsync(Encoding.ASCII.GetBytes("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\n"), deadline.Token);
            for (var i = 0; i < 4; i++)
            {
                await stream.WriteAsync(Encoding.UTF8.GetBytes("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"), deadline.Token);
                await stream.FlushAsync(deadline.Token);
                await Task.Delay(400, deadline.Token);
            }
            await stream.WriteAsync(Encoding.UTF8.GetBytes("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"), deadline.Token);
        });
        using var client = new HttpClient();
        var forward = new ProxyForwardService(client, NullLogger<ProxyForwardService>.Instance);
        var request = new ProxyForwardRequest
        {
            AllowNonSiteTarget = true, TargetBaseUrl = $"http://127.0.0.1:{port}", ProtocolType = "Responses",
            TargetPath = "responses", TargetApiKey = "test-only", RequestBody = "{\"stream\":true}", EnableStreaming = true,
            RequestTimeoutSeconds = 1, StreamIdleTimeoutSeconds = 2
        };
        var result = bufferedEntryPoint ? await forward.ForwardAsync(request, deadline.Token)
            : await forward.ForwardStreamingAsync(request, (_, _) => Task.CompletedTask, deadline.Token);
        await server;
        Assert.True(result.Success, result.ErrorMessage);
        Assert.False(result.IsStreamInterrupted);
        Assert.True(result.TotalDurationMs >= 1000);
    }
}
