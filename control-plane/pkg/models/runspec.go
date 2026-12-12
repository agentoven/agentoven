package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// RunSpec is what a run is (ADR-0064 part 3): resolved once when the run starts, pinned to it, never worked
// out again. A run resumed weeks later runs the same code with the same model, prompt and tools; revocations,
// tighter guardrails and secret values are applied as they are when used, and are not part of the spec.
//
// It holds names, versions and digests, never a prompt's text, a tool's endpoint or a credential, so it can be
// shown to anyone who may see the run.
type RunSpec struct {
	// Digest identifies the spec: two runs with the same digest run the same thing.
	Digest  string `json:"digest"`
	Agent   string `json:"agent"`
	Kitchen string `json:"kitchen"`
	// AgentVersion is the configuration version the run started on, and ConfigFingerprint the hash of that
	// configuration (BakedFingerprint).
	AgentVersion      string `json:"agent_version,omitempty"`
	ConfigFingerprint string `json:"config_fingerprint,omitempty"`
	Runtime           string `json:"runtime"`
	// Engine is "loop" for an agent the control plane's loop runs and "worker" for one with code of its own.
	Engine         string        `json:"engine"`
	Provider       string        `json:"provider,omitempty"`
	Model          string        `json:"model,omitempty"`
	BackupProvider string        `json:"backup_provider,omitempty"`
	BackupModel    string        `json:"backup_model,omitempty"`
	Prompt         *RunSpecItem  `json:"prompt,omitempty"`
	Tools          []RunSpecItem `json:"tools"`
	Skills         []string      `json:"skills,omitempty"`
	Guardrails     []string      `json:"guardrails,omitempty"`
	Environment    string        `json:"environment,omitempty"`
	// CodeVersion is the digest of the agent's code version (ADR-0064 part 4); empty for an agent without code
	// of its own.
	CodeVersion string `json:"code_version,omitempty"`
	// Variables are the names of the non-secret variables the run was given; values are not recorded here.
	Variables []string  `json:"variables,omitempty"`
	PinnedAt  time.Time `json:"pinned_at"`
}

// RunSpecItem is one named, versioned piece of a run with the digest of its content.
type RunSpecItem struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest"`
}

// BuildRunSpec pins what a run of agent with resolved ingredients is. environment and codeVersion may be
// empty; variables are the names of the plain variables passed to the run.
func BuildRunSpec(agent *Agent, resolved *ResolvedIngredients, environment, codeVersion string, variables []string, at time.Time) *RunSpec {
	if agent == nil {
		return nil
	}
	s := &RunSpec{
		Agent: agent.Name, Kitchen: agent.Kitchen, AgentVersion: agent.Version,
		ConfigFingerprint: BakedFingerprint(agent), Runtime: string(agent.Runtime),
		Provider: agent.ModelProvider, Model: agent.ModelName, Environment: environment,
		BackupProvider: agent.BackupProvider, BackupModel: agent.BackupModel,
		CodeVersion: codeVersion, Tools: []RunSpecItem{}, PinnedAt: at.UTC(),
	}
	if s.Runtime == "" {
		s.Runtime = string(RuntimeAgentOven)
	}
	s.Engine = "loop"
	if agent.RunsOwnCode() {
		s.Engine = "worker"
	}
	if resolved != nil {
		if m := resolved.Model; m != nil {
			if m.Provider != "" {
				s.Provider = m.Provider
			}
			if m.Model != "" {
				s.Model = m.Model
			}
		}
		if p := resolved.Prompt; p != nil {
			text := p.Rendered
			if text == "" {
				text = p.Template
			}
			s.Prompt = &RunSpecItem{Name: p.Name, Version: itoa(p.Version), Digest: digestOf(text)}
		}
		for _, t := range resolved.Tools {
			s.Tools = append(s.Tools, toolItem(t))
		}
		for _, sk := range resolved.Skills {
			s.Skills = append(s.Skills, sk.Name)
			for _, t := range sk.Tools {
				s.Tools = append(s.Tools, toolItem(t))
			}
		}
	}
	if s.Prompt == nil && strings.TrimSpace(agent.Description) != "" {
		// With no prompt ingredient the description is the system prompt.
		s.Prompt = &RunSpecItem{Name: "description", Digest: digestOf(agent.Description)}
	}
	for _, g := range agent.Guardrails {
		if g.Enabled {
			s.Guardrails = append(s.Guardrails, g.ID)
		}
	}
	sort.Slice(s.Tools, func(i, j int) bool { return s.Tools[i].Name < s.Tools[j].Name })
	sort.Strings(s.Guardrails)
	sort.Strings(s.Skills)
	if len(variables) > 0 {
		s.Variables = append([]string(nil), variables...)
		sort.Strings(s.Variables)
	}
	s.Digest = s.computeDigest()
	return s
}

func toolItem(t ResolvedTool) RunSpecItem {
	d := t.SchemaHash
	if d == "" {
		raw, _ := json.Marshal(t.Schema)
		d = digestOf(string(raw))
	}
	return RunSpecItem{Name: t.Name, Version: t.Version, Digest: d}
}

// computeDigest hashes everything but the digest itself and the time it was pinned, so the same agent
// configuration, code and environment give the same digest whenever a run starts.
func (s *RunSpec) computeDigest() string {
	c := *s
	c.Digest, c.PinnedAt = "", time.Time{}
	raw, _ := json.Marshal(c)
	return digestOf(string(raw))
}

func digestOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func itoa(n int) string {
	if n == 0 {
		return ""
	}
	b, _ := json.Marshal(n)
	return string(b)
}
