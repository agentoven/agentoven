package codeversion

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type entry struct {
	name, body string
	typ        byte
	mode       int64
	mtime      time.Time
}

func tgz(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		h := &tar.Header{Name: e.name, Typeflag: typ, Mode: mode, Size: int64(len(e.body)), ModTime: e.mtime}
		if typ == tar.TypeSymlink {
			h.Size, h.Linkname = 0, "/etc/passwd"
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

const manifest = `entrypoint: python agent.py
framework: langgraph
variables:
  - name: ORDERS_URL
    required: true
  - name: DB_PASSWORD
    secret: true
`

func TestTheSameCodeHasTheSameDigestHoweverItWasArchived(t *testing.T) {
	a, err := ReadArchive(bytes.NewReader(tgz(t,
		entry{name: "agentoven.yaml", body: manifest},
		entry{name: "agent.py", body: "print(1)", mtime: time.Unix(1, 0)},
		entry{name: "lib/x.py", body: "x=1"})))
	if err != nil {
		t.Fatal(err)
	}
	b, err := ReadArchive(bytes.NewReader(tgz(t,
		entry{name: "proj/lib/x.py", body: "x=1"},
		entry{name: "proj/agent.py", body: "print(1)", mtime: time.Unix(99999, 0)},
		entry{name: "proj/agentoven.yaml", body: manifest},
		entry{name: "proj/.git/HEAD", body: "ref"})))
	if err != nil {
		t.Fatal(err)
	}
	if a.Digest() != b.Digest() {
		t.Fatal("order, a top folder, times and .git must not change the digest")
	}
	if a.Manifest.Entrypoint != "python agent.py" || a.Manifest.Framework != "langgraph" || len(a.Manifest.Variables) != 2 || !DeclaresSecret(a.Manifest) {
		t.Fatalf("manifest: %+v", a.Manifest)
	}
	c, _ := ReadArchive(bytes.NewReader(tgz(t, entry{name: "agentoven.yaml", body: manifest}, entry{name: "agent.py", body: "print(2)"}, entry{name: "lib/x.py", body: "x=1"})))
	if c.Digest() == a.Digest() {
		t.Fatal("other content is another digest")
	}
	// The normalised archive reads back to the same code.
	raw, err := a.Archive()
	if err != nil {
		t.Fatal(err)
	}
	again, err := ReadArchive(bytes.NewReader(raw))
	if err != nil || again.Digest() != a.Digest() {
		t.Fatalf("round trip: %v", err)
	}
	dir := t.TempDir()
	if err := a.ExtractTo(dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "lib", "x.py")); string(got) != "x=1" {
		t.Fatalf("extract: %q", got)
	}
	if info, _ := os.Stat(filepath.Join(dir, "agent.py")); info.Mode().Perm()&0o222 != 0 {
		t.Fatal("the version's files are read-only")
	}
}

func TestUnsafeCodeIsRefused(t *testing.T) {
	cases := map[string][]byte{
		"a link":            tgz(t, entry{name: "x", typ: tar.TypeSymlink}),
		"an absolute path":  tgz(t, entry{name: "/etc/cron.d/x", body: "x"}),
		"a parent path":     tgz(t, entry{name: "../../x", body: "x"}),
		"no files":          tgz(t),
		"not an archive":    []byte("hello"),
		"a bad variable":    tgz(t, entry{name: "agentoven.yaml", body: "variables:\n  - name: lower\n"}),
		"an unknown runner": tgz(t, entry{name: "agentoven.yaml", body: "framework: cobol\n"}),
	}
	for name, raw := range cases {
		if _, err := ReadArchive(bytes.NewReader(raw)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	big := bytes.Repeat([]byte{0}, MaxArchiveBytes+10)
	if _, err := ReadArchive(bytes.NewReader(big)); err == nil {
		t.Error("an oversized upload was accepted")
	}
}

func TestVersionsAreKeptUntilNothingRefersToThem(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	one, _ := ReadArchive(bytes.NewReader(tgz(t, entry{name: "agentoven.yaml", body: manifest}, entry{name: "agent.py", body: "v1"})))
	two, _ := ReadArchive(bytes.NewReader(tgz(t, entry{name: "agentoven.yaml", body: manifest}, entry{name: "agent.py", body: "v2"})))

	v1, created, err := s.Add("k", "a", one, Version{Source: "upload"})
	if err != nil || !created || v1.Number != 1 {
		t.Fatalf("add: %+v %v %v", v1, created, err)
	}
	if again, created, _ := s.Add("k", "a", one, Version{Source: "upload"}); created || again.Number != 1 {
		t.Fatal("deploying the same code again makes no new version")
	}
	v2, _, _ := s.Add("k", "a", two, Version{Source: "upload"})
	if _, current, _ := s.List("k", "a"); current != 1 || v2.Number != 2 {
		t.Fatalf("the first version is current until another is activated: %d", current)
	}

	// Activating needs the required variable; a secret is Pro.
	if _, err := s.Activate("k", "a", 2); !errors.Is(err, ErrMissingRequired) || !strings.Contains(err.Error(), "ORDERS_URL") {
		t.Fatalf("activate without a required variable: %v", err)
	}
	if err := s.SetVariables("k", "a", map[string]string{"DB_PASSWORD": "hunter2"}, false); !errors.Is(err, ErrSecretVariable) {
		t.Fatalf("a value for a declared secret on community: %v", err)
	}
	if err := s.SetVariables("k", "a", map[string]string{"ORDERS_URL": "secret://orders"}, false); !errors.Is(err, ErrSecretVariable) {
		t.Fatalf("a secret reference on community: %v", err)
	}
	if err := s.SetVariables("k", "a", map[string]string{"ORDERS_URL": "https://orders.local"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Activate("k", "a", 2); err != nil {
		t.Fatal(err)
	}

	// The current version and one a run waits on are kept.
	if err := s.Delete("k", "a", 2, nil); !errors.Is(err, ErrInUse) {
		t.Fatalf("delete the current version: %v", err)
	}
	waiting := func(d string) bool { return d == v1.Digest }
	if err := s.Delete("k", "a", 1, waiting); !errors.Is(err, ErrInUse) {
		t.Fatalf("delete a version a run waits on: %v", err)
	}
	if c, err := s.Code("k", "a", v1.Digest); err != nil || c.Digest() != v1.Digest {
		t.Fatalf("read back: %v", err)
	}
	if err := s.Delete("k", "a", 1, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Code("k", "a", v1.Digest); !errors.Is(err, ErrNoVersion) {
		t.Fatalf("a deleted version's code is gone: %v", err)
	}
	if _, err := s.Get("k", "a", 1); !errors.Is(err, ErrNoVersion) {
		t.Fatal("a deleted version is gone")
	}
	if _, _, err := s.List("../x", "a"); err == nil {
		t.Fatal("a kitchen name that is a path is refused")
	}
}

func TestARepositoryIsResolvedToACommitAtDeploy(t *testing.T) {
	fake := func(_ context.Context, repo, ref, dir string) (string, error) {
		if ref == "missing" {
			return "", errors.New("no such branch")
		}
		os.WriteFile(filepath.Join(dir, "agent.py"), []byte("print('"+ref+"')"), 0o644)
		os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
		os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("x"), 0o644)
		return strings.Repeat("a", 40), nil
	}
	code, commit, err := FromRepo(context.Background(), fake, "https://github.com/acme/agent", "main")
	if err != nil || commit != strings.Repeat("a", 40) || len(code.Files) != 1 {
		t.Fatalf("clone: %v %s %d", err, commit, len(code.Files))
	}
	if _, _, err := FromRepo(context.Background(), fake, "https://github.com/acme/agent", "missing"); err == nil {
		t.Fatal("a failed clone fails the deploy")
	}
	for _, bad := range []string{"http://github.com/a/b", "ssh://git@github.com/a/b", "file:///etc", "https://user:tok@github.com/a/b", "-c x"} {
		if _, _, err := FromRepo(context.Background(), fake, bad, ""); !errors.Is(err, ErrRepo) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	if _, _, err := FromRepo(context.Background(), fake, "https://github.com/a/b", "--upload-pack=x"); !errors.Is(err, ErrRepo) {
		t.Error("an option-like ref is refused")
	}
}

// TestGitCloneOfAPublicRepository clones a real public repository. It needs the network, so it runs only when
// AGENTOVEN_GIT_NETWORK_TEST=1.
func TestGitCloneOfAPublicRepository(t *testing.T) {
	if os.Getenv("AGENTOVEN_GIT_NETWORK_TEST") != "1" {
		t.Skip("set AGENTOVEN_GIT_NETWORK_TEST=1 to clone over the network")
	}
	code, commit, err := FromRepo(context.Background(), nil, "https://github.com/octocat/Hello-World", "master")
	if err != nil {
		t.Fatal(err)
	}
	if len(commit) != 40 || len(code.Files) == 0 {
		t.Fatalf("commit %q, %d files", commit, len(code.Files))
	}
	for _, f := range code.Files {
		if hasGitSegment(f.Path) {
			t.Fatalf("repository data kept: %s", f.Path)
		}
	}
}

// A private repository's token reaches git as an HTTP header through its environment, never in its arguments.
func TestATokenReachesGitOnlyThroughItsEnvironment(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "calls.log")
	fake := "#!/bin/sh\necho \"ARGS: $*\" >> " + log + "\nenv | grep GIT_CONFIG >> " + log + "\ncase \"$*\" in *fetch*) exit 1;; esac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ctx := WithToken(context.Background(), "ghp_TOPSECRET")
	if _, err := GitClone(ctx, "https://github.com/acme/private", "main", t.TempDir()); err == nil {
		t.Fatal("the fake fetch fails")
	}
	raw, _ := os.ReadFile(log)
	got := string(raw)
	if strings.Contains(got, "ghp_TOPSECRET") {
		t.Fatalf("the token appeared in plain text: %s", got)
	}
	want := "GIT_CONFIG_VALUE_0=Authorization: Basic eC1hY2Nlc3MtdG9rZW46Z2hwX1RPUFNFQ1JFVA=="
	if !strings.Contains(got, want) {
		t.Fatalf("the header was not given to git: %s", got)
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "ARGS:") && strings.Contains(line, "eC1hY2Nlc3M") {
			t.Fatalf("the credential reached git's arguments: %s", line)
		}
	}
}
