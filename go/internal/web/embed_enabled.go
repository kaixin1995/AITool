//go:build embed_frontend

package web

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:embedded_wwwroot
var embeddedFrontendFS embed.FS

func embeddedSubFS() fs.FS {
	sub, err := fs.Sub(embeddedFrontendFS, "embedded_wwwroot")
	if err != nil {
		return nil
	}
	return sub
}

// HasEmbeddedFrontend 报告当前二进制是否内嵌了可用前端 index.html。
func HasEmbeddedFrontend() bool { return hasEmbeddedFrontend() }

func hasEmbeddedFrontend() bool {
	sub := embeddedSubFS()
	if sub == nil {
		return false
	}
	_, err := fs.Stat(sub, "index.html")
	return err == nil
}

func serveEmbeddedSPA(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	sub := embeddedSubFS()
	if sub == nil {
		return false
	}
	clean := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if clean != "" && strings.HasPrefix(clean, "assets/") {
		if data, err := fs.ReadFile(sub, clean); err == nil {
			if ct := staticContentType(path.Ext(clean)); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return true
		}
		return false
	}
	if clean != "" && clean != "." {
		if fi, err := fs.Stat(sub, clean); err == nil && !fi.IsDir() {
			if data, rerr := fs.ReadFile(sub, clean); rerr == nil {
				if ct := staticContentType(path.Ext(clean)); ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return true
			}
		}
	}
	if data, err := fs.ReadFile(sub, "index.html"); err == nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return true
	}
	return false
}
