//go:build !darwin && !linux

package worker

func platformSandbox() func(job Job, argv []string) ([]string, error) { return nil }
