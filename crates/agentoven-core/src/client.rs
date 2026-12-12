//! AgentOven Client — connects to the AgentOven control plane.
//!
//! Provides a high-level API for agent registration, deployment, and management.

use std::time::Duration;

use reqwest::Client;
use url::Url;

use crate::agent::{Agent, AgentMode, BakeAccepted};
use crate::recipe::Recipe;

/// Pro surfaces: replay, governed datasets, signed decisions, bindings and owners.
pub mod connection;
pub mod edition;
pub mod pro;
use pro::seg;
/// Approvals where people work: requests, who was told, reminders and escalation (Pro ADR-0050).
pub mod approvals;
/// Budgets, rate limits and the response cache (Pro, ADR-0051).
pub mod controls;
/// Read a file's text and tables, transcribe scans, extract fields with their quotes (ADR-0039).
pub mod documents;
pub mod guardrails;
pub mod secrets;
pub mod toolpacks;
/// Inbound triggers: start a recipe or an agent from a webhook, a mailbox or a folder (Pro, ADR-0047).
pub mod triggers;
/// Check a configuration against the kitchen before sending it, and read the control plane's own verdict.
pub mod validate;

/// How long one request may take before it is abandoned when nothing else is configured. Generous, because
/// an agent invocation waits for a model; `AGENTOVEN_TIMEOUT` (seconds), the config file's `timeout_secs`
/// and [`AgentOvenClient::with_timeout`] change it. A request with no limit hangs a script for ever on a
/// server that accepted the connection and went quiet.
pub const DEFAULT_TIMEOUT: Duration = Duration::from_secs(120);

/// How long connecting may take.
const CONNECT_TIMEOUT: Duration = Duration::from_secs(10);

fn http_client(timeout: Duration) -> Client {
    Client::builder()
        .timeout(timeout)
        .connect_timeout(CONNECT_TIMEOUT)
        // A redirect would carry the Authorization header to wherever it points; a control plane that
        // redirects is misconfigured, and the caller is better told than silently followed.
        .redirect(reqwest::redirect::Policy::none())
        .build()
        .expect("the HTTP client settings are valid")
}

/// Client for interacting with the AgentOven control plane.
#[derive(Clone)]
pub struct AgentOvenClient {
    /// Control plane base URL.
    base_url: Url,

    /// HTTP client.
    http: Client,

    /// API key for authentication.
    api_key: Option<String>,

    /// Current kitchen (workspace) context.
    kitchen_id: Option<String>,

    /// Check agents and recipes against the kitchen before sending them (see [`Self::with_validation`]).
    validate: bool,
}

impl AgentOvenClient {
    /// Create a new client connected to the control plane.
    pub fn new(base_url: &str) -> anyhow::Result<Self> {
        Ok(Self {
            base_url: Url::parse(base_url)?,
            http: http_client(DEFAULT_TIMEOUT),
            api_key: None,
            kitchen_id: None,
            validate: false,
        })
    }

    /// Create from config file + environment variables.
    ///
    /// Priority: CLI flags > env vars > `~/.agentoven/config.toml` > defaults.
    pub fn from_env() -> anyhow::Result<Self> {
        let cfg = crate::config::AgentOvenConfig::load();
        Self::from_config(&cfg)
    }

    /// Create from an explicit config struct (no env-var lookup).
    pub fn from_config(cfg: &crate::config::AgentOvenConfig) -> anyhow::Result<Self> {
        let mut client = Self::new(&cfg.url)?;
        client.api_key = cfg.auth_credential().map(|s| s.to_string());
        client.kitchen_id = cfg.kitchen.clone();
        if let Some(secs) = cfg.timeout_secs.filter(|s| *s > 0) {
            client = client.with_timeout(Duration::from_secs(secs));
        }
        Ok(client)
    }

    /// Set how long one request may take (default [`DEFAULT_TIMEOUT`]).
    pub fn with_timeout(mut self, timeout: Duration) -> Self {
        self.http = http_client(timeout);
        self
    }

    /// Set API key.
    pub fn with_api_key(mut self, key: impl Into<String>) -> Self {
        self.api_key = Some(key.into());
        self
    }

    /// Set the active kitchen (workspace).
    pub fn with_kitchen(mut self, kitchen_id: impl Into<String>) -> Self {
        self.kitchen_id = Some(kitchen_id.into());
        self
    }

    // ── Agent Operations ─────────────────────────────────────

    /// Register an agent in the oven (menu): create it when the kitchen has no agent of that
    /// name, update it when it does.
    ///
    /// The control plane creates with `POST /agents` and updates with `PUT /agents/{name}`
    /// (404 for a name that does not exist). A `POST` for a name that exists fails on the
    /// database store and silently replaces the agent on the in-memory one, so this asks
    /// first (`GET /agents/{name}`) and sends the one call that fits. An update changes the
    /// fields sent and leaves the others as they are.
    ///
    /// Sends only the user-provided fields; server-managed fields
    /// (id, status, kitchen, timestamps, a2a_endpoint) are set server-side.
    pub async fn register(&self, agent: &Agent) -> anyhow::Result<Agent> {
        let item_url = self.url(&format!("/api/v1/agents/{}", seg(&agent.name)));
        let probe = self
            .authed_request(self.http.get(item_url.clone()))
            .send()
            .await?;
        // The stored agent, when there is one that is not retired. A retired agent (DELETE keeps its row)
        // is registered again with POST, which brings it back; a PUT would edit an agent that stays
        // retired and never answers.
        let existing: Option<serde_json::Value> = match probe.status() {
            s if s.is_success() => {
                let found: serde_json::Value = probe.json().await.unwrap_or_default();
                (found["status"].as_str() != Some("retired")).then_some(found)
            }
            reqwest::StatusCode::NOT_FOUND => None,
            other => anyhow::bail!("could not look up agent '{}' ({other})", agent.name),
        };
        let exists = existing.is_some();
        let url = self.url("/api/v1/agents");

        // Build a minimal registration payload — only fields the server expects.
        let mut body = serde_json::json!({
            "name": agent.name,
            "description": agent.description,
            "framework": agent.framework,
        });
        let obj = body.as_object_mut().unwrap();

        if !agent.version.is_empty() {
            obj.insert("version".into(), agent.version.clone().into());
        }
        if !agent.model_provider.is_empty() {
            obj.insert("model_provider".into(), agent.model_provider.clone().into());
        }
        if !agent.model_name.is_empty() {
            obj.insert("model_name".into(), agent.model_name.clone().into());
        }
        if let Some(ref bp) = agent.backup_provider {
            obj.insert("backup_provider".into(), bp.clone().into());
        }
        if let Some(ref bm) = agent.backup_model {
            obj.insert("backup_model".into(), bm.clone().into());
        }
        if let Some(ref sp) = agent.summary_provider {
            obj.insert("summary_provider".into(), sp.clone().into());
        }
        if let Some(ref sm) = agent.summary_model {
            obj.insert("summary_model".into(), sm.clone().into());
        }
        if let Some(mt) = agent.max_turns {
            obj.insert("max_turns".into(), mt.into());
        }
        if !agent.skills.is_empty() {
            obj.insert("skills".into(), serde_json::to_value(&agent.skills)?);
        }
        if !agent.approval_tools.is_empty() {
            obj.insert(
                "approval_tools".into(),
                serde_json::to_value(&agent.approval_tools)?,
            );
        }
        // The control plane has no `system_prompt` field (it refuses one): the system prompt is the
        // agent's prompt ingredient. A prompt ingredient the agent declares itself wins over it, as in
        // the Python SDK. An agent that declares no ingredients and already exists keeps the ones it
        // has (an update replaces the whole list), with its prompt set.
        let mut ingredients = serde_json::to_value(&agent.ingredients)?
            .as_array()
            .cloned()
            .unwrap_or_default();
        // A model ingredient that names no provider is served by the agent's, as in the Python SDK: the
        // control plane needs `config.provider` to resolve it.
        if !agent.model_provider.is_empty() {
            for ing in ingredients.iter_mut().filter(|i| i["kind"] == "model") {
                if let Some(cfg) = ing
                    .as_object_mut()
                    .map(|o| o.entry("config").or_insert_with(|| serde_json::json!({})))
                    .and_then(|c| c.as_object_mut())
                {
                    cfg.entry("provider")
                        .or_insert_with(|| agent.model_provider.clone().into());
                }
            }
        }
        // An agent has one model ingredient; a second one marked as the fallback is its backup model.
        if let Some((provider, model)) = take_fallback_model(&mut ingredients) {
            if agent.backup_provider.is_none() && agent.backup_model.is_none() {
                obj.insert("backup_provider".into(), provider.into());
                obj.insert("backup_model".into(), model.into());
            }
        }
        if let Some(sp) = agent.system_prompt.as_deref().filter(|s| !s.is_empty()) {
            if !ingredients.iter().any(is_prompt_ingredient) {
                let base = match (&existing, ingredients.is_empty()) {
                    (Some(found), true) => pending_ingredients(found),
                    _ => ingredients,
                };
                ingredients = with_system_prompt(base, sp);
            }
        }
        if !ingredients.is_empty() {
            obj.insert("ingredients".into(), ingredients.into());
        }
        if !agent.tags.is_empty() {
            obj.insert("tags".into(), serde_json::to_value(&agent.tags)?);
        }
        if !agent.guardrails.is_empty() {
            obj.insert(
                "guardrails".into(),
                serde_json::to_value(&agent.guardrails)?,
            );
        }
        if agent.mode != AgentMode::default() {
            obj.insert("mode".into(), serde_json::to_value(&agent.mode)?);
        }

        self.precheck_agent_write(&body).await?;
        let request = if exists {
            self.authed_request(self.http.put(item_url))
        } else {
            self.authed_request(self.http.post(url))
        };
        let resp = self.send_checked(request.json(&body)).await?;
        Ok(resp.json().await?)
    }

