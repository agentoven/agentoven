//go:build darwin

package worker

func platformSandbox() func(job Job, argv []string) ([]string, error) { return nil }
