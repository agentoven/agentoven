//! Agent — the primary resource in AgentOven.
//!
//! An Agent is a versioned, deployable AI unit registered in the control plane.
//! When baked (deployed), it automatically gets an A2A Agent Card for discovery.

use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use uuid::Uuid;

use crate::ingredient::Ingredient;

/// Agent execution mode.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
#[serde(rename_all = "lowercase")]
pub enum AgentMode {
    /// AgentOven runs the agentic loop (built-in executor).
    #[default]
    Managed,
    /// Agent is external, proxied via A2A endpoint.
    External,
    /// Unknown or unset mode (deserialized from empty string or unrecognized value).
    #[serde(other)]
    Unknown,
}

impl std::fmt::Display for AgentMode {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            AgentMode::Managed => write!(f, "managed"),
            AgentMode::External => write!(f, "external"),
            AgentMode::Unknown => write!(f, "unknown"),
        }
    }
}

/// A guardrail applied to an agent's input or output.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Guardrail {
    /// Guardrail kind (e.g., "content-filter", "pii-detector", "token-budget").
    pub kind: String,
    /// When to apply: "pre" (before LLM) or "post" (after LLM).
    #[serde(default = "default_guardrail_stage")]
    pub stage: String,
    /// Kind-specific configuration.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub config: Option<serde_json::Value>,
}

fn default_guardrail_stage() -> String {
    "pre".into()
}

/// An Agent registered in AgentOven — a versioned, deployable AI unit.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Agent {
    /// Unique identifier.
    pub id: String,

    /// Human-readable name (must be unique within a kitchen/workspace).
    pub name: String,

    /// Semantic version (e.g., "1.0.0").
    pub version: String,

    /// Description of what this agent does.
    pub description: String,

    /// The framework used to build this agent.
    pub framework: AgentFramework,

    /// Agent mode: managed (AgentOven executor) or external (A2A proxy).
    #[serde(default)]
    pub mode: AgentMode,

    /// Primary model provider name.
    #[serde(default)]
    pub model_provider: String,

    /// Primary model name.
    #[serde(default)]
    pub model_name: String,

    /// Backup model provider for failover.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub backup_provider: Option<String>,

    /// Backup model name for failover.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub backup_model: Option<String>,

    /// Provider that serves the model summarizing the agent's history (compaction). Empty or absent: the
    /// summary model is looked up among every provider's models.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub summary_provider: Option<String>,

    /// The model that summarizes the agent's history (compaction); absent: the primary model.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub summary_model: Option<String>,

    /// System prompt / instructions.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub system_prompt: Option<String>,

    /// Maximum turns for managed agentic loop.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_turns: Option<u32>,

    /// Agent skills/capabilities.
    #[serde(default)]
    pub skills: Vec<String>,

    /// Guardrails applied to this agent.
    #[serde(default)]
    pub guardrails: Vec<Guardrail>,

    /// A2A endpoint for external agents.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub a2a_endpoint: Option<String>,

    /// Ingredients: models, tools, prompts, and data sources.
    #[serde(default)]
    pub ingredients: Vec<Ingredient>,

    /// Tags for categorization and search.
    #[serde(default)]
    pub tags: Vec<String>,

    /// Current deployment status.
    pub status: AgentStatus,

    /// The kitchen (workspace) this agent belongs to.
    /// Accepts both "kitchen" and "kitchen_id" from JSON.
    #[serde(default, alias = "kitchen", skip_serializing_if = "Option::is_none")]
    pub kitchen_id: Option<String>,

    /// Resolved configuration (populated by the control plane after baking).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub resolved_config: Option<serde_json::Value>,

    /// Who created this agent.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub created_by: Option<String>,

    /// When this version was created.
    pub created_at: DateTime<Utc>,

    /// When this version was last updated.
    pub updated_at: DateTime<Utc>,

    /// Optional metadata.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub metadata: Option<serde_json::Value>,
}

impl Agent {
    /// Start building a new agent.
    pub fn builder(name: impl Into<String>) -> AgentBuilder {
        AgentBuilder::new(name)
    }

    /// The system prompt written into the agent: `system_prompt` when it is set (an agent built here),
    /// else the inline text of its prompt ingredient, which is where the control plane keeps it (an agent
    /// read back). `None` for a prompt that names a stored prompt instead of carrying its text.
    pub fn system_prompt_text(&self) -> Option<&str> {
        if let Some(sp) = self.system_prompt.as_deref().filter(|s| !s.is_empty()) {
            return Some(sp);
        }
        let cfg = self
            .ingredients
            .iter()
            .find(|i| i.kind == crate::ingredient::IngredientKind::Prompt)?
            .config
            .as_ref()?;
        ["text", "template"]
            .iter()
            .find_map(|k| cfg[*k].as_str().filter(|s| !s.is_empty()))
    }

