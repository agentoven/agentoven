use napi::bindgen_prelude::*;
use napi_derive::napi;

/// AgentOven TypeScript SDK — native Rust bindings via napi-rs.
///
/// Provides zero-overhead native performance for Node.js/Bun.

// ── Agent Status ─────────────────────────────────────────────

#[napi(string_enum)]
#[derive(Debug)]
pub enum AgentStatus {
    Draft,
    Baking,
    Ready,
    Cooled,
    Burnt,
    Retired,
}

// ── Agent ────────────────────────────────────────────────────

/// An agent. `registerAgent` sends every field that is set; the system prompt becomes the agent's prompt
/// ingredient (the control plane keeps it there), and a second model ingredient with the role `fallback`
/// becomes the backup model (`backupProvider` / `backupModel`), since an agent has one model ingredient.
#[napi(object)]
#[derive(Clone, Debug)]
pub struct Agent {
    pub name: String,
    pub description: String,
    pub framework: String,
    pub version: String,
    pub status: AgentStatus,
    /// The provider of the agent's model (a provider registered in the kitchen).
    pub model_provider: Option<String>,
    /// The agent's model.
    pub model_name: Option<String>,
    /// The provider of the model used when the primary one fails.
    pub backup_provider: Option<String>,
    /// The model used when the primary one fails.
    pub backup_model: Option<String>,
    /// The agent's instructions.
    pub system_prompt: Option<String>,
    /// The most model turns one run may take.
    pub max_turns: Option<u32>,
    /// Tools whose calls wait for a person's approval before they run.
    pub approval_tools: Option<Vec<String>>,
    /// Models, tools, prompts and data the agent uses.
    pub ingredients: Option<Vec<Ingredient>>,
}

#[napi]
pub fn create_agent(
    name: String,
    description: Option<String>,
    framework: Option<String>,
    version: Option<String>,
) -> Agent {
    Agent {
        name,
        description: description.unwrap_or_default(),
        framework: framework.unwrap_or_else(|| "custom".to_string()),
        version: version.unwrap_or_else(|| "0.1.0".to_string()),
        status: AgentStatus::Draft,
        model_provider: None,
        model_name: None,
        backup_provider: None,
        backup_model: None,
        system_prompt: None,
        max_turns: None,
        approval_tools: None,
        ingredients: None,
    }
}

// ── Ingredient Kind ──────────────────────────────────────────

#[napi(string_enum)]
#[derive(Debug)]
pub enum IngredientKind {
    Model,
    Tool,
    Prompt,
    Data,
}

/// An ingredient. `provider` and `role` are sent inside `config`, where the control plane reads them; a model
/// ingredient's `config.model` is its name unless `config` says otherwise.
#[napi(object)]
#[derive(Clone, Debug)]
pub struct Ingredient {
    pub name: String,
    pub kind: IngredientKind,
    pub required: bool,
    /// The provider that serves it (a model's provider, a tool's protocol such as `mcp`).
    pub provider: Option<String>,
    /// Its role in the agent (`primary`, `fallback`).
    pub role: Option<String>,
    /// Kind-specific settings (a prompt's `{ text }`, a stored prompt's `{ prompt_name, version }`).
    pub config: Option<serde_json::Value>,
}

impl Ingredient {
    fn to_core(&self) -> agentoven_core::Ingredient {
        use agentoven_core::IngredientKind as K;
        agentoven_core::Ingredient {
            id: String::new(),
            kind: match self.kind {
                IngredientKind::Model => K::Model,
                IngredientKind::Tool => K::Tool,
                IngredientKind::Prompt => K::Prompt,
                IngredientKind::Data => K::Data,
            },
            name: self.name.clone(),
            provider: self.provider.clone().filter(|s| !s.is_empty()),
            role: self.role.clone().filter(|s| !s.is_empty()),
            required: self.required,
            config: self.config.clone().filter(|c| !c.is_null()),
        }
    }
}

// ── Recipe ───────────────────────────────────────────────────

#[napi(object)]
#[derive(Clone, Debug)]
pub struct Recipe {
    pub name: String,
    pub description: String,
}

// ── Client ───────────────────────────────────────────────────

#[napi]
pub struct AgentOvenClient {
    url: String,
    api_key: Option<String>,
    kitchen: String,
}

fn api_error(e: impl std::fmt::Display) -> Error {
    Error::from_reason(format!("API error: {e}"))
}

fn some(s: &Option<String>) -> Option<&str> {
    s.as_deref().filter(|s| !s.is_empty())
}

#[napi]
impl AgentOvenClient {
    #[napi(constructor)]
    pub fn new(url: Option<String>, api_key: Option<String>, kitchen: Option<String>) -> Self {
        AgentOvenClient {
            url: url.unwrap_or_else(|| "http://localhost:8080".to_string()),
            api_key,
            kitchen: kitchen.unwrap_or_else(|| "default".to_string()),
        }
    }