    /// Get an agent by name and optional version.
    pub async fn get_agent(&self, name: &str, version: Option<&str>) -> anyhow::Result<Agent> {
        let path = match version {
            Some(v) => format!(
                "/api/v1/agents/{name}/versions/{v}",
                name = seg(name),
                v = seg(v)
            ),
            None => format!("/api/v1/agents/{name}", name = seg(name)),
        };
        let url = self.url(&path);
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// List all agents in the current kitchen.
    pub async fn list_agents(&self) -> anyhow::Result<Vec<Agent>> {
        let url = self.url("/api/v1/agents");
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Bake (deploy) an agent to an environment.
    ///
    /// The control plane refuses an agent whose configuration names things the kitchen does not have (a
    /// provider, a model, a tool, a skill, a prompt, a subagent): the error is a
    /// [`crate::ConfigurationError`] listing every problem. With [`Self::with_validation`] the client checks
    /// the stored agent (its draft applied) first and does not send the bake.
    ///
    /// The control plane accepts the bake (`202`) and runs it in the background: the answer is a
    /// [`BakeAccepted`] (status `baking`), not the agent. Read the agent to see whether it ended `ready` or
    /// `burnt`.
    ///
    /// The agent is baked as it is now (its configuration with its draft applied) and the control plane
    /// names the version: the first bake keeps the registered one, and a bake whose configuration differs
    /// from the last one's moves it on. `agent.version` is not sent, since a version in a bake names the
    /// version the bake makes ([`Self::bake_as`]).
    pub async fn bake(&self, agent: &Agent, environment: &str) -> anyhow::Result<BakeAccepted> {
        self.bake_as(&agent.name, None, environment).await
    }

    /// Bake an agent under a version you name (`MAJOR.MINOR.PATCH`): a new one must be greater than every
    /// version the agent has; the current one is accepted only when this configuration is the one it holds
    /// (409 otherwise). `None` lets the control plane name it, as [`Self::bake`] does.
    pub async fn bake_as(
        &self,
        name: &str,
        version: Option<&str>,
        environment: &str,
    ) -> anyhow::Result<BakeAccepted> {
        self.precheck_agent_bake(name, None).await?;
        let url = self.url(&format!("/api/v1/agents/{}/bake", seg(name)));
        let mut body = serde_json::json!({ "environment": environment });
        if let Some(v) = version.filter(|v| !v.is_empty()) {
            body["version"] = v.into();
        }
        let request = self.authed_request(self.http.post(url)).json(&body);
        let resp = self.send_checked(request).await?;
        Ok(resp.json().await?)
    }

    /// Rewarm a cooled agent (transition back to ready).
    pub async fn rewarm(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/agents/{name}/rewarm", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)))
            .await?;
        Ok(resp.json().await?)
    }

    // ── Recipe Operations ────────────────────────────────────

    /// Create a recipe from steps already in the shape the control plane runs (see
    /// [`crate::recipe::steps_from_documents`]). Returns the created recipe as the server sent it.
    pub async fn create_recipe_steps(
        &self,
        name: &str,
        description: &str,
        steps: Vec<serde_json::Value>,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/recipes");
        let body = serde_json::json!({"name": name, "description": description, "steps": steps});
        self.precheck_recipe_write(&body).await?;
        let resp = self
            .authed_request(self.http.post(url))
            .json(&body)
            .send()
            .await?;
        let status = resp.status();
        let headers = resp.headers().clone();
        let text = resp.text().await?;
        if status.as_u16() == 422 {
            return Err(pro::failure(422, &text, &headers));
        }
        if !status.is_success() {
            anyhow::bail!("{status}: {text}");
        }
        Ok(serde_json::from_str(&text).unwrap_or(serde_json::Value::Null))
    }

    /// Create a new recipe (workflow) from the typed model. The typed [`Step`](crate::recipe::Step) does not
    /// carry every setting the engine reads (conditions, branches, retries, a timeout in seconds): prefer
    /// [`Self::create_recipe_steps`].
    pub async fn create_recipe(&self, recipe: &Recipe) -> anyhow::Result<Recipe> {
        let url = self.url("/api/v1/recipes");
        self.precheck_recipe_write(&serde_json::to_value(recipe)?)
            .await?;
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(recipe))
            .await?;
        Ok(resp.json().await?)
    }

    /// Bake (execute) a recipe with input.
    pub async fn bake_recipe(
        &self,
        recipe_name: &str,
        input: serde_json::Value,
    ) -> anyhow::Result<serde_json::Value> {
        self.precheck_recipe_run(recipe_name, None).await?;
        let url = self.url(&format!(
            "/api/v1/recipes/{recipe_name}/bake",
            recipe_name = seg(recipe_name)
        ));
        let body = serde_json::json!({"input": input});
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(&body))
            .await?;
        Ok(resp.json().await?)
    }

    // ── Agent Lifecycle ──────────────────────────────────────

    /// Update an existing agent. `updates` may carry `context_budget`, `reasoning_strategy`, `summary_provider`,
    /// `summary_model` (a string; `""` clears it), `approval_tools` and `subagents` (a list; `[]` clears,
    /// absent leaves it as it is) as well as the fields it always took.
    ///
    /// A configuration that names things the kitchen does not have is refused with a
    /// [`crate::ConfigurationError`]. With [`Self::with_validation`] the edit is checked here first; the edit is
    /// all the client has, so it is judged on its own (a model without its provider is a note, not a refusal).
    pub async fn update_agent(
        &self,
        name: &str,
        updates: serde_json::Value,
    ) -> anyhow::Result<Agent> {
        self.precheck_agent_write(&updates).await?;
        let url = self.url(&format!("/api/v1/agents/{name}", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.put(url)).json(&updates))
            .await?;
        Ok(resp.json().await?)
    }

    /// The `ingredients` value for an edit (`update_agent`, `recook_agent`) that sets the agent's system
    /// prompt to `text`. The control plane has no `system_prompt` field: the prompt is the agent's prompt
    /// ingredient, and an edit's ingredient list replaces the whole list. So this reads the agent and
    /// returns the ingredients it will run with next (its draft's, when the draft changes them) with the
    /// prompt ingredient replaced or added. An empty `text` removes the prompt ingredient; when that
    /// leaves no ingredients the value is `null`, which clears them (an empty list would leave them as
    /// they are).
    pub async fn system_prompt_ingredients(
        &self,
        name: &str,
        text: &str,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/agents/{name}", name = seg(name)));
        let found: serde_json::Value = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?
            .json()
            .await?;
        let ingredients = with_system_prompt(pending_ingredients(&found), text);
        Ok(if ingredients.is_empty() {
            serde_json::Value::Null
        } else {
            ingredients.into()
        })
    }

    /// Delete an agent.
    pub async fn delete_agent(&self, name: &str) -> anyhow::Result<()> {
        let url = self.url(&format!("/api/v1/agents/{name}", name = seg(name)));
        self.send_checked(self.authed_request(self.http.delete(url)))
            .await?;
        Ok(())
    }