    /// Get the fully qualified name: "name@version".
    pub fn qualified_name(&self) -> String {
        format!("{}@{}", self.name, self.version)
    }
}

/// Builder for creating agents with a fluent API.
#[derive(Debug)]
pub struct AgentBuilder {
    name: String,
    version: String,
    description: String,
    framework: AgentFramework,
    mode: AgentMode,
    model_provider: String,
    model_name: String,
    backup_provider: Option<String>,
    backup_model: Option<String>,
    summary_provider: Option<String>,
    summary_model: Option<String>,
    system_prompt: Option<String>,
    max_turns: Option<u32>,
    skills: Vec<String>,
    guardrails: Vec<Guardrail>,
    a2a_endpoint: Option<String>,
    ingredients: Vec<Ingredient>,
    tags: Vec<String>,
    kitchen_id: Option<String>,
    metadata: Option<serde_json::Value>,
}

impl AgentBuilder {
    pub fn new(name: impl Into<String>) -> Self {
        Self {
            name: name.into(),
            version: "0.1.0".into(),
            description: String::new(),
            framework: AgentFramework::Custom,
            mode: AgentMode::default(),
            model_provider: String::new(),
            model_name: String::new(),
            backup_provider: None,
            backup_model: None,
            summary_provider: None,
            summary_model: None,
            system_prompt: None,
            max_turns: None,
            skills: Vec::new(),
            guardrails: Vec::new(),
            a2a_endpoint: None,
            ingredients: Vec::new(),
            tags: Vec::new(),
            kitchen_id: None,
            metadata: None,
        }
    }

    pub fn version(mut self, version: impl Into<String>) -> Self {
        self.version = version.into();
        self
    }

    pub fn description(mut self, desc: impl Into<String>) -> Self {
        self.description = desc.into();
        self
    }

    pub fn framework(mut self, framework: AgentFramework) -> Self {
        self.framework = framework;
        self
    }

    pub fn ingredient(mut self, ingredient: Ingredient) -> Self {
        self.ingredients.push(ingredient);
        self
    }

    pub fn tag(mut self, tag: impl Into<String>) -> Self {
        self.tags.push(tag.into());
        self
    }

    pub fn kitchen(mut self, kitchen_id: impl Into<String>) -> Self {
        self.kitchen_id = Some(kitchen_id.into());
        self
    }

    pub fn mode(mut self, mode: AgentMode) -> Self {
        self.mode = mode;
        self
    }

    pub fn model_provider(mut self, provider: impl Into<String>) -> Self {
        self.model_provider = provider.into();
        self
    }

    pub fn model_name(mut self, name: impl Into<String>) -> Self {
        self.model_name = name.into();
        self
    }

    pub fn backup_provider(mut self, provider: impl Into<String>) -> Self {
        self.backup_provider = Some(provider.into());
        self
    }

    pub fn backup_model(mut self, model: impl Into<String>) -> Self {
        self.backup_model = Some(model.into());
        self
    }

    /// The model that summarizes the agent's history when it outgrows its context (compaction), and the
    /// provider that serves it. Both are checked against the kitchen's providers when the agent is saved.
    pub fn summary_model(mut self, provider: impl Into<String>, model: impl Into<String>) -> Self {
        self.summary_provider = Some(provider.into());
        self.summary_model = Some(model.into());
        self
    }

    /// Only the provider that serves the summary model (see [`Self::summary_model`]).
    pub fn summary_provider(mut self, provider: impl Into<String>) -> Self {
        self.summary_provider = Some(provider.into());
        self
    }

    /// Only the summary model, without naming its provider: it is then looked up among every provider's models.
    pub fn summary_model_name(mut self, model: impl Into<String>) -> Self {
        self.summary_model = Some(model.into());
        self
    }

    pub fn system_prompt(mut self, prompt: impl Into<String>) -> Self {
        self.system_prompt = Some(prompt.into());
        self
    }

    pub fn max_turns(mut self, turns: u32) -> Self {
        self.max_turns = Some(turns);
        self
    }

    pub fn skill(mut self, s: impl Into<String>) -> Self {
        self.skills.push(s.into());
        self
    }

    pub fn guardrail(mut self, g: Guardrail) -> Self {
        self.guardrails.push(g);
        self
    }

    pub fn a2a_endpoint(mut self, endpoint: impl Into<String>) -> Self {
        self.a2a_endpoint = Some(endpoint.into());
        self
    }

    pub fn metadata(mut self, metadata: serde_json::Value) -> Self {
        self.metadata = Some(metadata);
        self
    }

