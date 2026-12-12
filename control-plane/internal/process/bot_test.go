package process

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agentoven/agentoven/control-plane/pkg/contracts"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

type fakeBots struct {
	prepared, stopped int
	launch            *contracts.BotLaunch
	err               error
}

func (f *fakeBots) Prepare(context.Context, *models.Agent) (*contracts.BotLaunch, error) {
	f.prepared++
	return f.launch, f.err
}
func (f *fakeBots) Invoked(context.Context, *models.Agent, string, string) error { return nil }
func (f *fakeBots) Stopped(context.Context, string, string)                      { f.stopped++ }

func botAgent() *models.Agent {
	return &models.Agent{Name: "shopper", Kitchen: "k", Runtime: models.RuntimeAgenticBot, ExecutionMode: models.ExecModeLocal}
}

func TestABotIsRefusedWithoutABotManager(t *testing.T) {
	m := NewManager()
	_, err := m.Start(context.Background(), botAgent())
	if !errors.Is(err, contracts.ErrBotsNotAvailable) {
		t.Fatalf("want ErrBotsNotAvailable, got %v", err)
	}
}

func TestAnUnconfinedLocalBotIsRefusedUnlessDevelopmentOptIn(t *testing.T) {
	t.Setenv("AGENTOVEN_BOT_ALLOW_LOCAL", "")
	m := NewManager()
	fb := &fakeBots{launch: &contracts.BotLaunch{}}
	m.SetBotControl(fb)
	_, err := m.Start(context.Background(), botAgent())
	if err == nil || !strings.Contains(err.Error(), "confined sandbox") {
		t.Fatalf("want a confinement refusal, got %v", err)
	}
	if fb.prepared != 0 {
		t.Fatal("the bot manager must not be asked to prepare a bot that cannot run")
	}
}

func TestABotManagerRefusalStopsTheStartBeforeAPortIsTaken(t *testing.T) {
	t.Setenv("AGENTOVEN_BOT_ALLOW_LOCAL", "true")
	// Whether 9100 is free on the machine running the test is not what is being tested.
	real := portFree
	portFree = func(int) bool { return true }
	defer func() { portFree = real }()
	m := NewManager()
	m.SetBotControl(&fakeBots{err: errors.New("kill switch is on")})
	_, err := m.Start(context.Background(), botAgent())
	if err == nil || !strings.Contains(err.Error(), "kill switch") {
		t.Fatalf("got %v", err)
	}
	if got := m.ports.Allocate(); got != 9100 {
		t.Fatalf("a refused start must not leak a port, next port is %d", got)
	}
}

func TestApplyBotLaunchDropsGeneralCredentialsAndNeedsTheGateway(t *testing.T) {
	info := &models.ProcessInfo{}
	env := map[string]string{
		"CONTROL_PLANE_TOKEN": "baker", "AGENTOVEN_API_KEY": "k", "AGENT_API_KEY": "provider-key",
	}
	launch := &contracts.BotLaunch{Env: map[string]string{"AGENT_BOT_TOKEN": "ao_bot_x"}, Sandbox: models.SandboxProfile{Confined: true}}

	if err := applyBotLaunch(botAgent(), env, launch, info); err == nil {
		t.Fatal("a bot whose model calls bypass the gateway must be refused")
	}

	env["AGENT_MODEL_GATEWAY"] = "openai"
	if err := applyBotLaunch(botAgent(), env, launch, info); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"CONTROL_PLANE_TOKEN", "AGENTOVEN_API_KEY"} {
		if _, ok := env[k]; ok {
			t.Errorf("%s must not reach a bot", k)
		}
	}
	if env["AGENT_BOT_TOKEN"] != "ao_bot_x" || info.Sandbox == nil || !info.Sandbox.Confined {
		t.Fatalf("launch not applied: env=%v sandbox=%v", env, info.Sandbox)
	}
}
