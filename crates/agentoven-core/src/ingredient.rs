//! Ingredient — models, tools, prompts, and data sources that go into an agent.
//!
//! In AgentOven's kitchen vocabulary, ingredients are the building blocks
//! that get combined to bake an agent.

use serde::{Deserialize, Serialize};

/// An ingredient used by an agent — a model, tool, prompt, or data source.
///
/// On the wire the control plane has only `id`, `name`, `kind`, `config` and `required`: `provider` and
/// `role` travel inside `config` (`config.provider`, `config.role`), where the control plane reads them, and a
/// model ingredient's `config.model` is its name unless the config says otherwise. Reading accepts them at
/// the top level too (an older file) and fills `provider` and `role` from `config`.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(from = "IngredientWire", into = "IngredientWire")]
pub struct Ingredient {
    /// Unique identifier (set by the control plane).
    pub id: String,

    /// The kind of ingredient.
    pub kind: IngredientKind,

    /// Name/identifier of the ingredient (e.g., "gpt-4o", "doc-reader").
    pub name: String,

    /// Provider or protocol (e.g., "azure-openai", "mcp"). Sent as `config.provider`.
    pub provider: Option<String>,

    /// Role in the agent (e.g., "primary", "fallback", "evaluator"). Sent as `config.role`.
    pub role: Option<String>,

    /// Whether this ingredient is required.
    pub required: bool,

    /// Configuration specific to this ingredient.
    pub config: Option<serde_json::Value>,
}

/// The ingredient as the control plane sends and takes it.
#[derive(Serialize, Deserialize)]
struct IngredientWire {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    id: String,
    kind: IngredientKind,
    name: String,
    /// Read only (an older file); never sent, the control plane refuses it.
    #[serde(default, skip_serializing)]
    provider: Option<String>,
    #[serde(default, skip_serializing)]
    role: Option<String>,
    #[serde(default = "default_required")]
    required: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    config: Option<serde_json::Value>,
}

impl From<IngredientWire> for Ingredient {
    fn from(w: IngredientWire) -> Self {
        let from_config = |key: &str| {
            w.config
                .as_ref()
                .and_then(|c| c[key].as_str())
                .filter(|s| !s.is_empty())
                .map(String::from)
        };
        let provider = w.provider.clone().or_else(|| from_config("provider"));
        let role = w.role.clone().or_else(|| from_config("role"));
        Ingredient {
            id: w.id,
            kind: w.kind,
            name: w.name,
            provider,
            role,
            required: w.required,
            config: w.config,
        }
    }
}

impl From<Ingredient> for IngredientWire {
    fn from(i: Ingredient) -> Self {
        let config = match i.config {
            // A config that is not an object is sent as it is (the control plane will say what is wrong).
            Some(other) if !other.is_object() => Some(other),
            config => {
                let mut map = match config {
                    Some(serde_json::Value::Object(m)) => m,
                    _ => serde_json::Map::new(),
                };
                let mut put = |key: &str, value: Option<String>| {
                    if let Some(v) = value.filter(|v| !v.is_empty()) {
                        map.entry(key.to_string())
                            .or_insert(serde_json::Value::String(v));
                    }
                };
                put("provider", i.provider);
                put("role", i.role);
                if i.kind == IngredientKind::Model {
                    put("model", Some(i.name.clone()));
                }
                (!map.is_empty()).then_some(serde_json::Value::Object(map))
            }
        };
        IngredientWire {
            id: i.id,
            kind: i.kind,
            name: i.name,
            provider: None,
            role: None,
            required: i.required,
            config,
        }
    }
}

fn default_required() -> bool {
    true
}

/// Builder for creating ingredients with a fluent API.
#[derive(Debug)]
pub struct IngredientBuilder {
    kind: IngredientKind,
    name: String,
    provider: Option<String>,
    role: Option<String>,
    config: Option<serde_json::Value>,
}

impl IngredientBuilder {
    pub fn provider(mut self, provider: impl Into<String>) -> Self {
        self.provider = Some(provider.into());
        self
    }

    pub fn role(mut self, role: impl Into<String>) -> Self {
        self.role = Some(role.into());
        self
    }

    pub fn config(mut self, config: serde_json::Value) -> Self {
        self.config = Some(config);
        self
    }

    pub fn build(self) -> Ingredient {
        Ingredient {
            id: String::new(),
            kind: self.kind,
            name: self.name,
            provider: self.provider,
            role: self.role,
            required: true,
            config: self.config,
        }
    }
}

impl Ingredient {
    /// Create a model ingredient.
    pub fn model(name: impl Into<String>) -> IngredientBuilder {
        IngredientBuilder {
            kind: IngredientKind::Model,
            name: name.into(),
            provider: None,
            role: None,
            config: None,
        }
    }

    /// Create a tool ingredient.
    pub fn tool(name: impl Into<String>) -> IngredientBuilder {
        IngredientBuilder {
            kind: IngredientKind::Tool,
            name: name.into(),
            provider: None,
            role: None,
            config: None,
        }
    }

    /// Create a prompt ingredient.
    pub fn prompt(name: impl Into<String>) -> IngredientBuilder {
        IngredientBuilder {
            kind: IngredientKind::Prompt,
            name: name.into(),
            provider: None,
            role: None,
            config: None,
        }
    }

