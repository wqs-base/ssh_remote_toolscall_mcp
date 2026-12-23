// Package process implements the ps and kill native tools.
package process

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/pkg/protocol"
)

var psSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "filter": {"type": "string", "description": "Case-insensitive substring matched against process name, command line or PID"},
    "sort": {"type": "string", "enum": ["pid", "cpu", "mem", "name"], "default": "pid", "description": "Sort field (cpu and mem descending)"},
    "limit": {"type": "integer", "minimum": 1, "maximum": 1000, "default": 100, "description": "Maximum number of processes to return"}
  },
  "additionalProperties": false
}`)

type psArgs struct {
	Filter string `json:"filter"`
	Sort   string `json:"sort"`
	Limit  int    `json:"limit"`
}

// ProcessInfo describes one process.
type ProcessInfo struct {
	PID            int    `json:"pid"`
	PPID           int    `json:"ppid"`
	Pgrp           int    `json:"pgrp"`
	Name           string `json:"name"`
	Command        string `json:"command"`
	State          string `json:"state"`
	User           string `json:"user,omitempty"`
	CPUTimeMs      uint64 `json:"cpu_time_ms"`
	MemoryRSSBytes int64  `json:"memory_rss_bytes"`
	StartTimeTicks uint64 `json:"start_time_ticks"`
}

// PSResult is the structured ps output.
type PSResult struct {
	Processes []ProcessInfo `json:"processes"`
	Total     int           `json:"total"`
	Truncated bool          `json:"truncated"`
}

type psTool struct{}

// NewPS creates the ps tool.
func NewPS() runtime.Tool { return &psTool{} }

func (t *psTool) Name() string { return "ps" }
func (t *psTool) Description() string {
	return "List processes from /proc with optional filter, sort and limit."
}
func (t *psTool) InputSchema() json.RawMessage {
	return psSchema
}

func (t *psTool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a psArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	if a.Limit <= 0 {
		a.Limit = 100
	}
	if a.Sort == "" {
		a.Sort = "pid"
	}
	switch a.Sort {
	case "pid", "cpu", "mem", "name":
	default:
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid sort field %q", a.Sort)
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "read /proc: %v", err)
	}
	pageSize := int64(os.Getpagesize())
	userCache := map[string]string{}
	filterLower := strings.ToLower(a.Filter)
	procs := make([]ProcessInfo, 0, 128)
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "ps cancelled: %v", err)
		}
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		stat, name, err := readProcStatFull(pid)
		if err != nil {
			continue
		}
		command := readCmdline(pid)
		if command == "" {
			command = name
		}
		if filterLower != "" {
			haystack := strings.ToLower(name + " " + command + " " + strconv.Itoa(pid))
			if !strings.Contains(haystack, filterLower) {
				continue
			}
		}
		pi := ProcessInfo{
			PID:            pid,
			PPID:           stat.PPID,
			Pgrp:           stat.Pgrp,
			Name:           name,
			Command:        command,
			State:          stat.State,
			CPUTimeMs:      (stat.Utime + stat.Stime) * 10, // Linux USER_HZ is 100 on supported targets
			MemoryRSSBytes: stat.RSSPages * pageSize,
			StartTimeTicks: stat.StartTime,
		}
		if uid := readProcUID(pid); uid != "" {
			if u, ok := userCache[uid]; ok {
				pi.User = u
			} else {
				name := uid
				if uu, err := user.LookupId(uid); err == nil {
					name = uu.Username
				}
				userCache[uid] = name
				pi.User = name
			}
		}
		procs = append(procs, pi)
	}
	switch a.Sort {
	case "cpu":
		sort.SliceStable(procs, func(i, j int) bool {
			if procs[i].CPUTimeMs != procs[j].CPUTimeMs {
				return procs[i].CPUTimeMs > procs[j].CPUTimeMs
			}
			return procs[i].PID < procs[j].PID
		})
	case "mem":
		sort.SliceStable(procs, func(i, j int) bool {
			if procs[i].MemoryRSSBytes != procs[j].MemoryRSSBytes {
				return procs[i].MemoryRSSBytes > procs[j].MemoryRSSBytes
			}
			return procs[i].PID < procs[j].PID
		})
	case "name":
		sort.SliceStable(procs, func(i, j int) bool {
			if procs[i].Name != procs[j].Name {
				return procs[i].Name < procs[j].Name
			}
			return procs[i].PID < procs[j].PID
		})
	default:
		sort.SliceStable(procs, func(i, j int) bool { return procs[i].PID < procs[j].PID })
	}
	res := &PSResult{Total: len(procs)}
	if len(procs) > a.Limit {
		res.Truncated = true
		procs = procs[:a.Limit]
	}
	res.Processes = procs
	data, _ := json.Marshal(res)
	return &protocol.ToolResult{Success: true, Data: data, Metadata: protocol.ToolMetadata{Truncated: res.Truncated}}, nil
}

func readProcStatFull(pid int) (*runtime.ProcStat, string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return nil, "", err
	}
	s := string(raw)
	open := strings.IndexByte(s, '(')
	closeIdx := strings.LastIndexByte(s, ')')
	if open < 0 || closeIdx <= open {
		return nil, "", errors.New("malformed stat")
	}
	name := s[open+1 : closeIdx]
	st, err := runtime.ReadProcStat(pid)
	if err != nil {
		return nil, "", err
	}
	return st, name, nil
}

func readCmdline(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || len(data) == 0 {
		return ""
	}
	parts := strings.Split(string(data), "\x00")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " ")
}

func readProcUID(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "Uid:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				return fields[1]
			}
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// kill

var killSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "pid": {"type": "integer", "minimum": 2, "description": "Target process ID (must be > 1 and not the agent itself)"},
    "signal": {"type": "string", "default": "TERM", "description": "Signal name (TERM, KILL, INT, HUP, USR1, USR2, ...) or number"},
    "start_identity": {"type": "string", "description": "Optional expected start identity (from ps) to guard against PID reuse"}
  },
  "required": ["pid"],
  "additionalProperties": false
}`)

