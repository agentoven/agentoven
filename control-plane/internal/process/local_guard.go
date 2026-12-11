package process

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// Running an agent's own command, and cloning its repository, are the two ways a caller of the API can
// make the server's machine do something (ADR-0064 part 1, S1, S2, S10). Both are off until the operator turns
// them on. The embedded runner, which is AgentOven's own script, is not affected.

// AllowLocalExecEnv turns on the two switches below. The operator of the server sets it; no API call can.
const AllowLocalExecEnv = "AGENTOVEN_ALLOW_LOCAL_EXEC"

// ErrLocalExecOff is the refusal when an agent asks for its own command or a clone and the operator has not allowed it.
var ErrLocalExecOff = errors.New("running an agent's own command or cloning its repository is off on this server; the operator turns it on with " + AllowLocalExecEnv + "=true")

func localExecAllowed() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(AllowLocalExecEnv))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// checkLocalStart refuses an agent the local executor must not start.
func checkLocalStart(agent *models.Agent) error {
	if agent.Entrypoint != "" || agent.NeedsGitPull() {
		if !localExecAllowed() {
			return ErrLocalExecOff
		}
	}
	// A framework runtime with no entrypoint used to report ready and be answered by the embedded runner, which is
	// not that framework: the caller believed one agent was running and another answered.
	if agent.IsFrameworkNative() && !agent.IsAgenticBot() && agent.Entrypoint == "" {
		return fmt.Errorf("agent %q uses the %s runtime and has no entrypoint: set the command that starts it", agent.Name, agent.Runtime)
	}
	return nil
}

// childEnvAllow names the variables of the server's own environment a local agent process is given. Everything else
// stays with the server: its database address, its secrets, its keys. What the agent needs beyond these, the manager
// passes explicitly.
var childEnvAllow = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "LANG": true, "LANGUAGE": true, "TZ": true,
	"TMPDIR": true, "TEMP": true, "TMP": true, "SHELL": true, "TERM": true,
	"VIRTUAL_ENV": true, "PYTHONHOME": true, "PYTHONPATH": true, "PYTHONUNBUFFERED": true, "PYTHONIOENCODING": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "REQUESTS_CA_BUNDLE": true, "CURL_CA_BUNDLE": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true,
	"http_proxy": true, "https_proxy": true, "no_proxy": true, "all_proxy": true,
	"SYSTEMROOT": true, "SystemRoot": true, "COMSPEC": true, "PATHEXT": true, "USERPROFILE": true, "APPDATA": true,
}

// childEnv is the environment of a local agent process: the allowed part of the server's, then the variables the
// manager set for this agent.
func childEnv(parent []string, extra map[string]string) []string {
	var out []string
	for _, kv := range parent {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if childEnvAllow[name] || strings.HasPrefix(name, "LC_") {
			out = append(out, kv)
		}
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

var scpLike = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[^/\s][^\s]*$`)

// checkCloneURL accepts a repository address that is https, ssh or the scp form of ssh. A path on the server, a
// file:// address, an address that starts with a dash (an option to git) or a git transport helper (ext::) is refused.
func checkCloneURL(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.HasPrefix(raw, "-") || strings.ContainsAny(raw, " \t\r\n") {
		return fmt.Errorf("repository address is not valid")
	}
	if scpLike.MatchString(raw) {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("repository address must be an https or ssh address")
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "ssh":
		return nil
	}
	return fmt.Errorf("repository address must be an https or ssh address, not %q", u.Scheme)
}

// scrubURL removes a password or token written into a repository address, for any text that shows it.
func scrubURL(s string) string {
	return urlUserinfo.ReplaceAllString(s, "$1***@")
}

var urlUserinfo = regexp.MustCompile(`(https?://)[^/@\s]+@`)

// gitEnv is the environment git runs in: none of the server's identity, no prompt, only https and ssh, and ssh with
// no agent and no keys of the server's user.
func gitEnv(tmpHome string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + tmpHome,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=https:ssh",
		"GIT_SSH_COMMAND=ssh -F /dev/null -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes",
	}
}
