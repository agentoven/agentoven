package worker

// PlatformSandbox returns the confinement this platform offers for inline workers, or nil when it has none
// (see sandbox_darwin.go and sandbox_linux.go).
func PlatformSandbox() func(job Job, argv []string) ([]string, error) {
	return platformSandbox()
}
