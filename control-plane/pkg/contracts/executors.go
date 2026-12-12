package contracts

import (
	"context"
	"errors"
	"time"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// ModeExecutor runs an agent's own process in an execution mode other than local: Docker containers and
// Kubernetes deployments are AgentOven Pro (ADR-0064 part 7.3). The community edition runs an agent's own code on
// the local host or as workers.
type ModeExecutor interface {
	Start(ctx context.Context, agent *models.Agent, info *models.ProcessInfo, env map[string]string) error
	Stop(ctx context.Context, info *models.ProcessInfo) error
}

// ProcessLogLine is one line an agent's process wrote.
type ProcessLogLine struct {
	Timestamp time.Time `json:"timestamp"`
	Stream    string    `json:"stream"` // "stdout" or "stderr"
	Line      string    `json:"line"`
}

// PodLogSource is a ModeExecutor whose processes are pods with logs (Kubernetes).
type PodLogSource interface {
	FindPodForAgent(ctx context.Context, kitchen, agentName string) (string, error)
	RecentLogs(ctx context.Context, podName string, tailLines int) ([]ProcessLogLine, error)
	StreamLogs(ctx context.Context, podName string, tailLines int) (<-chan ProcessLogLine, error)
}

// ErrExecModeIsPro is returned for an execution mode no executor is installed for.
var ErrExecModeIsPro = errors.New("this execution mode is an AgentOven Pro feature: the community edition runs an agent's own code locally or as a worker (contact agentoven@techdwarfs.com, https://agentoven.dev/pricing)")
