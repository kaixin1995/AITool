package chat

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
)

// AdminAPI 在线调试对话管理接口（/api/admin/chat/*）。
type AdminAPI struct {
	svc    *Service
	logger *slog.Logger
}

func NewAdminAPI(svc *Service, logger *slog.Logger) *AdminAPI {
	if logger == nil {
		logger = slog.Default()
	}
	return &AdminAPI{svc: svc, logger: logger}
}

// Mount 注册全部 5 个聊天调试端点。
func (a *AdminAPI) Mount(r chi.Router) {
	r.Get("/models", a.getModels)
	r.Get("/targets", a.getTargets)
	r.Get("/models/{modelId}/targets", a.getModelTargets)
	r.Post("/send", a.send)
	r.Post("/send-stream", a.sendStream)
}

func (a *AdminAPI) getModels(w http.ResponseWriter, r *http.Request) {
	models, err := a.svc.GetModels(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	if models == nil {
		models = []ChatModelItem{}
	}
	writeJSON(w, http.StatusOK, models)
}

func (a *AdminAPI) getTargets(w http.ResponseWriter, r *http.Request) {
	targets, err := a.svc.GetTargets(r.Context(), "")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	if targets == nil {
		targets = []ChatModelTargetItem{}
	}
	writeJSON(w, http.StatusOK, targets)
}

func (a *AdminAPI) getModelTargets(w http.ResponseWriter, r *http.Request) {
	modelID := strings.TrimSpace(chi.URLParam(r, "modelId"))
	if modelID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "modelId is required"})
		return
	}
	targets, err := a.svc.GetTargets(r.Context(), modelID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	if targets == nil {
		targets = []ChatModelTargetItem{}
	}
	writeJSON(w, http.StatusOK, targets)
}

func (a *AdminAPI) send(w http.ResponseWriter, r *http.Request) {
	var req ChatSendRequest
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil || len(raw) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "请求体不能为空"})
		return
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "请求格式无效"})
		return
	}
	if strings.TrimSpace(req.Message) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "消息不能为空"})
		return
	}
	if !hasNonEmptyGUID(req.ModelID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "请选择模型"})
		return
	}
	res := a.svc.Send(r.Context(), req, buildAdminSessionScope(r))
	writeJSON(w, http.StatusOK, res)
}

func (a *AdminAPI) sendStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	var writeMu sync.Mutex
	writeEvent := func(name string, payload any) {
		b, err := json.Marshal(payload)
		if err != nil {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, string(b))
		if flusher != nil {
			flusher.Flush()
		}
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil || len(raw) == 0 {
		writeEvent("error", map[string]string{"message": "请求体不能为空"})
		return
	}
	var req ChatSendRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeEvent("error", map[string]string{"message": "请求格式无效"})
		return
	}
	if strings.TrimSpace(req.Message) == "" {
		writeEvent("error", map[string]string{"message": "消息不能为空"})
		return
	}
	if !hasNonEmptyGUID(req.ModelID) {
		writeEvent("error", map[string]string{"message": "请选择模型"})
		return
	}

	a.svc.SendStream(r.Context(), req, buildAdminSessionScope(r), StreamCallbacks{
		OnToken: func(chunk string) {
			writeEvent("token", map[string]string{"content": chunk})
		},
		OnReasoning: func(chunk string) {
			writeEvent("reasoning", map[string]string{"content": chunk})
		},
		OnMeta: func(res ChatSendResult) {
			writeEvent("meta", res)
		},
		OnDone: func(requestID string) {
			writeEvent("done", map[string]string{"requestId": requestID})
		},
		OnError: func(msg string, attempts []ChatAttemptResult) {
			payload := map[string]any{"message": msg}
			if attempts != nil {
				payload["attempts"] = attempts
			}
			writeEvent("error", payload)
		},
	})
}

func buildAdminSessionScope(r *http.Request) string {
	cookie := ""
	if c, err := r.Cookie("aitool_admin"); err == nil {
		cookie = c.Value
	}
	if cookie == "" {
		cookie = r.Header.Get("Authorization")
	}
	if cookie == "" {
		cookie = r.RemoteAddr
	}
	sum := sha256.Sum256([]byte("admin-chat|" + cookie))
	return "admin-chat:" + hex.EncodeToString(sum[:16])
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
