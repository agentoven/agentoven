package process

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

func TestChildEnvDropsTheServersSecretsAndKeepsWhatAProcessNeeds(t *testing.T) {
	parent := []string{
		"PATH=/usr/bin", "HOME=/home/x", "LC_ALL=C", "HTTPS_PROXY=http://p:3128",
		"DATABASE_URL=postgres://u:pw@db/x", "AGENTOVEN_SA_SECRET=s", "AGENTOVEN_ADMIN_PASSWORD=p",
		"AGENTOVEN_SECRET_KEK=k", "AWS_SECRET_ACCESS_KEY=a", "OPENAI_API_KEY=sk-server",
	}
	got := strings.Join(childEnv(parent, map[string]string{"AGENT_NAME": "a1", "AGENT_API_KEY": "scoped"}), "\n")
	for _, bad := range []string{"DATABASE_URL", "AGENTOVEN_SA_SECRET", "AGENTOVEN_ADMIN_PASSWORD", "AGENTOVEN_SECRET_KEK", "AWS_SECRET_ACCESS_KEY", "OPENAI_API_KEY"} {
		if strings.Contains(got, bad) {
			t.Errorf("%s must not reach an agent process:\n%s", bad, got)
		}
	}
	for _, want := range []string{"PATH=/usr/bin", "HOME=/home/x", "LC_ALL=C", "HTTPS_PROXY=http://p:3128", "AGENT_NAME=a1", "AGENT_API_KEY=scoped"} {
		if !strings.Contains(got, want) {
			t.Errorf("%s should be passed:\n%s", want, got)
		}
	}
}

func TestACloneAddressMustBeHTTPSOrSSH(t *testing.T) {
	ok := []string{"https://github.com/o/r.git", "ssh://git@github.com/o/r.git", "git@github.com:o/r.git", "https://user:tok@host.example/o/r"}
	bad := []string{"", "file:///etc", "/srv/repos/x", "../x", "ext::sh -c id", "http://host/r", "git://host/r", "-uevil", "https://", "ftp://h/r", "https://h/r --upload-pack=x", "~/x"}
	for _, u := range ok {
		if err := checkCloneURL(u); err != nil {
			t.Errorf("%q should be accepted: %v", u, err)
		}
	}
	for _, u := range bad {
		if err := checkCloneURL(u); err == nil {
			t.Errorf("%q must be refused", u)
		}
	}
}

func TestATokenInARepositoryAddressIsNotShownInAnError(t *testing.T) {
	got := scrubURL("fatal: unable to access 'https://bob:ghp_secret@github.com/o/r.git/': 403")
	if strings.Contains(got, "ghp_secret") || strings.Contains(got, "bob") {
		t.Fatalf("the credential leaked: %s", got)
	}
}

func TestAgentsOwnCommandAndCloneAreOffUntilTheOperatorAllowsThem(t *testing.T) {
	t.Setenv(AllowLocalExecEnv, "")
	withCmd := &models.Agent{Name: "a", Entrypoint: "python x.py"}
	if err := checkLocalStart(withCmd); !errors.Is(err, ErrLocalExecOff) {
		t.Fatalf("an entrypoint must be refused by default: %v", err)
	}
	withRepo := &models.Agent{Name: "a", Runtime: models.RuntimeLangGraph, RepoURL: "https://github.com/o/r", Entrypoint: ""}
	if err := checkLocalStart(withRepo); err == nil {
		t.Fatal("a clone must be refused by default")
	}
	embedded := &models.Agent{Name: "a", Runtime: models.RuntimeAgentOven}
	if err := checkLocalStart(embedded); err != nil {
		t.Fatalf("the embedded runner is AgentOven's own script and needs no switch: %v", err)
	}
	t.Setenv(AllowLocalExecEnv, "true")
	if err := checkLocalStart(withCmd); err != nil {
		t.Fatalf("the operator allowed it: %v", err)
	}
}

func TestAFrameworkRuntimeWithNoEntrypointIsRefused(t *testing.T) {
	t.Setenv(AllowLocalExecEnv, "true")
	a := &models.Agent{Name: "a", Runtime: models.RuntimeLangGraph}
	if err := checkLocalStart(a); err == nil || !strings.Contains(err.Error(), "no entrypoint") {
		t.Fatalf("a framework agent with no entrypoint must not be answered by the embedded runner: %v", err)
	}
}

// The tests of the process manager start fake processes with an entrypoint of their own, so they run with the
// operator's switch on; the tests above set it themselves to check the default.
func TestMain(m *testing.M) {
	os.Setenv(AllowLocalExecEnv, "true")
	os.Exit(m.Run())
}
