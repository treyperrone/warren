//go:build !windows

package main

import "os"

// bindChildToProcess is a no-op outside Windows: there the signal handler kills the plugin.
func bindChildToProcess(*os.Process) {}
