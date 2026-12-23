// Package tools registers all native tools with the runtime registry.
package tools

import (
	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/internal/tools/file"
	"ssh-remote-mcp/internal/tools/find"
	"ssh-remote-mcp/internal/tools/git"
	"ssh-remote-mcp/internal/tools/grep"
	"ssh-remote-mcp/internal/tools/process"
	"ssh-remote-mcp/internal/tools/system"
)

// RegisterAll registers the native tool set. guard may be nil only in tests
// that do not exercise path based tools.
func RegisterAll(reg *runtime.Registry, guard *runtime.PathGuard) error {
	tools := []runtime.Tool{
		grep.New(guard),
		find.New(guard),
		file.NewReadFile(guard),
		file.NewWriteFile(guard),
		file.NewEditFile(guard),
		file.NewListDir(guard),
		file.NewFileStat(guard),
		process.NewPS(),
		process.NewKill(),
		system.NewSystemInfo(),
		system.NewDiskUsage(guard),
		git.NewGitStatus(guard),
		git.NewGitDiff(guard),
	}
	for _, t := range tools {
		if err := reg.Register(t); err != nil {
			return err
		}
	}
	return nil
}