    /// Create a data source ingredient.
    pub fn data(name: impl Into<String>) -> IngredientBuilder {
        IngredientBuilder {
            kind: IngredientKind::Data,
            name: name.into(),
            provider: None,
            role: None,
            config: None,
        }
    }

    /// Create an observability ingredient.
    pub fn observability(name: impl Into<String>) -> IngredientBuilder {
        IngredientBuilder {
            kind: IngredientKind::Observability,
            name: name.into(),
            provider: None,
            role: None,
            config: None,
        }
    }

    /// Create an embedding ingredient.
    pub fn embedding(name: impl Into<String>) -> IngredientBuilder {
        IngredientBuilder {
            kind: IngredientKind::Embedding,
            name: name.into(),
            provider: None,
            role: None,
            config: None,
        }
    }

    /// Create a vector store ingredient.
    pub fn vectorstore(name: impl Into<String>) -> IngredientBuilder {
        IngredientBuilder {
            kind: IngredientKind::VectorStore,
            name: name.into(),
            provider: None,
            role: None,
            config: None,
        }
    }

    /// Create a retriever ingredient.
    pub fn retriever(name: impl Into<String>) -> IngredientBuilder {
        IngredientBuilder {
            kind: IngredientKind::Retriever,
            name: name.into(),
            provider: None,
            role: None,
            config: None,
        }
    }

    /// Use a skill of the kitchen (it must be accepted to run).
    pub fn skill(name: impl Into<String>) -> IngredientBuilder {
        IngredientBuilder {
            kind: IngredientKind::Skill,
            name: name.into(),
            provider: None,
            role: None,
            config: None,
        }
    }

    /// Attach an evaluation scenario to the agent (run by the scenario environment, Pro).
    pub fn scenario(name: impl Into<String>) -> IngredientBuilder {
        IngredientBuilder {
            kind: IngredientKind::Scenario,
            name: name.into(),
            provider: None,
            role: None,
            config: None,
        }
    }
}

/// The kind of ingredient.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(rename_all = "lowercase")]
pub enum IngredientKind {
    /// An LLM model (e.g., GPT-4o, Claude, Llama).
    Model,
    /// A tool accessible via MCP or API.
    Tool,
    /// A prompt template.
    Prompt,
    /// A data source (vector store, database, file).
    Data,
    /// Observability configuration.
    Observability,
    /// Embedding model configuration.
    Embedding,
    /// Vector store backend configuration.
    #[serde(rename = "vectorstore")]
    VectorStore,
    /// Retriever pipeline configuration.
    Retriever,
    /// Evaluation scenario the agent is run against.
    Scenario,
    /// A skill of the kitchen the agent may use.
    Skill,
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    // The control plane refuses `provider` and `role` at the top level ("ingredients[0].provider: there is
    // no such field") and reads a model ingredient's provider and model from `config`.
    #[test]
    fn provider_and_role_travel_in_config_and_a_model_names_itself() {
        let ing = Ingredient::model("claude-haiku-4-5")
            .provider("anthropic")
            .role("fallback")
            .build();
        assert_eq!(
            serde_json::to_value(&ing).unwrap(),
            json!({
                "kind": "model", "name": "claude-haiku-4-5", "required": true,
                "config": {"provider": "anthropic", "role": "fallback", "model": "claude-haiku-4-5"},
            })
        );
        // What the config already says wins; a tool without either sends no config at all.
        let ing = Ingredient::model("primary")
            .provider("anthropic")
            .config(json!({"provider": "openai", "model": "gpt-4o", "temperature": 0.2}))
            .build();
        let v = serde_json::to_value(&ing).unwrap();
        assert_eq!(
            v["config"],
            json!({"provider": "openai", "model": "gpt-4o", "temperature": 0.2})
        );
        let tool = serde_json::to_value(Ingredient::tool("search").build()).unwrap();
        assert_eq!(
            tool,
            json!({"kind": "tool", "name": "search", "required": true})
        );
    }

    #[test]
    fn reading_fills_provider_and_role_from_config_and_accepts_an_older_top_level_shape() {
        let from_server: Ingredient = serde_json::from_value(json!({
            "id": "i1", "kind": "model", "name": "m", "required": true,
            "config": {"provider": "anthropic", "model": "m", "role": "primary"},
        }))
        .unwrap();
        assert_eq!(from_server.provider.as_deref(), Some("anthropic"));
        assert_eq!(from_server.role.as_deref(), Some("primary"));
        // Round trip: the same config goes back, nothing at the top level.
        let back = serde_json::to_value(&from_server).unwrap();
        assert!(back.get("provider").is_none() && back.get("role").is_none());
        assert_eq!(back["config"]["provider"], "anthropic");

        let old: Ingredient = serde_json::from_value(
            json!({"kind": "tool", "name": "reader", "provider": "mcp", "role": "helper"}),
        )
        .unwrap();
        let wire = serde_json::to_value(&old).unwrap();
        assert!(wire.get("provider").is_none(), "{wire}");
        assert_eq!(wire["config"], json!({"provider": "mcp", "role": "helper"}));
    }
}
