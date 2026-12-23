// Package agentapi implements the HTTP REST API exposed by remote_tool on the
// remote host's loopback interface.
package agentapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog"

	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/internal/tools/system"
	"ssh-remote-mcp/pkg/protocol"
)

type ctxKey string

const ctxRequestID ctxKey = "request_id"

// Options configures the remote agent HTTP server.
type Options struct {
	Token        string
	DataDir      string
	Listen       string
	MaxBodyBytes int64
	Runtime      runtime.Options
}

// Server exposes the agent API as an http.Handler.
type Server struct {
	opts      Options
	registry  *runtime.Registry
	executor  *runtime.Executor
	shells    *runtime.ShellExecutor
	tasks     *runtime.TaskManager
	log       zerolog.Logger
	startedAt time.Time
	handler   http.Handler
}

// New creates the agent HTTP server.
func New(opts Options, registry *runtime.Registry, executor *runtime.Executor, shells *runtime.ShellExecutor, tasks *runtime.TaskManager, log zerolog.Logger) *Server {
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 8 << 20
	}
	s := &Server{
		opts:      opts,
		registry:  registry,
		executor:  executor,
		shells:    shells,
		tasks:     tasks,
		log:       log,
		startedAt: time.Now().UTC(),
	}
	r := chi.NewRouter()
	r.Use(s.requestIDMiddleware)
	r.Use(s.recoverMiddleware)
	r.Use(s.accessLogMiddleware)
	r.Use(s.authMiddleware)
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		s.writeError(w, r, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "route not found: %s %s", r.Method, r.URL.Path))
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		s.writeError(w, r, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "method %s not allowed for %s", r.Method, r.URL.Path))
	})
	r.Route("/api/v1", func(r chi.Router) {
		r.Use(s.bodyLimitMiddleware)
		r.Get("/health", s.handleHealth)
		r.Get("/info", s.handleInfo)
		r.Get("/tools", s.handleTools)
		r.Post("/tools/execute", s.handleToolExecute)
		r.Post("/shell/execute", s.handleShellExecute)
		r.Post("/tasks", s.handleTaskCreate)
		r.Get("/tasks", s.handleTaskList)
		r.Get("/tasks/{id}", s.handleTaskGet)
		r.Get("/tasks/{id}/output", s.handleTaskOutput)
		r.Post("/tasks/{id}/input", s.handleTaskInput)
		r.Post("/tasks/{id}/cancel", s.handleTaskCancel)
	})
	s.handler = r
	return s
}

// Handler returns the http.Handler for the agent API.
func (s *Server) Handler() http.Handler { return s.handler }

// ---------------------------------------------------------------------------
// Middleware

func (s *Server) requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if !validRequestID(id) {
			id = protocol.NewRequestID()
		}
		w.Header().Set("X-Request-ID", id)
		ctx := context.WithValue(r.Context(), ctxRequestID, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func validRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x21 || id[i] > 0x7e {
			return false
		}
	}
	return true
}

