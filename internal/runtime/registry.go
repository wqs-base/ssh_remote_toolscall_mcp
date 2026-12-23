package runtime

import (
	"context"
	"encoding/json"
	"sort"
	"sync"

	"ssh-remote-mcp/pkg/protocol"
)

// Tool is the interface every native tool implements. It deliberately does not
// depend on any MCP SDK type.
type Tool interface {
	Name() string
	Description() string
	InputSchema() json.RawMessage
	Execute(ctx context.Context, args json.RawMessage) (*protocol.ToolResult, error)
}

// Registry holds the registered native tools and validates invocations.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

// NewRegistry creates an empty tool registry.
func NewRegistry() *Registry {
	return &Registry{tools: make(map[string]Tool)}
}

// Register adds a tool. Duplicate names and empty names are rejected.
func (r *Registry) Register(t Tool) error {
	if t == nil || t.Name() == "" {
		return protocol.NewAPIError(protocol.CodeInternalError, "tool must have a name")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tools[t.Name()]; exists {
		return protocol.NewAPIErrorf(protocol.CodeInternalError, "tool %q already registered", t.Name())
	}
	r.tools[t.Name()] = t
	return nil
}

// MustRegister registers a tool and panics on error.
func (r *Registry) MustRegister(t Tool) {
	if err := r.Register(t); err != nil {
		panic(err)
	}
}

// Get returns a tool by name.
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Names returns the sorted tool names.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.tools))
	for name := range r.tools {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Definitions returns the tool definitions sorted by name.
func (r *Registry) Definitions() []protocol.ToolDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]protocol.ToolDefinition, 0, len(names))
	for _, name := range names {
		t := r.tools[name]
		out = append(out, protocol.ToolDefinition{
			Name:        t.Name(),
			Description: t.Description(),
			InputSchema: t.InputSchema(),
		})
	}
	return out
}

// Prepare resolves a tool and validates its arguments against its schema.
func (r *Registry) Prepare(name string, args json.RawMessage) (Tool, error) {
	if name == "" {
		return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, "tool name is required")
	}
	t, ok := r.Get(name)
	if !ok {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolNotFound, "tool %q not found", name).
			WithDetails(map[string]any{"available_tools": r.Names()})
	}
	if err := ValidateArgs(t.InputSchema(), args); err != nil {
		return nil, err
	}
	return t, nil
}

// Execute runs a tool with schema validation and metadata handling.
func (r *Registry) Execute(ctx context.Context, name string, args json.RawMessage) (*protocol.ToolResult, error) {
	t, err := r.Prepare(name, args)
	if err != nil {
		return nil, err
	}
	res, err := t.Execute(ctx, args)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, protocol.NewAPIError(protocol.CodeInternalError, "tool returned nil result")
	}
	if res.Error != nil {
		code := res.Error.Code
		if code == "" {
			code = protocol.CodeToolExecutionFailed
		}
		return nil, protocol.NewAPIError(code, res.Error.Message)
	}
	return res, nil
}
