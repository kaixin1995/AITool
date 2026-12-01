package metadata

// 1:1 搬运 .NET ProxyProtocolResolverGeminiTests：Gemini 站点（三个 Supports* 全 false、ProtocolType=Gemini）
// 经桥接服务全部客户端协议；历史行为不变。

import "testing"

func TestResolveSiteProtocolTypeDetectsGeminiSite(t *testing.T) {
	if got := ResolveSiteProtocolType(false, false, false, "Gemini"); got != ProtocolGemini {
		t.Fatalf("Gemini 站点: %q", got)
	}
	if got := ResolveSiteProtocolType(false, false, false, ""); got != ProtocolResponses {
		t.Fatalf("全 false 且无 Gemini 标识仍归 Responses: %q", got)
	}
}

func TestSupportsProtocolGeminiOnlyForGeminiSites(t *testing.T) {
	if !SupportsProtocol("Gemini", false, false, false, "Gemini") {
		t.Fatal("Gemini 站点应支持 Gemini")
	}
	if SupportsProtocol("Gemini", true, true, true, "OpenAI") {
		t.Fatal("非 Gemini 站点不支持 Gemini")
	}
}

func TestResolveProtocolForClientGeminiSiteServesAllClientProtocols(t *testing.T) {
	for _, client := range []string{ProtocolOpenAI, ProtocolAnthropic, ProtocolResponses} {
		if got := ResolveProtocolForClient(client, "Gemini", false, false, false, "Gemini"); got != ProtocolGemini {
			t.Fatalf("%s 客户端在 Gemini 站点应桥接到 Gemini: %q", client, got)
		}
	}
}

func TestResolveProtocolForClientNonGeminiSitesUnchanged(t *testing.T) {
	// OpenAI 站点服务 Anthropic 客户端：回落 OpenAI（历史行为）。
	if got := ResolveProtocolForClient("Anthropic", "OpenAI", true, false, false, "OpenAI"); got != ProtocolOpenAI {
		t.Fatalf("got %q", got)
	}
	// Anthropic 站点服务 OpenAI 客户端：转 Anthropic。
	if got := ResolveProtocolForClient("OpenAI", "Anthropic", false, true, false, "Anthropic"); got != ProtocolAnthropic {
		t.Fatalf("got %q", got)
	}
}

func TestNormalizeProtocolIncludesGemini(t *testing.T) {
	if NormalizeProtocol("gemini") != ProtocolGemini || NormalizeProtocol("openai") != ProtocolOpenAI {
		t.Fatal("NormalizeProtocol")
	}
}
