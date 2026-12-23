package runtime

import (
	"time"
)

// Options configures the remote agent runtime: limits, timeouts and storage.
type Options struct {
	DataDir              string
	AllowedRoots         []string
	MaxConcurrentTools   int
	MaxConcurrentTasks   int
	DefaultToolTimeout   time.Duration
	MaxToolTimeout       time.Duration
	DefaultShellTimeout  time.Duration
	MaxShellTimeout      time.Duration
	DefaultTaskTimeout   time.Duration
	MaxTaskTimeout       time.Duration
	DefaultMaxOutputSize int64
	MaxOutputSizeCap     int64
	OutputSegmentSize    int64
	MaxOutputReadSize    int64
	MaxTasksRetained     int
	TaskRetention        time.Duration
	KillGrace            time.Duration
}

// ApplyDefaults fills zero values with safe defaults.
func (o *Options) ApplyDefaults() {
	if len(o.AllowedRoots) == 0 {
		o.AllowedRoots = []string{"/"}
	}
	if o.MaxConcurrentTools <= 0 {
		o.MaxConcurrentTools = 8
	}
	if o.MaxConcurrentTasks <= 0 {
		o.MaxConcurrentTasks = 16
	}
	if o.DefaultToolTimeout <= 0 {
		o.DefaultToolTimeout = 30 * time.Second
	}
	if o.MaxToolTimeout <= 0 {
		o.MaxToolTimeout = 5 * time.Minute
	}
	if o.DefaultShellTimeout <= 0 {
		o.DefaultShellTimeout = 30 * time.Second
	}
	if o.MaxShellTimeout <= 0 {
		o.MaxShellTimeout = time.Hour
	}
	if o.DefaultTaskTimeout <= 0 {
		o.DefaultTaskTimeout = time.Hour
	}
	if o.MaxTaskTimeout <= 0 {
		o.MaxTaskTimeout = 24 * time.Hour
	}
	if o.DefaultMaxOutputSize <= 0 {
		o.DefaultMaxOutputSize = 1 << 20
	}
	if o.MaxOutputSizeCap <= 0 {
		o.MaxOutputSizeCap = 64 << 20
	}
	if o.OutputSegmentSize <= 0 {
		o.OutputSegmentSize = 1 << 20
	}
	if o.MaxOutputReadSize <= 0 {
		o.MaxOutputReadSize = 1 << 20
	}
	if o.MaxTasksRetained <= 0 {
		o.MaxTasksRetained = 500
	}
	if o.TaskRetention <= 0 {
		o.TaskRetention = 7 * 24 * time.Hour
	}
	if o.KillGrace <= 0 {
		o.KillGrace = 3 * time.Second
	}
}
