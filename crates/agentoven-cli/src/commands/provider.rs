//! `agentoven provider` — manage model providers.

use clap::{Args, Subcommand};
use colored::Colorize;

use super::refs;

#[derive(Subcommand)]
pub enum ProviderCommands {
    /// List all registered model providers.
    List,
    /// Add a new model provider.
    Add(AddArgs),
    /// Get details of a specific provider.
    Get(GetArgs),
    /// Update a provider's configuration.
    Update(UpdateArgs),
    /// Remove a model provider.
    Remove(RemoveArgs),
    /// Test provider connectivity and credentials.
    Test(TestArgs),
    /// Discover models available from a provider.
    Discover(DiscoverArgs),
}

#[derive(Args)]
pub struct AddArgs {
    /// Provider name (e.g., "my-openai").
    pub name: String,
    /// Provider kind: openai, azure-openai, anthropic, ollama, litellm.
    // No short form: `-k` is `--kitchen` on every command.
    #[arg(long)]
    pub kind: String,
    /// API key (or set via env).
    #[arg(long)]
    pub api_key: Option<String>,
    /// Base URL / endpoint.
    #[arg(long)]
    pub base_url: Option<String>,
    /// A model the provider serves (the first of its `models`).
    #[arg(long)]
    pub model: Option<String>,
}

#[derive(Args)]
pub struct GetArgs {
    /// Provider name.
    pub name: String,
}

#[derive(Args)]
pub struct UpdateArgs {
    /// Provider name.
    pub name: String,
    /// New API key.
    #[arg(long)]
    pub api_key: Option<String>,
    /// New base URL.
    #[arg(long)]
    pub base_url: Option<String>,
    /// A model to put first in the provider's models (the others are kept).
    #[arg(long)]
    pub model: Option<String>,
    /// Not supported: the control plane has no on/off switch for a provider (kept so old scripts get a clear
    /// error instead of "unexpected argument").
    #[arg(long, hide = true)]
    pub enabled: Option<bool>,
}

#[derive(Args)]
pub struct RemoveArgs {
    /// Provider name.
    pub name: String,
    /// Skip confirmation.
    #[arg(long)]
    pub force: bool,
}

#[derive(Args)]
pub struct TestArgs {
    /// Provider name.
    pub name: String,
}

#[derive(Args)]
pub struct DiscoverArgs {
    /// Provider name.
    pub name: String,
}

pub async fn execute(cmd: ProviderCommands) -> anyhow::Result<()> {
    match cmd {
        ProviderCommands::List => list().await,
        ProviderCommands::Add(args) => add(args).await,
        ProviderCommands::Get(args) => get(args).await,
        ProviderCommands::Update(args) => update(args).await,
        ProviderCommands::Remove(args) => remove(args).await,
        ProviderCommands::Test(args) => test(args).await,
        ProviderCommands::Discover(args) => discover(args).await,
    }
}

async fn list() -> anyhow::Result<()> {
    println!("\n  ⚙️ Model Providers:\n");

    let client = agentoven_core::AgentOvenClient::from_env()?;
    let providers = client
        .list_providers()
        .await
        .map_err(|e| refs::failed("Listing the providers", e))?;
    if providers.is_empty() {
        println!("  (no providers registered — use `agentoven provider add`)");
        return Ok(());
    }
    println!(
        "  {:<20} {:<14} {:<32} {}",
        "NAME".bold(),
        "KIND".bold(),
        "MODELS".bold(),
        "LAST TEST".bold()
    );
    println!("  {}", "─".repeat(78).dimmed());
    for p in &providers {
        println!(
            "  {:<20} {:<14} {:<32} {}",
            p["name"].as_str().unwrap_or("-"),
            p["kind"].as_str().unwrap_or("-"),
            models_text(p),
            last_test(p)
        );
    }
    println!("\n  {} {} provider(s)", "→".dimmed(), providers.len());
    Ok(())
}

/// The provider's models, as the control plane lists them (`models`).
fn models_text(p: &serde_json::Value) -> String {
    let models: Vec<&str> = p["models"]
        .as_array()
        .map(|m| m.iter().filter_map(|v| v.as_str()).collect())
        .unwrap_or_default();
    if models.is_empty() {
        "-".to_string()
    } else {
        models.join(", ")
    }
}

/// How the provider's last connectivity test went (`last_test_healthy`); the control plane has no on/off
/// switch for a provider.
fn last_test(p: &serde_json::Value) -> String {
    match p["last_test_healthy"].as_bool() {
        Some(true) => "🟢 healthy".to_string(),
        Some(false) => "🔴 failed".to_string(),
        // Never tested, or a store that does not keep the result: unknown either way.
        None => "-".to_string(),
    }
}

