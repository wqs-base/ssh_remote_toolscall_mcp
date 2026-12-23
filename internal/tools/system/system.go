// Package system implements the system_info and disk_usage native tools.
package system

import (
	"bufio"
	"context"
	"encoding/json"
	"math"
	"os"
	"os/user"
	goruntime "runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/pkg/protocol"
)

var emptySchema = json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)

// CollectSystemInfo gathers static and /proc based system information.
func CollectSystemInfo() protocol.SystemInfoData {
	info := protocol.SystemInfoData{
		OS:        goruntime.GOOS,
		Arch:      goruntime.GOARCH,
		NumCPU:    goruntime.NumCPU(),
		GoVersion: goruntime.Version(),
	}
	if host, err := os.Hostname(); err == nil {
		info.Hostname = host
	}
	var uts syscall.Utsname
	if err := syscall.Uname(&uts); err == nil {
		info.KernelVersion = charsToString(uts.Version[:])
		info.KernelRelease = charsToString(uts.Release[:])
	}
	if u, err := user.Current(); err == nil {
		info.User = u.Username
		info.UID = u.Uid
		info.Home = u.HomeDir
	}
	if data, err := os.ReadFile("/proc/uptime"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) > 0 {
			if v, err := strconv.ParseFloat(fields[0], 64); err == nil {
				info.UptimeSeconds = v
			}
		}
	}
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) >= 3 {
			info.LoadAvg = fields[:3]
		}
	}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			v, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				continue
			}
			switch fields[0] {
			case "MemTotal:":
				info.MemTotalBytes = v * 1024
			case "MemAvailable:":
				info.MemAvailBytes = v * 1024
			}
		}
	}
	if data, err := os.ReadFile("/proc/stat"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "btime ") {
				if v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "btime ")), 10, 64); err == nil && v > 0 {
					info.BootTime = time.Unix(v, 0).UTC().Format(time.RFC3339)
				}
				break
			}
		}
	}
	return info
}

func charsToString(chars []int8) string {
	b := make([]byte, 0, len(chars))
	for _, c := range chars {
		if c == 0 {
			break
		}
		b = append(b, byte(c))
	}
	return string(b)
}

type systemInfoTool struct{}

// NewSystemInfo creates the system_info tool.
func NewSystemInfo() runtime.Tool { return &systemInfoTool{} }

func (t *systemInfoTool) Name() string { return "system_info" }
func (t *systemInfoTool) Description() string {
	return "Return host, kernel, CPU, memory, load and uptime information."
}
func (t *systemInfoTool) InputSchema() json.RawMessage {
	return emptySchema
}
func (t *systemInfoTool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	data, _ := json.Marshal(CollectSystemInfo())
	return &protocol.ToolResult{Success: true, Data: data}, nil
}

// ---------------------------------------------------------------------------
// disk_usage

var diskSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "Absolute path on the filesystem to inspect (default /)"}
  },
  "additionalProperties": false
}`)

type diskArgs struct {
	Path string `json:"path"`
}

// DiskUsageResult is the structured disk_usage output.
type DiskUsageResult struct {
	Path           string  `json:"path"`
	TotalBytes     uint64  `json:"total_bytes"`
	UsedBytes      uint64  `json:"used_bytes"`
	FreeBytes      uint64  `json:"free_bytes"`
	AvailableBytes uint64  `json:"available_bytes"`
	UsedPercent    float64 `json:"used_percent"`
	TotalFiles     uint64  `json:"total_files"`
	FreeFiles      uint64  `json:"free_files"`
	FSType         string  `json:"fs_type,omitempty"`
}

type diskTool struct{ guard *runtime.PathGuard }

// NewDiskUsage creates the disk_usage tool.
func NewDiskUsage(guard *runtime.PathGuard) runtime.Tool { return &diskTool{guard: guard} }

func (t *diskTool) Name() string { return "disk_usage" }
func (t *diskTool) Description() string {
	return "Return filesystem space usage for a path using statfs."
}
func (t *diskTool) InputSchema() json.RawMessage {
	return diskSchema
}

func (t *diskTool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a diskArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	if a.Path == "" {
		a.Path = "/"
	}
	path, err := t.guard.Resolve(a.Path, true)
	if err != nil {
		return nil, err
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "statfs %s: %v", path, err)
	}
	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	free := st.Bfree * bsize
	avail := st.Bavail * bsize
	used := total - free
	pct := 0.0
	if total > 0 {
		pct = math.Round(float64(used)/float64(total)*10000) / 100
	}
	res := DiskUsageResult{
		Path:           path,
		TotalBytes:     total,
		UsedBytes:      used,
		FreeBytes:      free,
		AvailableBytes: avail,
		UsedPercent:    pct,
		TotalFiles:     st.Files,
		FreeFiles:      st.Ffree,
		FSType:         filesystemType(path),
	}
	data, _ := json.Marshal(res)
	return &protocol.ToolResult{Success: true, Data: data}, nil
}

// filesystemType finds the filesystem type by longest mount point prefix in
// /proc/mounts.
func filesystemType(path string) string {
	f, err := os.Open("/proc/mounts")
	if err != nil {
		return ""
	}
	defer f.Close()
	best := ""
	bestType := ""
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 3 {
			continue
		}
		mountPoint := unescapeMount(fields[1])
		if path == mountPoint || strings.HasPrefix(path, strings.TrimSuffix(mountPoint, "/")+"/") || mountPoint == "/" {
			if len(mountPoint) >= len(best) {
				best = mountPoint
				bestType = fields[2]
			}
		}
	}
	return bestType
}

func unescapeMount(s string) string {
	replacer := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return replacer.Replace(s)
}