    /// Re-cook an agent with edits. Refused like a bake ([`Self::bake`]) when the result names things the
    /// kitchen does not have; with [`Self::with_validation`] the stored agent, its draft and these edits are
    /// checked here first.
    pub async fn recook_agent(
        &self,
        name: &str,
        edits: serde_json::Value,
    ) -> anyhow::Result<serde_json::Value> {
        self.precheck_agent_bake(name, Some(&edits)).await?;
        let url = self.url(&format!("/api/v1/agents/{name}/recook", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(&edits))
            .await?;
        Ok(resp.json().await?)
    }

    /// Cool (pause) an agent.
    pub async fn cool_agent(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/agents/{name}/cool", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Retire an agent: `DELETE /api/v1/agents/{name}` (the row stays for its history; registering the
    /// same name again brings the agent back).
    pub async fn retire_agent(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/agents/{name}", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.delete(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Test an agent (one-shot, via /test endpoint).
    pub async fn test_agent(
        &self,
        name: &str,
        message: &str,
        thinking: bool,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/agents/{name}/test", name = seg(name)));
        let resp = self
            .send_checked(
                self.authed_request(self.http.post(url))
                    .json(&serde_json::json!({
                        "message": message,
                        "thinking_enabled": thinking,
                    })),
            )
            .await?;
        Ok(resp.json().await?)
    }

    /// Invoke a managed agent (full agentic loop with execution trace).
    pub async fn invoke_agent(
        &self,
        name: &str,
        message: &str,
        variables: Option<serde_json::Value>,
        thinking: bool,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/agents/{name}/invoke", name = seg(name)));
        let mut body = serde_json::json!({
            "message": message,
            "thinking_enabled": thinking,
        });
        if let Some(vars) = variables {
            body["variables"] = vars;
        }
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(&body))
            .await?;
        Ok(resp.json().await?)
    }

    /// Get the resolved configuration for a baked agent.
    pub async fn agent_config(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/agents/{name}/config", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// What the next bake of an agent would change: the baked configuration against the one its draft
    /// leaves (`GET /api/v1/agents/{name}/draft/diff`). Secrets come back masked; an agent without a
    /// draft has `has_draft: false` and no changes.
    pub async fn agent_draft_diff(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/agents/{name}/draft/diff",
            name = seg(name)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Get the A2A Agent Card for an agent.
    pub async fn agent_card(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/agents/{name}/card", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// List version history for an agent: the versions it has been baked at.
    ///
    /// A version moves only on a bake whose configuration differs from the last bake's. The first
    /// bake keeps the registered version (`0.1.0`), a bake that changes nothing keeps its version,
    /// and a changed one takes the next minor version and keeps the old one. Editing a registered
    /// agent does not bump it. [`Self::agent_version`] reads one.
    pub async fn agent_versions(&self, name: &str) -> anyhow::Result<Vec<serde_json::Value>> {
        let url = self.url(&format!("/api/v1/agents/{name}/versions", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    // ── Provider Operations ──────────────────────────────────

    /// List all model providers.
    pub async fn list_providers(&self) -> anyhow::Result<Vec<serde_json::Value>> {
        let url = self.url("/api/v1/models/providers");
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Add a new model provider.
    pub async fn add_provider(
        &self,
        provider: serde_json::Value,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/models/providers");
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(&provider))
            .await?;
        Ok(resp.json().await?)
    }

    /// Get a specific model provider.
    pub async fn get_provider(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/models/providers/{name}",
            name = seg(name)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Update a model provider.
    pub async fn update_provider(
        &self,
        name: &str,
        provider: serde_json::Value,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/models/providers/{name}",
            name = seg(name)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.put(url)).json(&provider))
            .await?;
        Ok(resp.json().await?)
    }

    /// Delete a model provider.
    pub async fn delete_provider(&self, name: &str) -> anyhow::Result<()> {
        let url = self.url(&format!(
            "/api/v1/models/providers/{name}",
            name = seg(name)
        ));
        self.send_checked(self.authed_request(self.http.delete(url)))
            .await?;
        Ok(())
    }

    /// Test a provider's connectivity and credentials.
    pub async fn test_provider(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/models/providers/{name}/test",
            name = seg(name)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Discover models available from a provider.
    pub async fn discover_provider(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/models/providers/{name}/discover",
            name = seg(name)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)))
            .await?;
        Ok(resp.json().await?)
    }

    // ── Tool Operations ──────────────────────────────────────

    /// List all MCP tools.
    pub async fn list_tools(&self) -> anyhow::Result<Vec<serde_json::Value>> {
        let url = self.url("/api/v1/tools");
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Add a new MCP tool.
    pub async fn add_tool(&self, tool: serde_json::Value) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/tools");
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(&tool))
            .await?;
        Ok(resp.json().await?)
    }

    /// Bulk-add multiple MCP tools in one request.
    pub async fn bulk_add_tools(
        &self,
        payload: serde_json::Value,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/tools/bulk");
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(&payload))
            .await?;
        Ok(resp.json().await?)
    }

    /// Get a specific tool.
    pub async fn get_tool(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/tools/{name}", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Update a tool.
    pub async fn update_tool(
        &self,
        name: &str,
        tool: serde_json::Value,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/tools/{name}", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.put(url)).json(&tool))
            .await?;
        Ok(resp.json().await?)
    }

    /// Delete a tool.
    pub async fn delete_tool(&self, name: &str) -> anyhow::Result<()> {
        let url = self.url(&format!("/api/v1/tools/{name}", name = seg(name)));
        self.send_checked(self.authed_request(self.http.delete(url)))
            .await?;
        Ok(())
    }

    // ── Prompt Operations ────────────────────────────────────

    /// List all prompt templates.
    pub async fn list_prompts(&self) -> anyhow::Result<Vec<serde_json::Value>> {
        let url = self.url("/api/v1/prompts");
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Add a new prompt template.
    pub async fn add_prompt(&self, prompt: serde_json::Value) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/prompts");
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(&prompt))
            .await?;
        Ok(resp.json().await?)
    }

    /// Get a specific prompt template.
    pub async fn get_prompt(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/prompts/{name}", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Update a prompt template.
    pub async fn update_prompt(
        &self,
        name: &str,
        prompt: serde_json::Value,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/prompts/{name}", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.put(url)).json(&prompt))
            .await?;
        Ok(resp.json().await?)
    }

    /// Delete a prompt template.
    pub async fn delete_prompt(&self, name: &str) -> anyhow::Result<()> {
        let url = self.url(&format!("/api/v1/prompts/{name}", name = seg(name)));
        self.send_checked(self.authed_request(self.http.delete(url)))
            .await?;
        Ok(())
    }

    /// Validate a prompt template.
    pub async fn validate_prompt(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/prompts/{name}/validate",
            name = seg(name)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// List version history for a prompt.
    pub async fn prompt_versions(&self, name: &str) -> anyhow::Result<Vec<serde_json::Value>> {
        let url = self.url(&format!(
            "/api/v1/prompts/{name}/versions",
            name = seg(name)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Make an earlier version of a prompt current again. The server saves that version's template and
    /// tags as a new version; nothing is deleted. Reply: `{prompt, restored_version, previous_version}`.
    pub async fn rollback_prompt(
        &self,
        name: &str,
        version: u64,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/prompts/{name}/rollback",
            name = seg(name)
        ));
        let resp = self
            .send_checked(
                self.authed_request(self.http.post(url))
                    .json(&serde_json::json!({ "version": version })),
            )
            .await?;
        Ok(resp.json().await?)
    }

    /// The line diff between two versions of a prompt (AgentOven Pro). `to` defaults to the latest
    /// version and `from` to the one before it. On a community server this is a
    /// [`crate::ProFeatureRequired`] error.
    pub async fn diff_prompt(
        &self,
        name: &str,
        from: Option<u64>,
        to: Option<u64>,
    ) -> anyhow::Result<serde_json::Value> {
        let mut url = self.url(&format!("/api/v1/prompts/{name}/diff", name = seg(name)));
        {
            let mut q = url.query_pairs_mut();
            if let Some(f) = from {
                q.append_pair("from", &f.to_string());
            }
            if let Some(t) = to {
                q.append_pair("to", &t.to_string());
            }
        }
        if url.query() == Some("") {
            url.set_query(None);
        }
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    // ── Code versions and variables (ADR-0064 parts 4 and 6) ─────

    /// Upload an agent's code (a gzip-compressed tar archive) as a new version. The reply is
    /// `{version, created, missing_variables}`; `created` is false when the code equals the latest version.
    pub async fn upload_code(
        &self,
        agent: &str,
        archive: Vec<u8>,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/agents/{}/code", seg(agent)));
        let resp = self
            .send_checked(
                self.authed_request(self.http.post(url))
                    .header(reqwest::header::CONTENT_TYPE, "application/gzip")
                    .body(archive),
            )
            .await?;
        Ok(resp.json().await?)
    }

    /// Deploy a public repository at `git_ref` (a branch, tag or commit): the control plane clones it now and
    /// stores the commit it resolved to as a new version.
    pub async fn deploy_code_from_git(
        &self,
        agent: &str,
        repo_url: &str,
        git_ref: &str,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/agents/{}/code/git", seg(agent)));
        let resp = self
            .send_checked(
                self.authed_request(self.http.post(url))
                    .json(&serde_json::json!({"repo_url": repo_url, "ref": git_ref})),
            )
            .await?;
        Ok(resp.json().await?)
    }

    /// The agent's code versions, the current one, and how many runs wait on each.
    pub async fn list_code_versions(&self, agent: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/agents/{}/code", seg(agent)));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Make version `number` the one new runs use.
    pub async fn activate_code_version(
        &self,
        agent: &str,
        number: u64,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/agents/{}/code/{number}/activate",
            seg(agent)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Delete version `number` (refused for the current version and one a run waits on).
    pub async fn delete_code_version(&self, agent: &str, number: u64) -> anyhow::Result<()> {
        let url = self.url(&format!("/api/v1/agents/{}/code/{number}", seg(agent)));
        self.send_checked(self.authed_request(self.http.delete(url)))
            .await?;
        Ok(())
    }

    /// The agent's variables.
    pub async fn get_variables(
        &self,
        agent: &str,
    ) -> anyhow::Result<std::collections::BTreeMap<String, String>> {
        let url = self.url(&format!("/api/v1/agents/{}/variables", seg(agent)));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        let v: serde_json::Value = resp.json().await?;
        Ok(serde_json::from_value(v["variables"].clone()).unwrap_or_default())
    }

    /// Replace the agent's variables. Returns the server's warnings (a credential stored as a plain variable).
    pub async fn set_variables(
        &self,
        agent: &str,
        vars: &std::collections::BTreeMap<String, String>,
    ) -> anyhow::Result<Vec<String>> {
        let url = self.url(&format!("/api/v1/agents/{}/variables", seg(agent)));
        let resp = self
            .send_checked(self.authed_request(self.http.put(url)).json(vars))
            .await?;
        let v: serde_json::Value = resp.json().await.unwrap_or_default();
        Ok(v["warnings"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(|w| w.as_str().map(str::to_string))
            .collect())
    }

    // ── Kitchen Operations ───────────────────────────────────

    /// List all kitchens.
    pub async fn list_kitchens(&self) -> anyhow::Result<Vec<serde_json::Value>> {
        let url = self.url("/api/v1/kitchens");
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Get a specific kitchen.
    pub async fn get_kitchen(&self, id: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/kitchens/{id}", id = seg(id)));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Create a new kitchen.
    pub async fn create_kitchen(
        &self,
        kitchen: serde_json::Value,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/kitchens");
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(&kitchen))
            .await?;
        Ok(resp.json().await?)
    }

    /// Delete a kitchen.
    pub async fn delete_kitchen(&self, id: &str) -> anyhow::Result<()> {
        let url = self.url(&format!("/api/v1/kitchens/{id}", id = seg(id)));
        self.send_checked(self.authed_request(self.http.delete(url)))
            .await?;
        Ok(())
    }

    /// Get server info (edition, features, limits).
    /// The CLI calls this to discover what commands are available.
    pub async fn server_info(&self) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/info");
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Get kitchen settings.
    pub async fn get_settings(&self) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/settings");
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Update kitchen settings.
    pub async fn update_settings(
        &self,
        settings: serde_json::Value,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/settings");
        let resp = self
            .send_checked(self.authed_request(self.http.put(url)).json(&settings))
            .await?;
        Ok(resp.json().await?)
    }

    // ── Session Operations ───────────────────────────────────

    /// List sessions for an agent.
    pub async fn list_sessions(&self, agent_name: &str) -> anyhow::Result<Vec<serde_json::Value>> {
        let url = self.url(&format!(
            "/api/v1/agents/{agent_name}/sessions",
            agent_name = seg(agent_name)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Create a new session for an agent.
    pub async fn create_session(&self, agent_name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/agents/{agent_name}/sessions",
            agent_name = seg(agent_name)
        ));
        let resp = self
            .send_checked(
                self.authed_request(self.http.post(url))
                    .json(&serde_json::json!({})),
            )
            .await?;
        Ok(resp.json().await?)
    }

    /// Get a specific session.
    pub async fn get_session(
        &self,
        agent_name: &str,
        session_id: &str,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/agents/{agent_name}/sessions/{session_id}",
            agent_name = seg(agent_name),
            session_id = seg(session_id)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Delete a session.
    pub async fn delete_session(&self, agent_name: &str, session_id: &str) -> anyhow::Result<()> {
        let url = self.url(&format!(
            "/api/v1/agents/{agent_name}/sessions/{session_id}",
            agent_name = seg(agent_name),
            session_id = seg(session_id)
        ));
        self.send_checked(self.authed_request(self.http.delete(url)))
            .await?;
        Ok(())
    }

    /// Send a message within a session.
    pub async fn send_session_message(
        &self,
        agent_name: &str,
        session_id: &str,
        message: &str,
        thinking: bool,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/agents/{agent_name}/sessions/{session_id}/messages",
            agent_name = seg(agent_name),
            session_id = seg(session_id)
        ));
        let resp = self
            .send_checked(
                self.authed_request(self.http.post(url))
                    .json(&serde_json::json!({
                        "message": message,
                        "thinking_enabled": thinking,
                    })),
            )
            .await?;
        Ok(resp.json().await?)
    }

    // ── RAG Operations ───────────────────────────────────────

    /// Query the RAG pipeline.
    pub async fn rag_query(&self, query: serde_json::Value) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/rag/query");
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(&query))
            .await?;
        Ok(resp.json().await?)
    }

    /// Ingest documents into the RAG pipeline.
    pub async fn rag_ingest(
        &self,
        request: serde_json::Value,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/rag/ingest");
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(&request))
            .await?;
        Ok(resp.json().await?)
    }

    // ── Trace Operations ─────────────────────────────────────

    /// List recent traces.
    pub async fn list_traces(
        &self,
        agent: Option<&str>,
        limit: u32,
    ) -> anyhow::Result<Vec<serde_json::Value>> {
        let mut url = self.url("/api/v1/traces");
        {
            let mut query = url.query_pairs_mut();
            query.append_pair("limit", &limit.to_string());
            if let Some(a) = agent {
                query.append_pair("agent", a);
            }
        }
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// List traces with any of the list endpoint's filters (`environment`, `agent_version`, `status`,
    /// `view` ...), newest first. Pairs with an empty value are left out.
    pub async fn list_traces_filtered(
        &self,
        filters: &[(&str, &str)],
    ) -> anyhow::Result<Vec<serde_json::Value>> {
        let mut url = self.url("/api/v1/traces");
        {
            let mut query = url.query_pairs_mut();
            for (k, v) in filters {
                if !v.is_empty() {
                    query.append_pair(k, v);
                }
            }
        }
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// A trace laid out on a clock, computed by the server (spans with depth, offset and duration, the
    /// critical path, retries, roll-ups by model, governance events). `cursor` is the previous page's.
    pub async fn trace_timeline(
        &self,
        trace_id: &str,
        limit: Option<u32>,
        cursor: Option<&str>,
    ) -> anyhow::Result<serde_json::Value> {
        let mut url = self.url(&format!(
            "/api/v1/traces/{trace_id}/timeline",
            trace_id = seg(trace_id)
        ));
        {
            let mut query = url.query_pairs_mut();
            if let Some(l) = limit {
                query.append_pair("limit", &l.to_string());
            }
            if let Some(c) = cursor {
                query.append_pair("cursor", c);
            }
        }
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// The audit events recorded for a trace and the traces under it, in order, with a coverage note.
    pub async fn trace_audit(&self, trace_id: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/traces/{trace_id}/audit",
            trace_id = seg(trace_id)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Saved views of the trace list: your own and the kitchen's shared ones.
    pub async fn list_trace_views(&self) -> anyhow::Result<Vec<serde_json::Value>> {
        let url = self.url("/api/v1/trace-views");
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Save the given filters of the trace list under a name.
    pub async fn save_trace_view(
        &self,
        name: &str,
        filter: serde_json::Value,
        shared: bool,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/trace-views");
        let resp = self
            .send_checked(
                self.authed_request(self.http.post(url))
                    .json(&serde_json::json!({ "name": name, "filter": filter, "shared": shared })),
            )
            .await?;
        Ok(resp.json().await?)
    }

    /// Delete a saved view.
    pub async fn delete_trace_view(&self, view_id: &str) -> anyhow::Result<()> {
        let url = self.url(&format!(
            "/api/v1/trace-views/{view_id}",
            view_id = seg(view_id)
        ));
        self.send_checked(self.authed_request(self.http.delete(url)))
            .await?;
        Ok(())
    }

    /// Get a specific trace.
    pub async fn get_trace(&self, trace_id: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/traces/{trace_id}",
            trace_id = seg(trace_id)
        ));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    // ── Model Catalog Operations ─────────────────────────────

    /// List model catalog.
    pub async fn model_catalog(&self) -> anyhow::Result<Vec<serde_json::Value>> {
        let url = self.url("/api/v1/models/catalog");
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Refresh model catalog from providers.
    pub async fn catalog_refresh(&self) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/models/catalog/refresh");
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Get cost summary.
    pub async fn model_cost(&self) -> anyhow::Result<serde_json::Value> {
        let url = self.url("/api/v1/models/cost");
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    // ── Recipe Extended Operations ───────────────────────────

    /// Get a specific recipe.
    pub async fn get_recipe(&self, name: &str) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!("/api/v1/recipes/{name}", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// List all recipes.
    pub async fn list_recipes(&self) -> anyhow::Result<Vec<serde_json::Value>> {
        let url = self.url("/api/v1/recipes");
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Delete a recipe.
    pub async fn delete_recipe(&self, name: &str) -> anyhow::Result<()> {
        let url = self.url(&format!("/api/v1/recipes/{name}", name = seg(name)));
        self.send_checked(self.authed_request(self.http.delete(url)))
            .await?;
        Ok(())
    }

    /// List runs for a recipe.
    pub async fn recipe_runs(&self, name: &str) -> anyhow::Result<Vec<serde_json::Value>> {
        let url = self.url(&format!("/api/v1/recipes/{name}/runs", name = seg(name)));
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Approve a human gate in a recipe run.
    pub async fn approve_gate(
        &self,
        recipe: &str,
        run_id: &str,
        step_name: &str,
        approved: bool,
        comment: Option<&str>,
    ) -> anyhow::Result<serde_json::Value> {
        self.approve_gate_signed(recipe, run_id, step_name, approved, comment, None)
            .await
    }

    /// Approve or reject a human gate with a signing token from [`Self::sign_decision`]. On Pro every
    /// decision is signed; without a token the decision is sent unsigned, as the community edition expects.
    pub async fn approve_gate_signed(
        &self,
        recipe: &str,
        run_id: &str,
        step_name: &str,
        approved: bool,
        comment: Option<&str>,
        signing_token: Option<&str>,
    ) -> anyhow::Result<serde_json::Value> {
        let url = self.url(&format!(
            "/api/v1/recipes/{recipe}/runs/{run_id}/gates/{step_name}/approve",
            recipe = seg(recipe),
            run_id = seg(run_id),
            step_name = seg(step_name)
        ));
        let mut body = serde_json::json!({ "approved": approved });
        if let Some(c) = comment {
            body["comment"] = serde_json::json!(c);
        }
        let mut req = self.authed_request(self.http.post(url)).json(&body);
        if let Some(t) = signing_token {
            req = req.header("X-Signing-Token", t);
        }
        let resp = req.send().await?;
        if !resp.status().is_success() {
            let status = resp.status();
            let text = resp.text().await.unwrap_or_default();
            anyhow::bail!("{status}: {}", signing_message(&text));
        }
        Ok(resp.json().await?)
    }

    /// Prove who you are again and get the single-use signing token for one decision (Pro, ADR-0041).
    /// `gate` names the kind of decision (`recipe_gate`, `skill_approval`, ...), `record_id` what is decided,
    /// `meaning` is `approved` or `rejected`, `password` is the password of the local account signed in with.
    /// Same as [`Self::sign`] for a decision with no payload.
    pub async fn sign_decision(
        &self,
        gate: &str,
        record_id: &str,
        meaning: &str,
        password: &str,
    ) -> anyhow::Result<String> {
        self.sign(gate, record_id, meaning, None, password).await
    }

    // ── Audit Operations ─────────────────────────────────────

    /// List audit events.
    pub async fn list_audit(&self, limit: u32) -> anyhow::Result<Vec<serde_json::Value>> {
        let mut url = self.url("/api/v1/audit");
        url.query_pairs_mut()
            .append_pair("limit", &limit.to_string());
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    // ── Generic HTTP helpers (for Pro-gated commands) ──────

    /// Generic GET that returns deserialized JSON.
    pub async fn raw_get<T: serde::de::DeserializeOwned>(&self, path: &str) -> anyhow::Result<T> {
        let url = self.url(path);
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.json().await?)
    }

    /// Generic POST that sends JSON and returns deserialized JSON.
    pub async fn raw_post<T: serde::de::DeserializeOwned>(
        &self,
        path: &str,
        body: &serde_json::Value,
    ) -> anyhow::Result<T> {
        let url = self.url(path);
        let resp = self
            .send_checked(self.authed_request(self.http.post(url)).json(body))
            .await?;
        Ok(resp.json().await?)
    }

    /// Generic PUT that sends JSON and returns deserialized JSON.
    pub async fn raw_put<T: serde::de::DeserializeOwned>(
        &self,
        path: &str,
        body: &serde_json::Value,
    ) -> anyhow::Result<T> {
        let url = self.url(path);
        let resp = self
            .send_checked(self.authed_request(self.http.put(url)).json(body))
            .await?;
        Ok(resp.json().await?)
    }

    /// Generic GET returning the response body verbatim.
    ///
    /// Used for endpoints that serve a stored file rather than JSON, so the
    /// bytes a caller writes to disk are the bytes the server holds.
    pub async fn raw_get_text(&self, path: &str) -> anyhow::Result<String> {
        let url = self.url(path);
        let resp = self
            .send_checked(self.authed_request(self.http.get(url)))
            .await?;
        Ok(resp.text().await?)
    }

    /// Generic DELETE.
    pub async fn raw_delete(&self, path: &str) -> anyhow::Result<()> {
        let url = self.url(path);
        self.send_checked(self.authed_request(self.http.delete(url)))
            .await?;
        Ok(())
    }

    // ── Internal ─────────────────────────────────────────────

    /// Send a request that changes a configuration. A 422 that lists problems comes back as a
    /// [`crate::ConfigurationError`]; any other failure status is an [`crate::ApiError`] carrying the
    /// server's message (a guardrail without the settings its kind needs is a 400 that says which).
    async fn send_checked(
        &self,
        request: reqwest::RequestBuilder,
    ) -> anyhow::Result<reqwest::Response> {
        let (request, method) = match request.build() {
            Ok(built) => {
                let method = built.method().to_string();
                (
                    reqwest::RequestBuilder::from_parts(self.http.clone(), built),
                    method,
                )
            }
            Err(e) => return Err(e.into()),
        };
        let resp = request.send().await?;
        let status = resp.status();
        if status.is_client_error() || status.is_server_error() {
            let path = resp.url().path().to_string();
            let headers = resp.headers().clone();
            let text = resp.text().await.unwrap_or_default();
            return Err(self
                .refusal(&method, &path, status.as_u16(), &text, &headers)
                .await);
        }
        Ok(resp)
    }

    /// The error for a failed reply. A route the server does not have, on a community server, is a
    /// [`edition::ProFeatureRequired`]; anything else is [`pro::failure`]'s typed error. Every request
    /// path in the client ends here, so a Pro command on a community server always says so.
    pub(crate) async fn refusal(
        &self,
        method: &str,
        path: &str,
        status: u16,
        text: &str,
        headers: &reqwest::header::HeaderMap,
    ) -> anyhow::Error {
        if edition::is_router_miss(status, text) {
            if let Some(ed) = self.community_edition().await {
                return edition::ProFeatureRequired {
                    method: method.to_string(),
                    path: path.split('?').next().unwrap_or(path).to_string(),
                    edition: ed,
                }
                .into();
            }
        }
        pro::failure(status, text, headers)
    }

    /// The edition name when the server says it is the community edition, else `None` (a Pro server, or
    /// one that does not answer). Asked only after a request hit no route, never on the success path.
    /// A plain GET, not `send_checked`, so a server without `/api/v1/info` cannot make this recurse.
    async fn community_edition(&self) -> Option<String> {
        let resp = self
            .authed_request(self.http.get(self.url("/api/v1/info")))
            .send()
            .await
            .ok()?;
        if !resp.status().is_success() {
            return None;
        }
        let info: serde_json::Value = resp.json().await.ok()?;
        let ed = info["edition"].as_str().unwrap_or_default();
        (ed == "community").then(|| ed.to_string())
    }

    fn url(&self, path: &str) -> Url {
        self.base_url.join(path).expect("Invalid URL path")
    }

    fn authed_request(&self, builder: reqwest::RequestBuilder) -> reqwest::RequestBuilder {
        let mut b = builder;
        if let Some(ref key) = self.api_key {
            b = b.bearer_auth(key);
        }
        if let Some(ref kitchen) = self.kitchen_id {
            b = b.header("X-Kitchen", kitchen.as_str());
            b = b.header("X-Kitchen-Id", kitchen.as_str());
        }
        b
    }
}

impl std::fmt::Debug for AgentOvenClient {
    // Never prints the API key: a client in a log line or a panic message must not leak it.
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("AgentOvenClient")
            .field("base_url", &self.base_url.as_str())
            .field("api_key", &self.api_key.as_ref().map(|_| "[set]"))
            .field("kitchen_id", &self.kitchen_id)
            .finish()
    }
}

/// The message in a signing error body (`{"error": code, "message": text}`), or the body itself.
fn signing_message(body: &str) -> String {
    serde_json::from_str::<serde_json::Value>(body)
        .ok()
        .and_then(|v| {
            let code = v["error"].as_str().unwrap_or_default().to_string();
            let msg = v["message"].as_str().unwrap_or_default().to_string();
            match (code.is_empty(), msg.is_empty()) {
                (false, false) => Some(format!("{code}: {msg}")),
                (false, true) => Some(code),
                (true, false) => Some(msg),
                _ => None,
            }
        })
        .unwrap_or_else(|| body.to_string())
}

/// The roles that mark a model ingredient as the agent's fallback model.
const FALLBACK_ROLES: [&str; 2] = ["fallback", "backup"];

/// Take the fallback model out of `ingredients` (in their wire shape) and return it as `(provider, model)`.
///
/// The control plane allows one model ingredient per agent ("an agent has one model ingredient; this is the
/// second") and keeps the failover model in `backup_provider` / `backup_model`. The SDKs have long written a
/// fallback as a second model ingredient with the role `fallback` (`Ingredient.model("claude-sonnet",
/// provider="anthropic", role="fallback")`), so a client turns that into the backup fields. Only when there
/// is more than one model ingredient, and only one that names its provider (in `config.provider`; the model
/// is `config.model`, else its name). Anything else is left for the control plane to explain.
pub fn take_fallback_model(ingredients: &mut Vec<serde_json::Value>) -> Option<(String, String)> {
    let is_model = |i: &serde_json::Value| i["kind"].as_str() == Some("model");
    if ingredients.iter().filter(|i| is_model(i)).count() < 2 {
        return None;
    }
    let at = ingredients.iter().position(|i| {
        is_model(i)
            && i["config"]["role"]
                .as_str()
                .is_some_and(|r| FALLBACK_ROLES.contains(&r))
    })?;
    let ing = &ingredients[at];
    let provider = ing["config"]["provider"].as_str().unwrap_or_default();
    let model = ing["config"]["model"]
        .as_str()
        .filter(|m| !m.is_empty())
        .or_else(|| ing["name"].as_str())
        .unwrap_or_default();
    if provider.is_empty() || model.is_empty() {
        return None;
    }
    let out = (provider.to_string(), model.to_string());
    ingredients.remove(at);
    Some(out)
}

/// The name the clients give the inline prompt ingredient that carries an agent's system prompt.
pub const SYSTEM_PROMPT_INGREDIENT: &str = "system-prompt";

fn is_prompt_ingredient(ing: &serde_json::Value) -> bool {
    ing["kind"].as_str() == Some("prompt")
}

/// The prompt ingredient that holds `text` as an agent's system prompt, written inline (`config.text`),
/// as the dashboard and the Python SDK send it.
pub fn system_prompt_ingredient(text: &str) -> serde_json::Value {
    serde_json::json!({
        "name": SYSTEM_PROMPT_INGREDIENT,
        "kind": "prompt",
        "config": { "text": text },
        "required": true,
    })
}

/// `ingredients` with the system prompt set to `text`. An agent has at most one prompt ingredient: it is
/// replaced where it stands, or one is added at the end. An empty `text` removes it.
pub fn with_system_prompt(
    mut ingredients: Vec<serde_json::Value>,
    text: &str,
) -> Vec<serde_json::Value> {
    let at = ingredients.iter().position(is_prompt_ingredient);
    ingredients.retain(|i| !is_prompt_ingredient(i));
    if !text.is_empty() {
        let prompt = system_prompt_ingredient(text);
        match at {
            Some(i) => ingredients.insert(i, prompt),
            None => ingredients.push(prompt),
        }
    }
    ingredients
}

/// The ingredients an agent read from the control plane will run with next: its draft's when the draft
/// sets them or clears them (a baked agent's edits wait in its draft), else its own.
fn pending_ingredients(agent: &serde_json::Value) -> Vec<serde_json::Value> {
    let draft = &agent["draft"];
    if let Some(list) = draft["ingredients"].as_array().filter(|l| !l.is_empty()) {
        return list.clone();
    }
    let cleared = draft["cleared"]
        .as_array()
        .is_some_and(|c| c.iter().any(|f| f.as_str() == Some("ingredients")));
    if cleared {
        return Vec::new();
    }
    agent["ingredients"].as_array().cloned().unwrap_or_default()
}

#[cfg(test)]
mod register_tests {
    use super::*;
    use std::collections::HashMap;
    use std::sync::{Arc, Mutex};
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::TcpListener;

    type Seen = Arc<Mutex<Vec<(String, String, String)>>>; // (method, path, body)

    /// A loopback HTTP server that records each request and answers from a
    /// `"METHOD /path" -> (status, json)` table (404 for anything not listed).
    async fn fake_control_plane(
        routes: HashMap<&'static str, (u16, serde_json::Value)>,
    ) -> (String, Seen) {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}", listener.local_addr().unwrap());
        let seen: Seen = Arc::default();
        let recorded = seen.clone();
        tokio::spawn(async move {
            loop {
                let (mut sock, _) = listener.accept().await.unwrap();
                let routes = routes.clone();
                let recorded = recorded.clone();
                tokio::spawn(async move {
                    let mut buf = Vec::new();
                    let mut chunk = [0u8; 4096];
                    let (head_end, content_len) = loop {
                        let n = sock.read(&mut chunk).await.unwrap();
                        if n == 0 {
                            return;
                        }
                        buf.extend_from_slice(&chunk[..n]);
                        if let Some(pos) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
                            let head = String::from_utf8_lossy(&buf[..pos]).to_lowercase();
                            let len = head
                                .lines()
                                .find_map(|l| l.strip_prefix("content-length:"))
                                .and_then(|v| v.trim().parse::<usize>().ok())
                                .unwrap_or(0);
                            break (pos + 4, len);
                        }
                    };
                    while buf.len() < head_end + content_len {
                        let n = sock.read(&mut chunk).await.unwrap();
                        buf.extend_from_slice(&chunk[..n]);
                    }
                    let head = String::from_utf8_lossy(&buf[..head_end]).to_string();
                    let mut first = head.lines().next().unwrap().split_whitespace();
                    let (method, path) = (first.next().unwrap(), first.next().unwrap());
                    let body =
                        String::from_utf8_lossy(&buf[head_end..head_end + content_len]).to_string();
                    recorded
                        .lock()
                        .unwrap()
                        .push((method.to_string(), path.to_string(), body));
                    let (status, json) = routes
                        .get(format!("{method} {path}").as_str())
                        .cloned()
                        .unwrap_or((404, serde_json::json!({"error": "no route"})));
                    let payload = json.to_string();
                    let reply = format!(
                        "HTTP/1.1 {status} X\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{payload}",
                        payload.len()
                    );
                    let _ = sock.write_all(reply.as_bytes()).await;
                });
            }
        });
        (base, seen)
    }

    fn agent() -> Agent {
        Agent::builder("refund-bot")
            .version("1.0.0")
            .description("Pays refunds")
            .build()
    }

    fn calls(seen: &Seen) -> Vec<(String, String)> {
        seen.lock()
            .unwrap()
            .iter()
            .map(|(m, p, _)| (m.clone(), p.clone()))
            .collect()
    }

    #[tokio::test]
    async fn register_creates_with_post_when_the_agent_does_not_exist() {
        let stored = serde_json::to_value(agent()).unwrap();
        let routes = HashMap::from([("POST /api/v1/agents", (201, stored))]);
        let (base, seen) = fake_control_plane(routes).await;

        let client = AgentOvenClient::new(&base).unwrap().with_kitchen("acme");
        let out = client.register(&agent()).await.unwrap();

        assert_eq!(out.name, "refund-bot");
        assert_eq!(
            calls(&seen),
            vec![
                ("GET".to_string(), "/api/v1/agents/refund-bot".to_string()),
                ("POST".to_string(), "/api/v1/agents".to_string()),
            ]
        );
        let body: serde_json::Value = serde_json::from_str(&seen.lock().unwrap()[1].2).unwrap();
        assert_eq!(body["name"], "refund-bot");
        assert_eq!(body["description"], "Pays refunds");
    }

    #[tokio::test]
    async fn register_sends_the_tools_that_need_approval() {
        let stored = serde_json::to_value(agent()).unwrap();
        let routes = HashMap::from([("POST /api/v1/agents", (201, stored))]);
        let (base, seen) = fake_control_plane(routes).await;

        let with_gate = Agent::builder("refund-bot")
            .approval_tool("issue_refund")
            .build();
        AgentOvenClient::new(&base)
            .unwrap()
            .register(&with_gate)
            .await
            .unwrap();
        let body: serde_json::Value = serde_json::from_str(&seen.lock().unwrap()[1].2).unwrap();
        assert_eq!(body["approval_tools"], serde_json::json!(["issue_refund"]));
    }

    #[tokio::test]
    async fn register_updates_with_put_when_the_agent_exists() {
        let stored = serde_json::to_value(agent()).unwrap();
        let routes = HashMap::from([
            ("GET /api/v1/agents/refund-bot", (200, stored.clone())),
            ("PUT /api/v1/agents/refund-bot", (200, stored)),
        ]);
        let (base, seen) = fake_control_plane(routes).await;

        let client = AgentOvenClient::new(&base).unwrap();
        let out = client.register(&agent()).await.unwrap();

        assert_eq!(out.name, "refund-bot");
        assert_eq!(
            calls(&seen),
            vec![
                ("GET".to_string(), "/api/v1/agents/refund-bot".to_string()),
                ("PUT".to_string(), "/api/v1/agents/refund-bot".to_string()),
            ]
        );
    }

    #[tokio::test]
    async fn register_fails_loudly_when_the_lookup_fails() {
        let routes = HashMap::from([(
            "GET /api/v1/agents/refund-bot",
            (500, serde_json::json!({"error": "boom"})),
        )]);
        let (base, seen) = fake_control_plane(routes).await;

        let client = AgentOvenClient::new(&base).unwrap();
        assert!(client.register(&agent()).await.is_err());
        // It did not guess: nothing was created or changed.
        assert_eq!(calls(&seen).len(), 1);
    }

    #[tokio::test]
    async fn register_brings_a_retired_agent_back_with_post() {
        let routes = HashMap::from([
            (
                "GET /api/v1/agents/refund-bot",
                (
                    200,
                    serde_json::json!({"name": "refund-bot", "status": "retired"}),
                ),
            ),
            (
                "POST /api/v1/agents",
                (201, serde_json::to_value(agent()).unwrap()),
            ),
        ]);
        let (base, seen) = fake_control_plane(routes).await;
        AgentOvenClient::new(&base)
            .unwrap()
            .register(&agent())
            .await
            .unwrap();
        let verbs: Vec<String> = calls(&seen).into_iter().map(|(m, _)| m).collect();
        assert_eq!(
            verbs,
            vec!["GET", "POST"],
            "a retired agent is created again, not updated"
        );
    }

    #[tokio::test]
    async fn a_name_cannot_walk_to_another_route_and_retire_is_a_delete() {
        let routes = HashMap::from([
            (
                "DELETE /api/v1/agents/..%2F..%2Fadmin%2Fx",
                (200, serde_json::json!({"status": "deleted"})),
            ),
            (
                "DELETE /api/v1/agents/refund-bot",
                (200, serde_json::json!({"status": "deleted"})),
            ),
        ]);
        let (base, seen) = fake_control_plane(routes).await;
        let client = AgentOvenClient::new(&base).unwrap();
        client.retire_agent("refund-bot").await.unwrap();
        client.retire_agent("../../admin/x").await.unwrap();
        assert_eq!(
            calls(&seen),
            vec![
                (
                    "DELETE".to_string(),
                    "/api/v1/agents/refund-bot".to_string()
                ),
                (
                    "DELETE".to_string(),
                    "/api/v1/agents/..%2F..%2Fadmin%2Fx".to_string()
                ),
            ]
        );
    }

    #[tokio::test]
    async fn a_server_that_goes_quiet_ends_in_a_timeout_and_a_redirect_is_not_followed() {
        // A server that accepts and never answers.
        let silent = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}", silent.local_addr().unwrap());
        tokio::spawn(async move {
            let mut held = Vec::new();
            loop {
                held.push(silent.accept().await.unwrap());
            }
        });
        let client = AgentOvenClient::new(&base)
            .unwrap()
            .with_timeout(Duration::from_millis(300));
        let started = std::time::Instant::now();
        assert!(client.get_agent("x", None).await.is_err());
        assert!(
            started.elapsed() < Duration::from_secs(5),
            "the request must give up"
        );

        // A redirect to another host would carry the credential there: it is an error, not followed.
        let target = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let target_addr = target.local_addr().unwrap();
        let hit = Arc::new(Mutex::new(false));
        let hit2 = hit.clone();
        tokio::spawn(async move {
            if target.accept().await.is_ok() {
                *hit2.lock().unwrap() = true;
            }
        });
        let redirector = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let rbase = format!("http://{}", redirector.local_addr().unwrap());
        tokio::spawn(async move {
            let (mut sock, _) = redirector.accept().await.unwrap();
            let mut buf = [0u8; 2048];
            let _ = sock.read(&mut buf).await;
            let reply = format!("HTTP/1.1 302 Found\r\nLocation: http://{target_addr}/x\r\nContent-Length: 0\r\nConnection: close\r\n\r\n");
            let _ = sock.write_all(reply.as_bytes()).await;
        });
        let client = AgentOvenClient::new(&rbase).unwrap().with_api_key("secret");
        assert!(client.get_agent("x", None).await.is_err());
        tokio::time::sleep(Duration::from_millis(200)).await;
        assert!(
            !*hit.lock().unwrap(),
            "the redirect target must never be contacted"
        );
    }

    #[test]
    fn debug_of_the_client_hides_the_key() {
        let c = AgentOvenClient::new("http://localhost:8080")
            .unwrap()
            .with_api_key("sk-SECRET");
        assert!(!format!("{c:?}").contains("SECRET"));
    }

    // ── The system prompt is the agent's prompt ingredient ──────────────
    // The control plane refuses a top-level `system_prompt` (422 "there is no such field"), so the client
    // never sends one: `agentoven agent register --system-prompt` failed with exactly that.

    fn body_of(seen: &Seen, i: usize) -> serde_json::Value {
        serde_json::from_str(&seen.lock().unwrap()[i].2).unwrap()
    }

    fn prompts(body: &serde_json::Value) -> Vec<serde_json::Value> {
        body["ingredients"]
            .as_array()
            .map(|l| {
                l.iter()
                    .filter(|i| i["kind"] == "prompt")
                    .cloned()
                    .collect()
            })
            .unwrap_or_default()
    }

    #[tokio::test]
    async fn register_sends_the_system_prompt_as_a_prompt_ingredient() {
        let stored = serde_json::to_value(agent()).unwrap();
        let routes = HashMap::from([("POST /api/v1/agents", (201, stored))]);
        let (base, seen) = fake_control_plane(routes).await;

        let a = Agent::builder("refund-bot")
            .model_provider("anthropic")
            .model_name("claude-haiku-4-5")
            .system_prompt("You pay refunds.")
            .build();
        AgentOvenClient::new(&base)
            .unwrap()
            .register(&a)
            .await
            .unwrap();

        let body = body_of(&seen, 1);
        assert!(body.get("system_prompt").is_none(), "{body}");
        assert_eq!(
            body["ingredients"],
            serde_json::json!([{
                "name": "system-prompt", "kind": "prompt",
                "config": {"text": "You pay refunds."}, "required": true,
            }])
        );
    }

    #[tokio::test]
    async fn register_keeps_a_prompt_ingredient_the_agent_declares() {
        let stored = serde_json::to_value(agent()).unwrap();
        let routes = HashMap::from([("POST /api/v1/agents", (201, stored))]);
        let (base, seen) = fake_control_plane(routes).await;

        let a = Agent::builder("refund-bot")
            .system_prompt("ignored")
            .ingredient(
                crate::Ingredient::prompt("support-v2")
                    .config(serde_json::json!({"prompt_name": "support", "version": 2}))
                    .build(),
            )
            .build();
        AgentOvenClient::new(&base)
            .unwrap()
            .register(&a)
            .await
            .unwrap();

        let p = prompts(&body_of(&seen, 1));
        assert_eq!(p.len(), 1);
        assert_eq!(p[0]["name"], "support-v2");
    }

    #[tokio::test]
    async fn register_of_an_existing_agent_keeps_its_ingredients_and_replaces_its_prompt() {
        let stored = serde_json::json!({
            "name": "refund-bot", "status": "ready",
            "ingredients": [
                {"id": "1", "name": "lookup", "kind": "tool", "required": true},
                {"id": "2", "name": "system-prompt", "kind": "prompt", "config": {"text": "old"}, "required": true},
            ],
        });
        let routes = HashMap::from([
            ("GET /api/v1/agents/refund-bot", (200, stored.clone())),
            (
                "PUT /api/v1/agents/refund-bot",
                (200, serde_json::to_value(agent()).unwrap()),
            ),
        ]);
        let (base, seen) = fake_control_plane(routes).await;

        let a = Agent::builder("refund-bot").system_prompt("new").build();
        AgentOvenClient::new(&base)
            .unwrap()
            .register(&a)
            .await
            .unwrap();

        let body = body_of(&seen, 1);
        let names: Vec<_> = body["ingredients"]
            .as_array()
            .unwrap()
            .iter()
            .map(|i| i["name"].clone())
            .collect();
        assert_eq!(names, vec!["lookup", "system-prompt"]); // the tool is kept, the prompt stays in place
        assert_eq!(prompts(&body)[0]["config"]["text"], "new");
    }

    #[tokio::test]
    async fn an_edit_of_the_system_prompt_starts_from_the_draft_and_an_empty_one_clears_it() {
        // A baked agent: its stored ingredients are what runs, its draft holds the edits waiting for the
        // next bake. The edit must start from the draft, or it would undo the edits waiting there.
        let stored = serde_json::json!({
            "name": "refund-bot", "status": "ready",
            "ingredients": [{"name": "old-tool", "kind": "tool", "required": true}],
            "draft": {"ingredients": [
                {"name": "system-prompt", "kind": "prompt", "config": {"text": "draft"}, "required": true},
                {"name": "new-tool", "kind": "tool", "required": true},
            ]},
        });
        let routes = HashMap::from([("GET /api/v1/agents/refund-bot", (200, stored))]);
        let (base, _seen) = fake_control_plane(routes).await;
        let client = AgentOvenClient::new(&base).unwrap();

        let set = client
            .system_prompt_ingredients("refund-bot", "Be brief.")
            .await
            .unwrap();
        assert_eq!(
            set,
            serde_json::json!([
                {"name": "system-prompt", "kind": "prompt", "config": {"text": "Be brief."}, "required": true},
                {"name": "new-tool", "kind": "tool", "required": true},
            ])
        );
        let cleared = client
            .system_prompt_ingredients("refund-bot", "")
            .await
            .unwrap();
        assert_eq!(
            cleared,
            serde_json::json!([{"name": "new-tool", "kind": "tool", "required": true}])
        );
    }

    #[test]
    fn removing_the_only_ingredient_leaves_none_and_a_cleared_draft_is_honoured() {
        assert!(with_system_prompt(vec![system_prompt_ingredient("x")], "").is_empty());
        let agent = serde_json::json!({
            "ingredients": [{"name": "t", "kind": "tool"}],
            "draft": {"cleared": ["ingredients"]},
        });
        assert!(pending_ingredients(&agent).is_empty());
        assert_eq!(
            with_system_prompt(pending_ingredients(&agent), "hi"),
            vec![system_prompt_ingredient("hi")]
        );
    }

    // ── Shapes the control plane sends and takes ─────────────────────────

    #[tokio::test]
    async fn bake_reads_the_accepted_answer_which_is_not_the_agent() {
        // `agentoven agent bake` printed "Bake failed: error decoding response body" though the server baked.
        let accepted = serde_json::json!({
            "name": "refund-bot", "version": "1.0.0", "environment": "production", "status": "baking",
            "agent_card": "/agents/refund-bot/a2a/.well-known/agent-card.json",
        });
        let routes = HashMap::from([("POST /api/v1/agents/refund-bot/bake", (202, accepted))]);
        let (base, seen) = fake_control_plane(routes).await;
        let out = AgentOvenClient::new(&base)
            .unwrap()
            .bake(&agent(), "production")
            .await
            .unwrap();
        assert_eq!(out.status, "baking");
        assert_eq!(out.environment.as_deref(), Some("production"));
        // The agent's own version is not sent: a version in a bake names the version it makes, and the
        // current one is refused (409) once the agent was edited since its last bake.
        assert_eq!(
            body_of(&seen, 0),
            serde_json::json!({"environment": "production"})
        );
    }

    #[tokio::test]
    async fn bake_as_sends_the_version_it_is_given() {
        let accepted =
            serde_json::json!({"name": "refund-bot", "version": "1.1.0", "status": "baking"});
        let routes = HashMap::from([("POST /api/v1/agents/refund-bot/bake", (202, accepted))]);
        let (base, seen) = fake_control_plane(routes).await;
        AgentOvenClient::new(&base)
            .unwrap()
            .bake_as("refund-bot", Some("1.1.0"), "staging")
            .await
            .unwrap();
        assert_eq!(
            body_of(&seen, 0),
            serde_json::json!({"version": "1.1.0", "environment": "staging"})
        );
    }

    #[tokio::test]
    async fn recook_and_cool_read_their_answers() {
        let routes = HashMap::from([
            (
                "POST /api/v1/agents/refund-bot/recook",
                (
                    202,
                    serde_json::json!({"name": "refund-bot", "version": "1.0.1", "status": "baking", "re_cooked": true}),
                ),
            ),
            (
                "POST /api/v1/agents/refund-bot/cool",
                (
                    200,
                    serde_json::json!({"name": "refund-bot", "status": "cooled"}),
                ),
            ),
        ]);
        let (base, _) = fake_control_plane(routes).await;
        let client = AgentOvenClient::new(&base).unwrap();
        let recooked = client
            .recook_agent("refund-bot", serde_json::json!({}))
            .await
            .unwrap();
        assert_eq!(recooked["status"], "baking");
        let cooled = client.cool_agent("refund-bot").await.unwrap();
        assert_eq!(cooled["status"], "cooled");
    }

    /// An agent as the control plane sends it, with the tag it writes on a burnt agent.
    fn burnt() -> serde_json::Value {
        serde_json::json!({
            "id": "a1", "name": "refund-bot", "version": "1.0.0", "description": "", "framework": "custom",
            "status": "burnt", "tags": {"error": "provider test failed", "team": "billing"},
            "ingredients": [{"id": "i1", "name": "claude-haiku-4-5", "kind": "model", "required": true,
                             "config": {"provider": "anthropic", "model": "claude-haiku-4-5"}}],
            "guardrails": [{"id": "g1", "kind": "content_filter", "stage": "input", "enabled": true}],
            "created_at": "2026-12-04T10:00:00Z", "updated_at": "2026-12-04T10:00:00Z",
        })
    }

    #[tokio::test]
    async fn tags_are_a_map_both_ways_and_an_agent_with_tags_is_read() {
        // `--tag x` was refused (422 "tags: must be an object") and a burnt agent's `tags.error` broke
        // `agent get` and `agent update`.
        let routes = HashMap::from([
            ("POST /api/v1/agents", (201, burnt())),
            ("GET /api/v1/agents/burnt-bot", (200, burnt())),
            ("PUT /api/v1/agents/burnt-bot", (200, burnt())),
        ]);
        let (base, seen) = fake_control_plane(routes).await;
        let client = AgentOvenClient::new(&base).unwrap();
        let a = Agent::builder("refund-bot")
            .tag("nightly")
            .tag("team=billing")
            .build();
        client.register(&a).await.unwrap();
        assert_eq!(
            body_of(&seen, 1)["tags"],
            serde_json::json!({"nightly": "", "team": "billing"})
        );

        let got = client.get_agent("burnt-bot", None).await.unwrap();
        assert_eq!(got.tags["error"], "provider test failed");
        assert_eq!(got.ingredients[0].provider.as_deref(), Some("anthropic"));
        assert!(got.guardrails[0].enabled);
        let updated = client
            .update_agent("burnt-bot", serde_json::json!({"description": "x"}))
            .await
            .unwrap();
        assert_eq!(updated.tags["team"], "billing");
    }

    #[tokio::test]
    async fn register_sends_ingredients_and_guardrails_in_the_shape_the_server_takes() {
        let stored = serde_json::to_value(agent()).unwrap();
        let routes = HashMap::from([("POST /api/v1/agents", (201, stored))]);
        let (base, seen) = fake_control_plane(routes).await;
        let a = Agent::builder("refund-bot")
            .model_provider("anthropic")
            .model_name("claude-haiku-4-5")
            .ingredient(crate::Ingredient::model("claude-haiku-4-5").build())
            .ingredient(
                crate::Ingredient::model("gpt-4o")
                    .provider("openai")
                    .role("fallback")
                    .build(),
            )
            .guardrail(crate::Guardrail::parse("pii_detection").unwrap())
            .guardrail(crate::Guardrail::parse("max_length:output").unwrap())
            .build();
        AgentOvenClient::new(&base)
            .unwrap()
            .register(&a)
            .await
            .unwrap();
        let body = body_of(&seen, 1);
        // One model ingredient (the control plane allows one); the fallback is the backup model.
        assert_eq!(
            body["ingredients"],
            serde_json::json!([
                {"kind": "model", "name": "claude-haiku-4-5", "required": true,
                 "config": {"model": "claude-haiku-4-5", "provider": "anthropic"}},
            ])
        );
        assert_eq!(body["backup_provider"], "openai");
        assert_eq!(body["backup_model"], "gpt-4o");
        // `enabled` is always sent: the server reads a missing one as off and then never checks the rule.
        assert_eq!(
            body["guardrails"],
            serde_json::json!([
                {"kind": "pii_detection", "stage": "input", "enabled": true},
                {"kind": "max_length", "stage": "output", "enabled": true},
            ])
        );
    }

    #[tokio::test]
    async fn a_refused_write_carries_the_servers_message() {
        let routes = HashMap::from([(
            "POST /api/v1/agents",
            (
                400,
                serde_json::json!({"error": "guardrail 1 (\"\", kind \"max_length\"): needs max_characters or max_words greater than zero"}),
            ),
        )]);
        let (base, _) = fake_control_plane(routes).await;
        let e = AgentOvenClient::new(&base)
            .unwrap()
            .register(&agent())
            .await
            .unwrap_err();
        assert!(e.to_string().contains("needs max_characters"), "{e}");
        assert_eq!(e.downcast_ref::<crate::ApiError>().unwrap().status, 400);
    }

    #[test]
    fn a_guardrail_kind_or_stage_the_server_does_not_know_is_refused_here() {
        for bad in ["content-filter:pre", "content_filter:pre", "pii:input", ""] {
            assert!(crate::Guardrail::parse(bad).is_err(), "{bad}");
        }
        let g = crate::Guardrail::parse("content_filter").unwrap();
        assert_eq!((g.stage.as_str(), g.enabled), ("input", true));
        let g = crate::Guardrail::parse(r#"max_length:output:{"max_characters":2000}"#).unwrap();
        assert_eq!(g.config, Some(serde_json::json!({"max_characters": 2000})));
        assert!(crate::Guardrail::parse("max_length:output:2000").is_err());
        assert!(crate::Guardrail::parse("max_length:output:{oops").is_err());
        for stage in crate::GUARDRAIL_STAGES {
            for kind in crate::GUARDRAIL_KINDS {
                assert!(crate::Guardrail::parse(&format!("{kind}:{stage}")).is_ok());
            }
        }
    }

    // ── A second model ingredient marked as the fallback is the backup model ─────────────────
    // The control plane allows one model ingredient ("an agent has one model ingredient; this is the second").

    #[tokio::test]
    async fn register_sends_a_fallback_model_ingredient_as_the_backup_model() {
        let stored = serde_json::to_value(agent()).unwrap();
        let routes = HashMap::from([("POST /api/v1/agents", (201, stored))]);
        let (base, seen) = fake_control_plane(routes).await;

        let a = Agent::builder("refund-bot")
            .ingredient(
                crate::Ingredient::model("gpt-4o")
                    .provider("openai")
                    .build(),
            )
            .ingredient(
                crate::Ingredient::model("claude-sonnet")
                    .provider("anthropic")
                    .role("fallback")
                    .build(),
            )
            .build();
        AgentOvenClient::new(&base)
            .unwrap()
            .register(&a)
            .await
            .unwrap();

        let body = body_of(&seen, 1);
        assert_eq!(body["backup_provider"], "anthropic");
        assert_eq!(body["backup_model"], "claude-sonnet");
        let models: Vec<_> = body["ingredients"]
            .as_array()
            .unwrap()
            .iter()
            .filter(|i| i["kind"] == "model")
            .map(|i| i["name"].clone())
            .collect();
        assert_eq!(models, vec!["gpt-4o"]);
    }

    #[test]
    fn a_fallback_is_taken_only_beside_another_model_and_with_its_provider() {
        let model = |name: &str, cfg: serde_json::Value| serde_json::json!({"kind": "model", "name": name, "config": cfg});
        // Alone, a fallback-marked model is the agent's model: left alone.
        let mut one = vec![model(
            "m",
            serde_json::json!({"provider": "p", "role": "fallback"}),
        )];
        assert_eq!(take_fallback_model(&mut one), None);
        assert_eq!(one.len(), 1);
        // No provider: nothing to fail over to; the control plane explains the two models.
        let mut no_provider = vec![
            model("a", serde_json::json!({"provider": "p"})),
            model("b", serde_json::json!({"role": "fallback"})),
        ];
        assert_eq!(take_fallback_model(&mut no_provider), None);
        assert_eq!(no_provider.len(), 2);
        // `config.model` wins over the name; `backup` is the same role.
        let mut two = vec![
            model("a", serde_json::json!({"provider": "p"})),
            model(
                "alias",
                serde_json::json!({"provider": "q", "model": "real", "role": "backup"}),
            ),
        ];
        assert_eq!(
            take_fallback_model(&mut two),
            Some(("q".to_string(), "real".to_string()))
        );
        assert_eq!(two.len(), 1);
    }
}