    fn core(&self) -> Result<agentoven_core::AgentOvenClient> {
        let client = agentoven_core::AgentOvenClient::new(&self.url)
            .map_err(|e| Error::from_reason(format!("Client init error: {e}")))?;
        let client = match self.api_key {
            Some(ref key) => client.with_api_key(key.clone()),
            None => client,
        };
        Ok(client.with_kitchen(self.kitchen.clone()))
    }

    /// Register an agent with the control plane: create it, or update it when the kitchen has one of that
    /// name.
    #[napi]
    pub async fn register_agent(&self, agent: Agent) -> Result<String> {
        let client = self.core()?;
        // The framework as the control plane spells it; a name it does not know is `custom`.
        let framework = serde_json::from_value(serde_json::json!(agent.framework.to_lowercase()))
            .unwrap_or_default();
        let mut b = agentoven_core::Agent::builder(&agent.name)
            .version(&agent.version)
            .description(&agent.description)
            .framework(framework);
        if let Some(p) = some(&agent.model_provider) {
            b = b.model_provider(p);
        }
        if let Some(m) = some(&agent.model_name) {
            b = b.model_name(m);
        }
        if let Some(p) = some(&agent.backup_provider) {
            b = b.backup_provider(p);
        }
        if let Some(m) = some(&agent.backup_model) {
            b = b.backup_model(m);
        }
        if let Some(sp) = some(&agent.system_prompt) {
            b = b.system_prompt(sp);
        }
        if let Some(t) = agent.max_turns {
            b = b.max_turns(t);
        }
        for t in agent.approval_tools.iter().flatten() {
            b = b.approval_tool(t);
        }
        for ing in agent.ingredients.iter().flatten() {
            b = b.ingredient(ing.to_core());
        }
        let registered = client.register(&b.build()).await.map_err(api_error)?;
        Ok(format!(
            "Agent '{}' registered (id={})",
            registered.name, registered.id
        ))
    }

    /// List all agents in the current kitchen.
    #[napi]
    pub async fn list_agents(&self) -> Result<Vec<Agent>> {
        let items = self.core()?.list_agents().await.map_err(api_error)?;
        let agents = items
            .into_iter()
            .map(|a| Agent {
                framework: serde_json::to_value(&a.framework)
                    .ok()
                    .and_then(|v| v.as_str().map(String::from))
                    .unwrap_or_else(|| "custom".to_string()),
                status: match a.status {
                    agentoven_core::AgentStatus::Baking => AgentStatus::Baking,
                    agentoven_core::AgentStatus::Ready => AgentStatus::Ready,
                    agentoven_core::AgentStatus::Cooled => AgentStatus::Cooled,
                    agentoven_core::AgentStatus::Burnt => AgentStatus::Burnt,
                    agentoven_core::AgentStatus::Retired => AgentStatus::Retired,
                    _ => AgentStatus::Draft,
                },
                model_provider: Some(a.model_provider.clone()).filter(|s| !s.is_empty()),
                model_name: Some(a.model_name.clone()).filter(|s| !s.is_empty()),
                backup_provider: a.backup_provider.clone(),
                backup_model: a.backup_model.clone(),
                system_prompt: a.system_prompt_text().map(String::from),
                max_turns: a.max_turns,
                approval_tools: Some(a.approval_tools.clone()).filter(|t| !t.is_empty()),
                ingredients: None,
                name: a.name,
                description: a.description,
                version: a.version,
            })
            .collect();
        Ok(agents)
    }

    /// Deploy (bake) an agent: the control plane accepts it and bakes it in the background (status `baking`,
    /// then `ready` or `burnt`; read it back with `listAgents`). `environment` defaults to `production`.
    #[napi]
    pub async fn bake(&self, agent_name: String, environment: Option<String>) -> Result<String> {
        let client = self.core()?;
        let agent = client
            .get_agent(&agent_name, None)
            .await
            .map_err(api_error)?;
        let env = environment.unwrap_or_else(|| "production".to_string());
        let accepted = client.bake(&agent, &env).await.map_err(api_error)?;
        Ok(format!(
            "🔥 Baking agent '{}' in kitchen '{}' (status: {})",
            accepted.name, self.kitchen, accepted.status
        ))
    }

    /// Pause (cool) an agent.
    #[napi]
    pub async fn cool(&self, agent_name: String) -> Result<String> {
        let reply = self
            .core()?
            .cool_agent(&agent_name)
            .await
            .map_err(api_error)?;
        let status = reply["status"].as_str().unwrap_or("cooled");
        Ok(format!("❄️ Cooled agent '{agent_name}' (status: {status})"))
    }
}
