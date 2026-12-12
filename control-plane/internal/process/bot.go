package process

import (
	"context"
	"fmt"
	"os"

	"github.com/agentoven/agentoven/control-plane/pkg/contracts"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// botBinary is the ao-bot executable an unconfined local bot runs (development only).
func botBinary() string {
	if b := os.Getenv("AGENTOVEN_BOT_BINARY"); b != "" {
		return b
	}
	return "ao-bot"
}

// applyBotLaunch makes a bot's environment what the bot manager decided, and nothing wider.
//
// A bot renders hostile web pages, so it is held to a narrower contract than other hosted
// agents. It never receives the general control-plane token (CONTROL_PLANE_TOKEN is dropped even
// though every other hosted agent gets one), and it is refused unless its model calls go through
// the metered model gateway, so a provider's own key is never inside the sandbox.
func applyBotLaunch(agent *models.Agent, env map[string]string, launch *contracts.BotLaunch, info *models.ProcessInfo) error {
	delete(env, "CONTROL_PLANE_TOKEN")
	delete(env, "AGENTOVEN_API_KEY")
	delete(env, "AGENTOVEN_PRO_TOKEN")
	// The kitchen's tools run in the control plane, which holds their credentials; the sandbox is
	// told what it may call by the gate (StartRunResponse.Tools), not by the environment.
	delete(env, "AGENT_TOOLS_JSON")
	delete(env, "AGENT_DATA_SOURCES_JSON")
	delete(env, "AGENT_SKILLS")
	if env["AGENT_MODEL_GATEWAY"] != "openai" {
		return fmt.Errorf("agentic bot %q cannot start: its model calls must go through the metered model gateway "+
			"so no provider key enters the sandbox (is the model gateway enabled and does the agent have a model?)", agent.Name)
	}
	for k, v := range launch.Env {
		env[k] = v
	}
	sb := launch.Sandbox
	info.Sandbox = &sb
	return nil
}

// confineDockerBot applies the bot manager's network confinement to a container that just started.
// It does nothing for a sandbox that did not ask for it. If the confinement cannot be applied the
// container is removed and the start fails: a bot is never left running with the egress it was
// supposed to lose.
func (m *Manager) confineDockerBot(ctx context.Context, info *models.ProcessInfo) error {
	if info.Sandbox == nil || !info.Sandbox.NetworkLockdown {
		return nil
	}
	c, ok := m.bots.(contracts.ContainerConfiner)
	if !ok {
		m.stopDocker(ctx, info)
		return fmt.Errorf("the sandbox asks for network confinement but the bot manager cannot apply it")
	}
	if err := c.ConfineContainer(ctx, info.ContainerID, *info.Sandbox); err != nil {
		m.stopDocker(ctx, info)
		return fmt.Errorf("could not confine the sandbox's network, so it was removed: %w", err)
	}
	return nil
}

func (m *Manager) stopDocker(ctx context.Context, info *models.ProcessInfo) {
	if e, err := m.executor(models.ExecModeDocker); err == nil {
		_ = e.Stop(ctx, info)
	}
}
