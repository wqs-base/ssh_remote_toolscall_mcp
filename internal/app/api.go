package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"ssh-remote-mcp/internal/host"
	"ssh-remote-mcp/internal/storage"
	"ssh-remote-mcp/pkg/protocol"
)

type localCtxKey string

const localRequestIDKey localCtxKey = "request_id"

func localRequestID(r *http.Request) string {
	if id, ok := r.Context().Value(localRequestIDKey).(string); ok && id != "" {
		return id
	}
	return protocol.NewRequestID()
}

func (a *App) buildRouter() http.Handler {
	r := chi.NewRouter()
	r.Use(a.localRequestIDMiddleware)
	r.Use(a.localRecoverMiddleware)
	r.Use(a.localAccessLogMiddleware)

	r.Handle("/mcp", a.mcpServer)

	r.Route("/api/v1", func(r chi.Router) {
		r.Use(localBodyLimitMiddleware(1 << 20))
		r.Get("/health", a.handleLocalHealth)
		r.Get("/hosts", a.handleListHosts)
		r.Post("/hosts", a.handleAddHost)
		r.Get("/hosts/{id}", a.handleGetHost)
		r.Put("/hosts/{id}", a.handleUpdateHost)
		r.Delete("/hosts/{id}", a.handleDeleteHost)
		r.Post("/hosts/{id}/connect", a.handleConnectHost)
		r.Post("/hosts/{id}/disconnect", a.handleDisconnectHost)
		r.Get("/hosts/{id}/status", a.handleHostStatus)
		r.Post("/hosts/{id}/agent/install", a.handleAgentInstall)
		r.Post("/hosts/{id}/agent/start", a.handleAgentStart)
		r.Post("/hosts/{id}/agent/stop", a.handleAgentStop)
		r.Get("/hosts/{id}/agent/status", a.handleAgentStatus)
	})

	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		a.writeLocalError(w, r, &protocol.APIError{Code: "NOT_FOUND", Message: "route not found: " + r.Method + " " + r.URL.Path})
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		a.writeLocalError(w, r, &protocol.APIError{Code: "METHOD_NOT_ALLOWED", Message: "method not allowed: " + r.Method + " " + r.URL.Path})
	})
	return r
}

func (a *App) localRequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if id == "" || len(id) > 128 {
			id = protocol.NewRequestID()
		}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), localRequestIDKey, id)))
	})
}

type localStatusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (sw *localStatusWriter) WriteHeader(code int) {
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *localStatusWriter) Write(p []byte) (int, error) {
	if sw.status == 0 {
		sw.status = http.StatusOK
	}
	n, err := sw.ResponseWriter.Write(p)
	sw.bytes += n
	return n, err
}

func (a *App) localAccessLogMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		sw := &localStatusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		// Avoid logging request bodies, headers or query strings.
		a.log.Info().
			Str("request_id", localRequestID(r)).
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Int("status", sw.status).
			Int("bytes", sw.bytes).
			Int64("duration_ms", time.Since(started).Milliseconds()).
			Msg("local api request")
	})
}

func (a *App) localRecoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				a.log.Error().Interface("panic", rec).Str("stack", string(debug.Stack())).Msg("panic in local handler")
				a.writeLocalError(w, r, protocol.NewAPIError(protocol.CodeInternalError, "internal server error"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func localBodyLimitMiddleware(limit int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func decodeLocalJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return &protocol.APIError{Code: protocol.CodeInvalidArgument, Message: "request body is required"}
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return &protocol.APIError{Code: protocol.CodeResourceLimit, Message: "request body too large"}
		}
		if errors.Is(err, io.EOF) {
			return &protocol.APIError{Code: protocol.CodeInvalidArgument, Message: "request body is empty"}
		}
		return &protocol.APIError{Code: protocol.CodeInvalidArgument, Message: "invalid JSON body: " + err.Error()}
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return &protocol.APIError{Code: protocol.CodeInvalidArgument, Message: "request body must contain a single JSON value"}
	}
	return nil
}

func (a *App) writeLocalJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (a *App) writeLocalSuccess(w http.ResponseWriter, r *http.Request, status int, data any) {
	resp, err := protocol.NewSuccessResponse(localRequestID(r), data)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalJSON(w, status, resp)
}