type killArgs struct {
	PID           int    `json:"pid"`
	Signal        string `json:"signal"`
	StartIdentity string `json:"start_identity"`
}

// KillResult is the structured kill output.
type KillResult struct {
	PID           int    `json:"pid"`
	Signal        string `json:"signal"`
	Name          string `json:"name,omitempty"`
	StartIdentity string `json:"start_identity,omitempty"`
	Delivered     bool   `json:"delivered"`
}

type killTool struct{}

// NewKill creates the kill tool.
func NewKill() runtime.Tool { return &killTool{} }

func (t *killTool) Name() string { return "kill" }
func (t *killTool) Description() string {
	return "Send a signal to a process after validating the PID and optional start-time identity."
}
func (t *killTool) InputSchema() json.RawMessage { return killSchema }

func (t *killTool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a killArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	if a.PID <= 1 {
		return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, "refusing to signal pid <= 1")
	}
	if a.PID == os.Getpid() {
		return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, "refusing to signal the agent process itself")
	}
	sig, err := runtime.ParseSignal(a.Signal)
	if err != nil {
		return nil, err
	}
	st, name, err := readProcStatFull(a.PID)
	if err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "process %d not found: %v", a.PID, err)
	}
	identity := "starttime:" + strconv.FormatUint(st.StartTime, 10)
	if a.StartIdentity != "" && a.StartIdentity != identity {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument,
			"process identity mismatch for pid %d: expected %s, actual %s", a.PID, a.StartIdentity, identity)
	}
	if err := ctx.Err(); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "kill cancelled: %v", err)
	}
	if err := syscall.Kill(a.PID, sig); err != nil {
		if errors.Is(err, syscall.EPERM) {
			return nil, protocol.NewAPIErrorf(protocol.CodePermissionDenied, "permission denied signalling pid %d", a.PID)
		}
		if errors.Is(err, syscall.ESRCH) {
			return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "process %d no longer exists", a.PID)
		}
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "kill %d: %v", a.PID, err)
	}
	res := &KillResult{PID: a.PID, Signal: signalName(sig), Name: name, StartIdentity: identity, Delivered: true}
	data, _ := json.Marshal(res)
	return &protocol.ToolResult{Success: true, Data: data}, nil
}

func signalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGTERM:
		return "TERM"
	case syscall.SIGKILL:
		return "KILL"
	case syscall.SIGINT:
		return "INT"
	case syscall.SIGHUP:
		return "HUP"
	case syscall.SIGQUIT:
		return "QUIT"
	case syscall.SIGUSR1:
		return "USR1"
	case syscall.SIGUSR2:
		return "USR2"
	case syscall.SIGSTOP:
		return "STOP"
	case syscall.SIGCONT:
		return "CONT"
	case syscall.SIGALRM:
		return "ALRM"
	case syscall.SIGPIPE:
		return "PIPE"
	case syscall.SIGCHLD:
		return "CHLD"
	default:
		return strconv.Itoa(int(sig))
	}
}
