//go:build darwin

package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The macOS sandbox: a worker cannot write outside its folder, read the server's data, or connect elsewhere.
func TestTheMacSandboxConfinesAWorker(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 needed")
	}
	sb := platformSandbox()
	if sb == nil {
		t.Skip("no sandbox-exec")
	}
	data := t.TempDir()
	os.WriteFile(filepath.Join(data, "snapshot.json"), []byte("secret"), 0o600)
	step := filepath.Join(data, "workers", "steps", "s1")
	os.MkdirAll(step, 0o700)
	outside := t.TempDir()
	script := `
import socket, os, sys
res = []
try:
    open(sys.argv[1] + "/x", "w").write("x"); res.append("wrote-outside")
except Exception: res.append("no-write-outside")
try:
    open(sys.argv[2]).read(); res.append("read-data")
except Exception: res.append("no-read-data")
try:
    open("ok.txt", "w").write("x"); res.append("wrote-own")
except Exception as e: res.append("no-write-own:" + str(e))
try:
    socket.create_connection(("1.1.1.1", 80), timeout=3); res.append("connected-out")
except Exception: res.append("no-connect-out")
print(" ".join(res))
`
	os.WriteFile(filepath.Join(step, "probe.py"), []byte(script), 0o600)
	job := Job{Dir: step, DenyRead: data, Env: map[string]string{"AGENTOVEN_URL": "http://127.0.0.1:9"}}
	argv, err := sb(job, []string{python, filepath.Join(step, "probe.py"), outside, filepath.Join(data, "snapshot.json")})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(context.Background(), argv[0], argv[1:]...)
	cmd.Dir = step
	out, err := cmd.CombinedOutput()
	got := strings.TrimSpace(string(out))
	if err != nil {
		t.Fatalf("%v: %s", err, got)
	}
	for _, want := range []string{"no-write-outside", "no-read-data", "wrote-own", "no-connect-out"} {
		if !strings.Contains(got, want) {
			t.Fatalf("want %s, got %s", want, got)
		}
	}
}
