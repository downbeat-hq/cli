//go:build !windows

package run

import (
	"os"
	"syscall"
)

// forwardedSignals are passed on to the command. SIGINT and SIGQUIT are
// caught but not passed on (see ignoredSignals): a terminal already sends
// them to the whole process group, command included, and sending them twice
// makes some programs quit hard.
var forwardedSignals = []os.Signal{syscall.SIGTERM, syscall.SIGHUP}

var ignoredSignals = []os.Signal{syscall.SIGINT, syscall.SIGQUIT}