func requestIDFrom(ctx context.Context) string {
	if id, ok := ctx.Value(ctxRequestID).(string); ok && id != "" {
		return id
	}
	return protocol.NewRequestID()
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Write(p []byte) (int, error) {
	if sw.status == 0 {
		sw.status = http.StatusOK
	}
	n, err := sw.ResponseWriter.Write(p)
	sw.bytes += n
	return n, err
}

func (s *Server) accessLogMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		s.log.Info().
			Str("request_id", requestIDFrom(r.Context())).
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Int("status", sw.status).
			Int("bytes", sw.bytes).
			Int64("duration_ms", time.Since(started).Milliseconds()).
			Msg("agent api request")
	})
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error().Interface("panic", rec).Str("stack", string(debug.Stack())).Msg("panic in agent api handler")
				s.writeError(w, r, protocol.NewAPIError(protocol.CodeInternalError, "internal server error"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	expected := []byte(s.opts.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(header, prefix) {
			s.writeError(w, r, protocol.NewAPIError(protocol.CodeUnauthorized, "missing or invalid Authorization header"))
			return
		}
		provided := []byte(strings.TrimPrefix(header, prefix))
		if len(expected) == 0 || subtle.ConstantTimeCompare(provided, expected) != 1 {
			s.writeError(w, r, protocol.NewAPIError(protocol.CodeUnauthorized, "invalid agent token"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, s.opts.MaxBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------------------
// Response helpers

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) writeSuccess(w http.ResponseWriter, r *http.Request, data any) {
	s.writeSuccessWithID(w, requestIDFrom(r.Context()), data)
}

func (s *Server) writeSuccessWithID(w http.ResponseWriter, requestID string, data any) {
	resp, err := protocol.NewSuccessResponse(requestID, data)
	if err != nil {
		s.writeErrorWithID(w, requestID, protocol.NewAPIErrorf(protocol.CodeInternalError, "encode response: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	s.writeErrorWithID(w, requestIDFrom(r.Context()), err)
}

func (s *Server) writeErrorWithID(w http.ResponseWriter, requestID string, err error) {
	apiErr := protocol.AsAPIError(err)
	resp := protocol.NewErrorResponse(requestID, apiErr)
	writeJSON(w, protocol.HTTPStatusForCode(apiErr.Code), resp)
}

func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return protocol.NewAPIError(protocol.CodeInvalidArgument, "request body is required")
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return protocol.NewAPIErrorf(protocol.CodeResourceLimit, "request body exceeds %d bytes", maxErr.Limit)
		}
		if errors.Is(err, io.EOF) {
			return protocol.NewAPIError(protocol.CodeInvalidArgument, "request body is empty")
		}
		return protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid JSON body: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return protocol.NewAPIError(protocol.CodeInvalidArgument, "request body must contain a single JSON value")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Handlers

func (s *Server) healthData() protocol.HealthData {
	return protocol.HealthData{
		Status:          "ok",
		Version:         protocol.Version,
		APIVersion:      protocol.APIVersion,
		ProtocolVersion: protocol.ProtocolVersion,
		OS:              goos(),
		Arch:            goarch(),
		PID:             pid(),
		UptimeSeconds:   int64(time.Since(s.startedAt).Seconds()),
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.writeSuccess(w, r, s.healthData())
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	info := protocol.AgentInfo{
		Agent:          s.healthData(),
		System:         system.CollectSystemInfo(),
		DataDir:        s.opts.DataDir,
		Listen:         s.opts.Listen,
		Capabilities:   []string{"native_tools", "sync_shell", "async_tasks", "stdin", "pty"},
		StartedAt:      s.startedAt.Format(time.RFC3339),
		BinaryVersion:  protocol.Version,
		ProtocolCompat: protocol.ProtocolVersion,
		Limits: map[string]any{
			"max_concurrent_tools": s.opts.Runtime.MaxConcurrentTools,
			"max_concurrent_tasks": s.opts.Runtime.MaxConcurrentTasks,
			"default_tool_timeout": s.opts.Runtime.DefaultToolTimeout.Milliseconds(),
			"max_tool_timeout_ms":  s.opts.Runtime.MaxToolTimeout.Milliseconds(),
			"max_shell_timeout_ms": s.opts.Runtime.MaxShellTimeout.Milliseconds(),
			"max_task_timeout_ms":  s.opts.Runtime.MaxTaskTimeout.Milliseconds(),
			"max_output_size":      s.opts.Runtime.MaxOutputSizeCap,
			"output_segment_size":  s.opts.Runtime.OutputSegmentSize,
			"max_output_read_size": s.opts.Runtime.MaxOutputReadSize,
			"allowed_roots":        s.opts.Runtime.AllowedRoots,
		},
	}
	s.writeSuccess(w, r, info)
}

func (s *Server) handleTools(w http.ResponseWriter, r *http.Request) {
	defs := s.registry.Definitions()
	s.writeSuccess(w, r, map[string]any{"tools": defs, "total": len(defs)})
}

func (s *Server) handleToolExecute(w http.ResponseWriter, r *http.Request) {
	var req protocol.ToolExecuteRequest
	if err := decodeJSON(r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	requestID := requestIDFrom(r.Context())
	if req.RequestID != "" {
		requestID = req.RequestID
	}
	data, err := s.executor.Execute(r.Context(), req)
	if err != nil {
		s.writeErrorWithID(w, requestID, err)
		return
	}
	s.writeSuccessWithID(w, requestID, data)
}

func (s *Server) handleShellExecute(w http.ResponseWriter, r *http.Request) {
	var req protocol.ShellRequest
	if err := decodeJSON(r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.shells.Execute(r.Context(), req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeSuccess(w, r, res)
}

func (s *Server) handleTaskCreate(w http.ResponseWriter, r *http.Request) {
	var req protocol.TaskCreateRequest
	if err := decodeJSON(r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	data, err := s.tasks.CreateTask(r.Context(), req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeSuccess(w, r, data)
}

func (s *Server) handleTaskList(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			s.writeError(w, r, protocol.NewAPIError(protocol.CodeInvalidArgument, "limit must be a positive integer"))
			return
		}
		limit = n
	}
	tasks, err := s.tasks.ListTasks(limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeSuccess(w, r, protocol.TaskListData{Tasks: tasks, Total: len(tasks)})
}

func (s *Server) handleTaskGet(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	info, err := s.tasks.GetTask(id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeSuccess(w, r, info)
}

func (s *Server) handleTaskOutput(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	q := r.URL.Query()
	stream := q.Get("stream")
	var offset, limit int64
	if v := q.Get("offset"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			s.writeError(w, r, protocol.NewAPIError(protocol.CodeInvalidArgument, "offset must be a non-negative integer"))
			return
		}
		offset = n
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			s.writeError(w, r, protocol.NewAPIError(protocol.CodeInvalidArgument, "limit must be a positive integer"))
			return
		}
		limit = n
	}
	data, err := s.tasks.GetOutput(id, stream, offset, limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeSuccess(w, r, data)
}

func (s *Server) handleTaskInput(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req protocol.TaskInputRequest
	if err := decodeJSON(r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	data, err := s.tasks.Input(id, req.Data)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeSuccess(w, r, data)
}

func (s *Server) handleTaskCancel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	data, err := s.tasks.Cancel(id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeSuccess(w, r, data)
}
