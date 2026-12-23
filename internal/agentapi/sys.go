package agentapi

import (
	"os"
	goruntime "runtime"
)

func goos() string   { return goruntime.GOOS }
func goarch() string { return goruntime.GOARCH }
func pid() int       { return os.Getpid() }
