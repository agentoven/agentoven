//go:build linux

package worker

// The Linux sandbox (Landlock, seccomp, resource limits from a re-exec launcher) is built in the next step;
// until then an inline worker runs unconfined, with a clean environment only.
func platformSandbox() func(job Job, argv []string) ([]string, error) { return nil }
