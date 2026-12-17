package run

import "os"

// Windows has no signals to pass on; Ctrl-C reaches every process on the
// console, so the wrapper only needs to outlive the command.
var forwardedSignals = []os.Signal{}

var ignoredSignals = []os.Signal{os.Interrupt}
