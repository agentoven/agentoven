//go:build !linux

package worker

// MaybeRunSandboxLauncher does nothing outside Linux: the macOS sandbox wraps the worker with sandbox-exec.
func MaybeRunSandboxLauncher() {}
