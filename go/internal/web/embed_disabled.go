//go:build !embed_frontend

package web

import "net/http"

// HasEmbeddedFrontend 报告当前二进制是否内嵌了可用前端 index.html。
func HasEmbeddedFrontend() bool { return false }

func hasEmbeddedFrontend() bool { return false }

func serveEmbeddedSPA(http.ResponseWriter, *http.Request) bool { return false }