func (a *App) writeLocalError(w http.ResponseWriter, r *http.Request, err error) {
	apiErr := &protocol.APIError{}
	status := http.StatusInternalServerError
	var ae *protocol.APIError
	var nr *host.NotReadyError
	switch {
	case errors.As(err, &nr):
		apiErr = &protocol.APIError{Code: "HOST_NOT_READY", Message: nr.Error()}
		status = http.StatusConflict
	case errors.As(err, &ae):
		apiErr = ae
		status = protocol.HTTPStatusForCode(ae.Code)
		if ae.Code == "NOT_FOUND" {
			status = http.StatusNotFound
		}
	case errors.Is(err, storage.ErrNotFound):
		apiErr = &protocol.APIError{Code: "NOT_FOUND", Message: err.Error()}
		status = http.StatusNotFound
	case errors.Is(err, context.DeadlineExceeded):
		apiErr = &protocol.APIError{Code: protocol.CodeTaskTimeout, Message: "request timed out"}
		status = http.StatusGatewayTimeout
	default:
		apiErr = &protocol.APIError{Code: protocol.CodeInternalError, Message: err.Error()}
		status = http.StatusInternalServerError
	}
	resp := protocol.NewErrorResponse(localRequestID(r), apiErr)
	a.writeLocalJSON(w, status, resp)
}

// ---------------------------------------------------------------------------
// Local management API handlers

func (a *App) handleLocalHealth(w http.ResponseWriter, r *http.Request) {
	a.writeLocalSuccess(w, r, http.StatusOK, map[string]any{
		"status":           "ok",
		"version":          protocol.Version,
		"listen":           a.cfg.Server.Listen,
		"protocol_version": protocol.ProtocolVersion,
	})
}

func (a *App) handleListHosts(w http.ResponseWriter, r *http.Request) {
	hosts, err := a.hostMgr.ListHosts(r.Context())
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusOK, map[string]any{"hosts": hosts, "total": len(hosts)})
}

func (a *App) handleAddHost(w http.ResponseWriter, r *http.Request) {
	var in host.AddHostInput
	if err := decodeLocalJSON(r, &in); err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	h, err := a.hostMgr.AddHost(r.Context(), in)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	st, err := a.hostMgr.GetStatus(r.Context(), h.ID)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusCreated, map[string]any{"host": h, "status": st})
}

func (a *App) handleGetHost(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	h, err := a.hostMgr.GetHost(r.Context(), id)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	st, err := a.hostMgr.GetStatus(r.Context(), id)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusOK, map[string]any{"host": h, "status": st})
}

func (a *App) handleUpdateHost(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var in host.UpdateHostInput
	if err := decodeLocalJSON(r, &in); err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	h, err := a.hostMgr.UpdateHost(r.Context(), id, in)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	st, err := a.hostMgr.GetStatus(r.Context(), id)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusOK, map[string]any{"host": h, "status": st})
}

func (a *App) handleDeleteHost(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := a.hostMgr.RemoveHost(r.Context(), id); err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusOK, map[string]any{"removed": true, "host_id": id})
}

func (a *App) handleConnectHost(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	st, err := a.hostMgr.Connect(ctx, id)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusOK, st)
}

func (a *App) handleDisconnectHost(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	st, err := a.hostMgr.Disconnect(r.Context(), id)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusOK, st)
}

func (a *App) handleHostStatus(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	st, err := a.hostMgr.GetStatus(r.Context(), id)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusOK, st)
}

func (a *App) handleAgentInstall(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	st, err := a.hostMgr.InstallAgent(ctx, id)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusOK, st)
}

func (a *App) handleAgentStart(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	st, err := a.hostMgr.StartAgent(ctx, id)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusOK, st)
}

func (a *App) handleAgentStop(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	st, err := a.hostMgr.StopAgent(r.Context(), id)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusOK, st)
}

func (a *App) handleAgentStatus(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := a.hostMgr.AgentStatus(ctx, id)
	if err != nil {
		a.writeLocalError(w, r, err)
		return
	}
	a.writeLocalSuccess(w, r, http.StatusOK, st)
}
