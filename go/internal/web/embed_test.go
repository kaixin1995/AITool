//go:build embed_frontend

package web

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/kernel"
)

func TestEmbeddedFrontendAssetsServedWhenDiskWWWRootMissing(t *testing.T) {
	if !HasEmbeddedFrontend() {
		t.Skip("embedded_wwwroot 未填充前端构建产物，跳过内嵌资源集成断言")
	}

	k := kernel.New(kernel.Options{})
	defer k.Shutdown(t.Context())

	// 模拟单文件运行：WWWRoot 非空但指向不存在的外置 wwwroot 目录。
	srv := &Server{
		Kernel:  k,
		WWWRoot: filepath.Join(t.TempDir(), "nonexistent-wwwroot"),
	}
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<div id="app">`) {
		t.Fatalf("GET / 期望 200 HTML，实际 %d: %s", rec.Code, rec.Body.String())
	}

	jsRe := regexp.MustCompile(`src="(/assets/[^"]+\.js)"`)
	mJS := jsRe.FindStringSubmatch(rec.Body.String())
	if len(mJS) < 2 {
		t.Fatalf("首页 HTML 中未提取到 /assets/*.js 引用: %s", rec.Body.String())
	}
	recJS := httptest.NewRecorder()
	h.ServeHTTP(recJS, httptest.NewRequest(http.MethodGet, mJS[1], nil))
	if recJS.Code != http.StatusOK || !strings.Contains(recJS.Header().Get("Content-Type"), "javascript") || recJS.Body.Len() < 1024 {
		t.Fatalf("内嵌 JS 加载失败 %s: status=%d ct=%q len=%d", mJS[1], recJS.Code, recJS.Header().Get("Content-Type"), recJS.Body.Len())
	}

	cssRe := regexp.MustCompile(`href="(/assets/[^"]+\.css)"`)
	if mCSS := cssRe.FindStringSubmatch(rec.Body.String()); len(mCSS) >= 2 {
		recCSS := httptest.NewRecorder()
		h.ServeHTTP(recCSS, httptest.NewRequest(http.MethodGet, mCSS[1], nil))
		if recCSS.Code != http.StatusOK || !strings.Contains(recCSS.Header().Get("Content-Type"), "text/css") {
			t.Fatalf("内嵌 CSS 加载失败 %s: status=%d ct=%q", mCSS[1], recCSS.Code, recCSS.Header().Get("Content-Type"))
		}
	}

	// 不存在的 /assets/* 必须仍返回 404，不得误回退 index.html。
	rec404 := httptest.NewRecorder()
	h.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/assets/__missing_asset__.js", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("未知内嵌资源应返回 404，实际 %d", rec404.Code)
	}
}