/// The body the control plane takes for a provider: `endpoint`, `models` and the key in `config.api_key`
/// (it ignores a top-level `api_key`, `base_url` or `default_model`, so a provider added that way had no key,
/// no endpoint and no models).
fn provider_body(
    api_key: Option<&str>,
    base_url: Option<&str>,
    models: Option<Vec<String>>,
) -> serde_json::Value {
    let mut body = serde_json::json!({});
    if let Some(key) = api_key.filter(|k| !k.is_empty()) {
        body["config"] = serde_json::json!({ "api_key": key });
    }
    if let Some(url) = base_url.filter(|u| !u.is_empty()) {
        body["endpoint"] = serde_json::json!(url);
    }
    if let Some(models) = models.filter(|m| !m.is_empty()) {
        body["models"] = serde_json::json!(models);
    }
    body
}

/// `models` with `first` at the front: the model named on the command line leads the list.
fn with_first(first: &str, models: &[String]) -> Vec<String> {
    std::iter::once(first.to_string())
        .chain(models.iter().filter(|m| m.as_str() != first).cloned())
        .collect()
}

async fn add(args: AddArgs) -> anyhow::Result<()> {
    println!("\n  ⚙️ Adding provider: {}\n", args.name.bold());

    let client = agentoven_core::AgentOvenClient::from_env()?;
    let mut body = provider_body(
        args.api_key.as_deref(),
        args.base_url.as_deref(),
        args.model.clone().map(|m| vec![m]),
    );
    body["name"] = serde_json::json!(args.name);
    body["kind"] = serde_json::json!(args.kind);

    let result = client
        .add_provider(body)
        .await
        .map_err(|e| refs::failed("Adding the provider", e))?;
    println!("  {} Provider '{}' added!", "✓".green().bold(), args.name);
    if result["models"].as_array().is_some_and(|m| !m.is_empty()) {
        println!("  {} Models: {}", "→".dimmed(), models_text(&result).cyan());
    }
    if let Some(endpoint) = result["endpoint"].as_str() {
        println!("  {} Endpoint: {}", "→".dimmed(), endpoint.cyan());
    }
    println!(
        "  {} Test with: {}",
        "→".dimmed(),
        format!("agentoven provider test {}", args.name).green()
    );
    Ok(())
}

async fn get(args: GetArgs) -> anyhow::Result<()> {
    println!("\n  ⚙️ Provider: {}\n", args.name.bold());

    let client = agentoven_core::AgentOvenClient::from_env()?;
    let p = client
        .get_provider(&args.name)
        .await
        .map_err(|e| refs::failed("Reading the provider", e))?;
    let field = |label: &str, value: &str| println!("  {:<16} {}", label.bold(), value);
    field("Name:", p["name"].as_str().unwrap_or("-"));
    field("Kind:", p["kind"].as_str().unwrap_or("-"));
    field("Models:", &models_text(&p));
    field(
        "Endpoint:",
        p["endpoint"].as_str().unwrap_or("(the kind's default)"),
    );
    let key = if p["config"]["api_key"]
        .as_str()
        .is_some_and(|k| !k.is_empty())
        || p["api_keys"].as_array().is_some_and(|k| !k.is_empty())
        || p["secret_ref"].as_str().is_some_and(|k| !k.is_empty())
    {
        "set".green().to_string()
    } else {
        "none".yellow().to_string()
    };
    field("API key:", &key);
    field("Last test:", &last_test(&p));
    if let Some(err) = p["last_test_error"].as_str().filter(|e| !e.is_empty()) {
        field("Last error:", &err.dimmed().to_string());
    }
    Ok(())
}

async fn update(args: UpdateArgs) -> anyhow::Result<()> {
    if args.enabled.is_some() {
        anyhow::bail!(
            "the control plane has no on/off switch for a provider; remove it with `agentoven provider remove {}`",
            args.name
        );
    }
    println!("\n  ⚙️ Updating provider: {}\n", args.name.bold());

    let client = agentoven_core::AgentOvenClient::from_env()?;
    // The control plane replaces the whole model list, so the model named here is put first and the others kept.
    let models = match &args.model {
        Some(model) => {
            let current = client
                .get_provider(&args.name)
                .await
                .map_err(|e| refs::failed("Reading the provider", e))?;
            let have: Vec<String> = current["models"]
                .as_array()
                .map(|m| {
                    m.iter()
                        .filter_map(|v| v.as_str().map(String::from))
                        .collect()
                })
                .unwrap_or_default();
            Some(with_first(model, &have))
        }
        None => None,
    };
    let body = provider_body(args.api_key.as_deref(), args.base_url.as_deref(), models);
    if body.as_object().is_some_and(|o| o.is_empty()) {
        anyhow::bail!("nothing to change: give --api-key, --base-url or --model");
    }
    client
        .update_provider(&args.name, body)
        .await
        .map_err(|e| refs::failed("Updating the provider", e))?;
    println!("  {} Provider '{}' updated.", "✓".green().bold(), args.name);
    Ok(())
}

