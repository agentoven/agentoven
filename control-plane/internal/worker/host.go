// Package worker runs an agent's own code, one step at a time, on a host beside the control plane (ADR-0064
// part 7). The control plane drives the run: it dispatches a step with the run's settings and a run-scoped token,
// the worker reports its effects, state and outcome, and a pause ends the step; a later decision dispatches the next.
package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed all:runtime
var runtimeFS embed.FS

var installMu sync.Mutex

// InstallRuntime writes the embedded agentoven_runtime package under dir and returns the folder to put on
// PYTHONPATH. The folder is named by the package's own digest, so a new build never runs an old copy.
func InstallRuntime(dir string) (string, error) {
	installMu.Lock()
	defer installMu.Unlock()
	h := sha256.New()
	var files []string
	_ = fs.WalkDir(runtimeFS, "runtime", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".py") {
			files = append(files, p)
		}
		return nil
	})
	for _, p := range files {
		b, _ := runtimeFS.ReadFile(p)
		h.Write([]byte(p))
		h.Write(b)
	}
	target := filepath.Join(dir, "runtime-"+hex.EncodeToString(h.Sum(nil))[:16])
	if _, err := os.Stat(filepath.Join(target, "agentoven_runtime", "__init__.py")); err == nil {
		return target, nil
	}
	for _, p := range files {
		b, _ := runtimeFS.ReadFile(p)
		out := filepath.Join(target, strings.TrimPrefix(p, "runtime/"))
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(out, b, 0o444); err != nil {
			return "", err
		}
	}
	return target, nil
}

// Job is one step for a host to run.
type Job struct {
	RunID   string
	Python  string            // the interpreter
	Dir     string            // the step's scratch folder (writable, the working directory)
	CodeDir string            // the version's code (read-only)
	Env     map[string]string // everything the worker is given
	Timeout time.Duration
	// DenyRead is a folder the worker must not read (the server's data); its own code, runtime and scratch
	// folder under it stay readable.
	DenyRead string
}

// Host runs a step's worker to its end.
type Host interface {
	// Run starts the worker and waits for it to exit. stderr is the end of what it wrote there.
	Run(ctx context.Context, job Job) (stderr string, err error)
	Name() string
}

// InlineHost runs the worker as a process beside the control plane, never inside it (ADR-0064 part 7.3): a clean
// environment with only what the job gives, the scratch folder as its home, and the sandbox the platform offers.
type InlineHost struct {
	// Sandbox wraps the command in the platform's confinement; nil runs it unconfined (and says so in the log).
	Sandbox func(job Job, argv []string) ([]string, error)
}

func (h *InlineHost) Name() string { return "inline" }

// baseEnv is what a worker gets from the server's own environment: nothing but how to find programs and
// certificates, and how to reach the network through a proxy. Never a database address, a key or a token.
func baseEnv(job Job) []string {
	env := []string{"HOME=" + job.Dir, "TMPDIR=" + job.Dir, "PYTHONUNBUFFERED=1", "PYTHONDONTWRITEBYTECODE=1",
		"PYTHONNOUSERSITE=1"}
	for _, k := range []string{"PATH", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE",
		"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "TZ"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// ErrTimeout is a step that ran past its time limit.
var ErrTimeout = errors.New("the step ran past its time limit")

func (h *InlineHost) Run(ctx context.Context, job Job) (string, error) {
	argv := []string{job.Python, "-m", "agentoven_runtime.worker"}
	if h.Sandbox != nil {
		var err error
		if argv, err = h.Sandbox(job, argv); err != nil {
			return "", fmt.Errorf("the sandbox could not be set up: %w", err)
		}
	}
	if job.Timeout <= 0 {
		job.Timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, job.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = job.Dir
	cmd.Env = baseEnv(job)
	for k, v := range job.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stderr tailBuffer
	cmd.Stderr = &stderr
	cmd.Stdout = &stderr
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return killGroup(cmd) }
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return stderr.String(), ErrTimeout
	}
	return stderr.String(), err
}

// tailBuffer keeps the last 16 KiB written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Write(p)
	if t.buf.Len() > 16<<10 {
		b := t.buf.Bytes()
		keep := append([]byte(nil), b[len(b)-(16<<10):]...)
		t.buf.Reset()
		t.buf.Write(keep)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}
