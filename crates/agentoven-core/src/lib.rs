//! # agentoven-core
//!
//! Core SDK library for AgentOven — the enterprise agent control plane.
//!
//! This crate provides the building blocks for:
//! - Defining and registering agents (recipes)
//! - Connecting to the AgentOven control plane
//! - Model routing across providers
//! - Observability via OpenTelemetry
//! - Multi-agent workflow orchestration
//!
//! ## Quick Start
//!
//! ```rust,no_run
//! use agentoven_core::{Agent, Ingredient, AgentOvenClient};
//!
//! #[tokio::main]
//! async fn main() -> Result<(), Box<dyn std::error::Error>> {
//!     let client = AgentOvenClient::new("http://localhost:8080")?;
//!
//!     let agent = Agent::builder("summarizer")
//!         .version("1.0.0")
//!         .description("Summarizes documents with citations")
//!         .ingredient(Ingredient::model("gpt-4o").provider("azure-openai").build())
//!         .ingredient(Ingredient::model("claude-sonnet").provider("anthropic").role("fallback").build())
//!         .ingredient(Ingredient::tool("doc-reader").build())
//!         .build();
//!
//!     client.register(&agent).await?;
//!     client.bake(&agent, "production").await?;
//!     Ok(())
//! }
//! ```

pub mod agent;
pub mod client;
pub mod config;
pub mod ingredient;
pub mod recipe;
pub mod refcheck;
pub mod router;
pub mod telemetry;

/// A fake control plane for tests: a loopback HTTP server that records requests.
#[cfg(any(test, feature = "testing"))]
pub mod testing;

// Re-exports
pub use agent::{Agent, AgentBuilder, AgentMode, AgentStatus, Guardrail};
pub use client::connection::{
    connect, AgentRef, Approval, ApprovalFilter, Connection, ConnectionBuilder, Decision, Run,
    RunOptions, RunStream, Session, SignMethod, SignPrompt, SignatureRequired, StreamEvent,
    StreamInterrupted,
};
pub use client::controls::{
    budget_record_id, BudgetScope, BUDGET_PERIODS, BUDGET_UNITS, CACHE_MODES, LIMIT_SCOPES,
    USAGE_GROUPS,
};
pub use client::edition::{
    pro_contact_line, ProFeatureRequired, PRO_CONTACT_EMAIL, PRO_CONTACT_URL,
};
pub use client::pro::{
    check_retention_mode, check_role, ApiError, DatasetExport, OidcSigningRequired, Signature,
    KITCHEN_ROLES, PERSON_ROLES, SIGNING_GATES, SIGNING_TOKEN_HEADER,
};
pub use client::AgentOvenClient;
pub use config::AgentOvenConfig;
pub use ingredient::{Ingredient, IngredientKind};
pub use recipe::{Recipe, Step, StepKind};
pub use refcheck::{Catalog, ConfigurationError, Problem, Validation};
pub use router::{ModelProvider, RoutingStrategy};

// The bake receipt, the tag map and the guardrail kinds and stages the control plane knows.
pub use agent::{BakeAccepted, Tags, GUARDRAIL_KINDS, GUARDRAIL_STAGES};

// Re-export a2a-ao types for convenience
pub use a2a_ao;
