//go:build darwin

package worker

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog/log"
)

// macOS (development) confines an inline worker with sandbox-exec (ADR-0064 part 7.3): no writes outside the step's
// folder, no reads of the server's own data, and outbound connections only to the control plane and, when the
// worker calls its model directly, the model's port. macOS cannot name a remote host in a profile, so the model
// rule admits that port on any host: this confines a developer's laptop, it is not the production boundary.
func platformSandbox() func(job Job, argv []string) ([]string, error) {
	if _, err := os.Stat("/usr/bin/sandbox-exec"); err != nil {
		log.Warn().Msg("worker: /usr/bin/sandbox-exec is missing; inline workers run unconfined")
		return nil
	}
	return func(job Job, argv []string) ([]string, error) {
		profile, err := darwinProfile(job)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(job.Dir, ".sandbox.sb")
		if err := os.WriteFile(path, []byte(profile), 0o400); err != nil {
			return nil, err
		}
		return append([]string{"/usr/bin/sandbox-exec", "-f", path}, argv...), nil
	}
}

func sbQuote(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func darwinProfile(job Job) (string, error) {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")
	// Writes: the step's folder only (and the null and tty devices).
	b.WriteString("(deny file-write*)\n")
	fmt.Fprintf(&b, "(allow file-write* (subpath %s) (literal \"/dev/null\") (literal \"/dev/dtracehelper\") (regex #\"^/dev/tty\"))\n", sbQuote(realPath(job.Dir)))
	// Reads: not the server's data (its snapshot, keys and journals); the worker's own code and runtime under it stay readable.
	if data := job.DenyRead; data != "" {
		fmt.Fprintf(&b, "(deny file-read* (subpath %s))\n", sbQuote(realPath(data)))
		for _, allow := range []string{job.Dir, job.CodeDir, job.Env["PYTHONPATH"]} {
			if allow != "" {
				fmt.Fprintf(&b, "(allow file-read* (subpath %s))\n", sbQuote(realPath(allow)))
			}
		}
	}
	// Network: the control plane, and the model's port when the worker calls it directly; DNS through the resolver.
	b.WriteString("(deny network-outbound)\n")
	b.WriteString("(allow network-outbound (literal \"/private/var/run/mDNSResponder\"))\n")
	for _, raw := range []string{job.Env["AGENTOVEN_URL"], job.Env["AGENTOVEN_MODEL_BASE_URL"]} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("sandbox: %q is not an address", raw)
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
		}
		host := u.Hostname()
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			fmt.Fprintf(&b, "(allow network-outbound (remote ip \"localhost:%s\"))\n", port)
		} else {
			fmt.Fprintf(&b, "(allow network-outbound (remote ip \"*:%s\"))\n", port)
		}
	}
	return b.String(), nil
}