    pub fn build(self) -> Agent {
        let now = Utc::now();
        Agent {
            id: Uuid::new_v4().to_string(),
            name: self.name,
            version: self.version,
            description: self.description,
            framework: self.framework,
            mode: self.mode,
            model_provider: self.model_provider,
            model_name: self.model_name,
            backup_provider: self.backup_provider,
            backup_model: self.backup_model,
            summary_provider: self.summary_provider,
            summary_model: self.summary_model,
            system_prompt: self.system_prompt,
            max_turns: self.max_turns,
            skills: self.skills,
            guardrails: self.guardrails,
            a2a_endpoint: self.a2a_endpoint,
            ingredients: self.ingredients,
            tags: self.tags,
            status: AgentStatus::Draft,
            kitchen_id: self.kitchen_id,
            resolved_config: None,
            created_by: None,
            created_at: now,
            updated_at: now,
            metadata: self.metadata,
        }
    }
}

/// The framework used to build an agent.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
#[serde(rename_all = "lowercase")]
pub enum AgentFramework {
    /// LangGraph / LangChain agents.
    #[serde(alias = "lang-graph", alias = "langgraph")]
    Langchain,
    /// Deep Agents (a LangGraph-based agent harness).
    #[serde(alias = "deep-agents", alias = "deep_agents")]
    Deepagents,
    /// CrewAI agents.
    #[serde(alias = "crew-ai")]
    Crewai,
    /// OpenAI SDK agents.
    #[serde(alias = "openai-sdk", alias = "open-ai-sdk")]
    Openai,
    /// AutoGen agents.
    #[serde(alias = "auto-gen")]
    Autogen,
    /// Managed by AgentOven runtime.
    Managed,
    /// Custom / unknown framework.
    #[default]
    #[serde(other)]
    Custom,
}

/// Deployment status of an agent.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(rename_all = "lowercase")]
pub enum AgentStatus {
    /// Agent is in draft — not yet deployed.
    Draft,
    /// Agent is being baked (deploying).
    Baking,
    /// Agent is deployed and serving.
    Ready,
    /// Agent is paused/disabled.
    Cooled,
    /// Agent deployment failed.
    Burnt,
    /// Agent has been retired.
    Retired,
}

impl std::fmt::Display for AgentStatus {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            AgentStatus::Draft => write!(f, "🟡 draft"),
            AgentStatus::Baking => write!(f, "🔥 baking"),
            AgentStatus::Ready => write!(f, "🟢 ready"),
            AgentStatus::Cooled => write!(f, "⏸️  cooled"),
            AgentStatus::Burnt => write!(f, "🔴 burnt"),
            AgentStatus::Retired => write!(f, "⚫ retired"),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::ingredient::Ingredient;

    #[test]
    fn test_agent_builder() {
        let agent = Agent::builder("summarizer")
            .version("1.0.0")
            .description("Summarizes documents")
            .framework(AgentFramework::Langchain)
            .ingredient(Ingredient::model("gpt-4o").provider("azure-openai").build())
            .tag("nlp")
            .tag("summarization")
            .build();

        assert_eq!(agent.name, "summarizer");
        assert_eq!(agent.version, "1.0.0");
        assert_eq!(agent.qualified_name(), "summarizer@1.0.0");
        assert_eq!(agent.status, AgentStatus::Draft);
        assert_eq!(agent.ingredients.len(), 1);
        assert_eq!(agent.tags, vec!["nlp", "summarization"]);
    }

    #[test]
    fn the_summary_model_is_a_provider_and_a_model() {
        let agent = Agent::builder("a")
            .summary_model("anthropic", "claude-haiku-4-5")
            .build();
        assert_eq!(agent.summary_provider.as_deref(), Some("anthropic"));
        assert_eq!(agent.summary_model.as_deref(), Some("claude-haiku-4-5"));
        let json = serde_json::to_value(&agent).unwrap();
        assert_eq!(json["summary_provider"], "anthropic");
        // Unset, neither is sent: an update must not clear what it does not mention.
        let plain = serde_json::to_value(Agent::builder("b").build()).unwrap();
        assert!(plain.get("summary_provider").is_none() && plain.get("summary_model").is_none());
    }

    #[test]
    fn deep_agents_is_its_own_framework() {
        for name in ["deepagents", "deep-agents", "deep_agents"] {
            let f: AgentFramework = serde_json::from_str(&format!("\"{name}\"")).unwrap();
            assert_eq!(f, AgentFramework::Deepagents, "{name}");
        }
        assert_eq!(
            serde_json::to_string(&AgentFramework::Deepagents).unwrap(),
            "\"deepagents\""
        );
        // It must not be mistaken for the framework it is built on.
        let lg: AgentFramework = serde_json::from_str("\"langgraph\"").unwrap();
        assert_ne!(lg, AgentFramework::Deepagents);
    }
}
