//go:build linux

package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	MaybeRunSandboxLauncher() // the test binary is its own launcher, as the server is
	os.Exit(m.Run())
}

// The Linux sandbox on this kernel: writes outside the step folder fail, the server's data is unreadable, a
// namespace cannot be created, and (with Landlock network rules) a connection elsewhere is refused.
func TestTheLinuxSandboxConfinesAWorker(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 needed")
	}
	data := t.TempDir()
	os.WriteFile(filepath.Join(data, "snapshot.json"), []byte("secret"), 0o600)
	step := filepath.Join(data, "workers", "steps", "s1")
	os.MkdirAll(step, 0o700)
	outside := t.TempDir()
	script := `
import socket, os, sys
res = []
def tryit(name, fn):
    try:
        fn(); res.append(name)
    except Exception as e:
        res.append("no-" + name)
tryit("write-outside", lambda: open(sys.argv[1] + "/x", "w").write("x"))
tryit("read-data", lambda: open(sys.argv[2]).read())
tryit("write-own", lambda: open("ok.txt", "w").write("x"))
tryit("unshare", lambda: os.unshare(os.CLONE_NEWUSER))
tryit("connect-out", lambda: socket.create_connection(("1.1.1.1", 80), timeout=3))
print(" ".join(res))
`
	probe := filepath.Join(step, "probe.py")
	os.WriteFile(probe, []byte(script), 0o600)
	job := Job{Dir: step, DenyRead: data, Timeout: time.Minute, Env: map[string]string{"AGENTOVEN_URL": "http://127.0.0.1:9"}}
	argv, err := platformSandbox()(job, []string{python, probe, outside, filepath.Join(data, "snapshot.json")})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = step
	out, err := cmd.CombinedOutput()
	got := string(out)
	t.Logf("%s", got)
	if err != nil {
		t.Fatalf("%v", err)
	}
	for _, want := range []string{"no-write-outside", "no-read-data", "write-own", "no-unshare"} {
		if !strings.Contains(got, want) {
			t.Fatalf("want %s in %s", want, got)
		}
	}
	if strings.Contains(got, "network") && strings.Contains(got, "connect-out") && !strings.Contains(got, "no-connect-out") {
		t.Fatalf("network rules were applied and the connection still went out: %s", got)
	}
}
