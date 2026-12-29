//go:build !windows

package main

// bindChildrenToThisProcess is a no-op outside Windows: there the signal handler kills the plugin.
func bindChildrenToThisProcess() {}