async fn remove(args: RemoveArgs) -> anyhow::Result<()> {
    if !args.force {
        let confirm = dialoguer::Confirm::new()
            .with_prompt(format!("  Remove provider '{}'?", args.name))
            .default(false)
            .interact()?;
        if !confirm {
            println!("  {} Cancelled.", "→".dimmed());
            return Ok(());
        }
    }

    let client = agentoven_core::AgentOvenClient::from_env()?;
    client
        .delete_provider(&args.name)
        .await
        .map_err(|e| refs::failed("Removing the provider", e))?;
    println!("  {} Provider '{}' removed.", "✓".green().bold(), args.name);
    Ok(())
}

async fn test(args: TestArgs) -> anyhow::Result<()> {
    println!("\n  🧪 Testing provider: {}...\n", args.name.bold());

    let client = agentoven_core::AgentOvenClient::from_env()?;
    let result = client
        .test_provider(&args.name)
        .await
        .map_err(|e| refs::failed("The provider test", e))?;
    // The control plane answers `healthy`, `latency_ms`, `model` and `error`.
    if result["healthy"].as_bool() == Some(true) {
        println!("  {} Connection successful!", "✓".green().bold());
        if let Some(model) = result["model"].as_str().filter(|m| !m.is_empty()) {
            println!("  {} Model: {}", "→".dimmed(), model.cyan());
        }
        if let Some(latency) = result["latency_ms"].as_i64() {
            println!("  {} Latency: {}ms", "→".dimmed(), latency);
        }
        Ok(())
    } else {
        let err = result["error"].as_str().unwrap_or("unknown error");
        println!("  {} Test failed: {}", "✗".red().bold(), err);
        anyhow::bail!("provider '{}' is not healthy", args.name)
    }
}

async fn discover(args: DiscoverArgs) -> anyhow::Result<()> {
    println!("\n  🔍 Discovering models from: {}...\n", args.name.bold());

    let client = agentoven_core::AgentOvenClient::from_env()?;
    let result = client
        .discover_provider(&args.name)
        .await
        .map_err(|e| refs::failed("Discovering models", e))?;
    // The control plane answers `{provider, discovered: [{id, owned_by, ...}], count}`.
    let models = result["discovered"].as_array().cloned().unwrap_or_default();
    if models.is_empty() {
        println!("  (no models discovered)");
        return Ok(());
    }
    println!("  {:<40} {}", "MODEL ID".bold(), "OWNED BY".bold());
    println!("  {}", "─".repeat(56).dimmed());
    for m in &models {
        println!(
            "  {:<40} {}",
            m["id"].as_str().unwrap_or("-"),
            m["owned_by"].as_str().unwrap_or("-")
        );
    }
    println!("\n  {} {} model(s) found", "→".dimmed(), models.len());
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn the_body_is_the_shape_the_control_plane_reads() {
        // A top-level api_key, base_url or default_model is ignored by the control plane: the provider was
        // created with no key, no endpoint and no models, and the command said it was added.
        let body = provider_body(
            Some("sk-1"),
            Some("https://api.example.com"),
            Some(vec!["gpt-4o".into()]),
        );
        assert_eq!(
            body,
            json!({"config": {"api_key": "sk-1"}, "endpoint": "https://api.example.com", "models": ["gpt-4o"]})
        );
        assert_eq!(provider_body(None, Some(""), None), json!({}));
    }

    #[test]
    fn the_model_named_leads_and_the_others_stay() {
        let have = vec!["a".to_string(), "b".to_string()];
        assert_eq!(with_first("b", &have), vec!["b", "a"]);
        assert_eq!(with_first("c", &have), vec!["c", "a", "b"]);
    }

    #[test]
    fn the_listing_reads_models_and_the_last_test() {
        let p = json!({"models": ["x", "y"], "last_test_healthy": false});
        assert_eq!(models_text(&p), "x, y");
        assert!(last_test(&p).contains("failed"));
        assert_eq!(last_test(&json!({})), "-");
    }
}
