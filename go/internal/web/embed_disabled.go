//go:build !embed_frontend

package web

import "net/http"

func hasEmbeddedFrontend() bool { return false }

func serveEmbeddedSPA(http.ResponseWriter, *http.Request) bool { return false }
