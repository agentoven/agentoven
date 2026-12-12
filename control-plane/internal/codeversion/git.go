package codeversion

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// Cloner fetches a repository at a ref into dir and returns the commit it resolved to. The default clones with
// git; tests give their own.
type Cloner func(ctx context.Context, repoURL, ref, dir string) (commit string, err error)

type tokenKey struct{}

// WithToken carries an access token for the next clone (a private repository, Pro). It reaches git as an HTTP
// header through its environment, never in the address, the arguments or an error.
func WithToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, tokenKey{}, token)
}

// TokenFrom is the access token WithToken set, if any.
func TokenFrom(ctx context.Context) string {
	t, _ := ctx.Value(tokenKey{}).(string)
	return t
}

// ErrRepo is a repository that cannot be used as a code source.
var ErrRepo = errors.New("the repository cannot be used")

var refPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// CheckPublicRepo accepts an https address with no credentials in it: the community edition clones public
// repositories only (ADR-0064 part 5.5); private access needs a kitchen code source, which is Pro.
func CheckPublicRepo(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || strings.HasPrefix(raw, "-") || strings.ContainsAny(raw, " \t\r\n") {
		return fmt.Errorf("%w: give an https address (public repositories only)", ErrRepo)
	}
	if u.User != nil {
		return fmt.Errorf("%w: an address must not carry a user or token; private repositories need a code source (Pro)", ErrRepo)
	}
	return nil
}

// CheckRef accepts a branch, tag or commit name.
func CheckRef(ref string) error {
	if ref == "" {
		return nil
	}
	if !refPattern.MatchString(ref) || strings.Contains(ref, "..") {
		return fmt.Errorf("%w: %q is not a branch, tag or commit", ErrRepo, ref)
	}
	return nil
}

// GitClone is the default Cloner: a shallow clone with no identity of the server's user, no prompt, https only.
func GitClone(ctx context.Context, repoURL, ref, dir string) (string, error) {
	home, err := os.MkdirTemp("", "ao-git-home-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(home)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/false", "SSH_ASKPASS=/bin/false", "GIT_ALLOW_PROTOCOL=https",
	}
	if tok := TokenFrom(ctx); tok != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
		env = append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+basic)
	}
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = env
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			msg := strings.TrimSpace(errb.String())
			if len(msg) > 300 {
				msg = msg[:300]
			}
			return "", fmt.Errorf("git %s: %s", args[0], msg)
		}
		return strings.TrimSpace(out.String()), nil
	}
	if _, err := run("init", "-q", dir); err != nil {
		return "", err
	}
	if _, err := run("-C", dir, "remote", "add", "origin", "--", repoURL); err != nil {
		return "", err
	}
	target := ref
	if target == "" {
		target = "HEAD"
	}
	if _, err := run("-C", dir, "fetch", "-q", "--depth", "1", "origin", "--", target); err != nil {
		return "", fmt.Errorf("%w: %v", ErrRepo, err)
	}
	if _, err := run("-C", dir, "checkout", "-q", "FETCH_HEAD"); err != nil {
		return "", err
	}
	commit, err := run("-C", dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if !commitPattern.MatchString(commit) {
		return "", fmt.Errorf("git resolved %q, not a commit", commit)
	}
	return commit, nil
}

// FromRepo clones a public repository at ref (a failed clone fails the deploy, ADR-0064 part 5.3) and returns its
// code and the commit the ref resolved to. Nothing is kept of the clone.
func FromRepo(ctx context.Context, clone Cloner, repoURL, ref string) (*Code, string, error) {
	if err := CheckPublicRepo(repoURL); err != nil {
		return nil, "", err
	}
	if err := CheckRef(ref); err != nil {
		return nil, "", err
	}
	if clone == nil {
		clone = GitClone
	}
	dir, err := os.MkdirTemp("", "ao-code-*")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)
	commit, err := clone(ctx, repoURL, ref, dir)
	if err != nil {
		return nil, "", err
	}
	code, err := FromDir(dir)
	if err != nil {
		return nil, "", err
	}
	return code, commit, nil
}
