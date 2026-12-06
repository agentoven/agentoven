//! `agentoven tool` — manage MCP tools.

use agentoven_core::AgentOvenClient;
use clap::{Args, Subcommand};
use colored::Colorize;
use serde_json::{json, Value};

use super::packs::{pairs, print_install};
use super::refs;
use super::signing::clip;

#[derive(Subcommand)]
pub enum ToolCommands {
    /// List all registered MCP tools.
    List,
    /// Add a new MCP tool.
    Add(AddArgs),
    /// Get details of a specific tool.
    Get(GetArgs),
    /// Update a tool's configuration.
    Update(UpdateArgs),
    /// Remove a tool.
    Remove(RemoveArgs),
    /// Import an OpenAPI 3 document as governed tools, one per operation (Pro, ADR-0048).
    ImportOpenapi(ImportOpenapiArgs),
}

#[derive(Args)]
pub struct ImportOpenapiArgs {
    /// Name the import. It prefixes the tool names (`<name>_<operationId>`).
    pub name: String,
    /// The document: a path to a JSON or YAML file, or an http(s) URL the server fetches
    /// (subject to the kitchen's egress allowlist).
    #[arg(long)]
    pub spec: String,
    /// Pin the API's address (default: the document's first server).
    #[arg(long)]
    pub base_url: Option<String>,
    /// How the API is authenticated: none, bearer, header, query, basic or oauth2_client_credentials
    /// (default: what the document says).
    #[arg(long)]
    pub auth: Option<String>,
    /// The header or query parameter name, for --auth header or query.
    #[arg(long)]
    pub auth_name: Option<String>,
    /// The token endpoint, for --auth oauth2_client_credentials.
    #[arg(long)]
    pub token_url: Option<String>,
    /// Scopes, space separated, for --auth oauth2_client_credentials.
    #[arg(long)]
    pub scopes: Option<String>,
    /// Import this operation id (repeatable). Without any, every read (GET) operation is imported;
    /// a write is imported only when named, and waits for approval.
    #[arg(long = "operation", short = 'o')]
    pub operation: Vec<String>,
    /// Bind a secret role to a reference: role=vault://name (repeatable). Roles: token (bearer),
    /// value (header or query), username and password (basic), client_id and client_secret (oauth2).
    #[arg(long = "secret", value_name = "ROLE=REF")]
    pub secret: Vec<String>,
    /// Import over an existing import of the same name (an upgrade with a new document).
    #[arg(long)]
    pub replace: bool,
    /// Only list the document's operations and what would be imported; install nothing.
    #[arg(long)]
    pub preview: bool,
}

#[derive(Args)]
pub struct AddArgs {
    /// Tool name.
    pub name: String,
    /// Tool description.
    #[arg(long, short)]
    pub description: Option<String>,
    /// Where the tool is called: the URL that answers MCP `tools/call` (http and sse), or the command
    /// to run (stdio).
    #[arg(long)]
    pub endpoint: Option<String>,
    /// How the tool is called: http (default), sse or stdio.
    #[arg(long, value_parser = ["http", "sse", "stdio"])]
    pub transport: Option<String>,
    /// Input schema as a JSON string.
    #[arg(long, conflicts_with = "schema_file")]
    pub schema: Option<String>,
    /// Input schema from a JSON file.
    #[arg(long)]
    pub schema_file: Option<String>,
    /// Register the tool switched off.
    #[arg(long)]
    pub disabled: bool,
}

#[derive(Args)]
pub struct GetArgs {
    /// Tool name.
    pub name: String,
}

#[derive(Args)]
pub struct UpdateArgs {
    /// Tool name.
    pub name: String,
    /// New description.
    #[arg(long, short)]
    pub description: Option<String>,
    /// New endpoint (a URL for http and sse, a command for stdio).
    #[arg(long)]
    pub endpoint: Option<String>,
    /// New transport: http, sse or stdio.
    #[arg(long, value_parser = ["http", "sse", "stdio"])]
    pub transport: Option<String>,
    /// New input schema as a JSON string.
    #[arg(long, conflicts_with = "schema_file")]
    pub schema: Option<String>,
    /// New input schema from a JSON file.
    #[arg(long)]
    pub schema_file: Option<String>,
    /// Switch the tool on.
    #[arg(long, conflicts_with = "disable")]
    pub enable: bool,
    /// Switch the tool off.
    #[arg(long)]
    pub disable: bool,
}

#[derive(Args)]
pub struct RemoveArgs {
    /// Tool name.
    pub name: String,
    /// Skip confirmation.
    #[arg(long)]
    pub force: bool,
}

pub async fn execute(cmd: ToolCommands, client: AgentOvenClient) -> anyhow::Result<()> {
    match cmd {
        ToolCommands::List => list(&client).await,
        ToolCommands::Add(args) => add(args, &client).await,
        ToolCommands::Get(args) => get(args, &client).await,
        ToolCommands::Update(args) => update(args, &client).await,
        ToolCommands::Remove(args) => remove(args, &client).await,
        ToolCommands::ImportOpenapi(args) => import_openapi(args, &client).await,
    }
}

/// The document's source as the API takes it: a URL stays a URL, a file is read and sent as text.
fn spec_source(spec: &str) -> anyhow::Result<Value> {
    if spec.starts_with("http://") || spec.starts_with("https://") {
        return Ok(json!({ "url": spec }));
    }
    let text =
        std::fs::read_to_string(spec).map_err(|e| anyhow::anyhow!("cannot read {spec}: {e}"))?;
    Ok(json!({ "spec": text }))
}

async fn import_openapi(args: ImportOpenapiArgs, client: &AgentOvenClient) -> anyhow::Result<()> {
    let source = spec_source(&args.spec)?;
    if args.preview {
        let v = client.preview_openapi(&source).await?;
        println!(
            "\n  {} v{}  ({} operations)",
            v["title"].as_str().unwrap_or("-").bold(),
            v["version"].as_str().unwrap_or("-"),
            v["operations"].as_array().map_or(0, |a| a.len())
        );
        println!(
            "  servers: {}   suggested auth: {}\n",
            v["servers"]
                .as_array()
                .map(|a| a
                    .iter()
                    .filter_map(|s| s.as_str())
                    .collect::<Vec<_>>()
                    .join(", "))
                .unwrap_or_default(),
            v["auth"]["type"].as_str().unwrap_or("none")
        );
        for op in v["operations"].as_array().cloned().unwrap_or_default() {
            let note = op["unsupported"]
                .as_str()
                .map(|u| format!("not importable: {u}"))
                .unwrap_or_default();
            println!(
                "  {:<34} {:<7} {:<6} {} {}",
                clip(op["id"].as_str().unwrap_or(""), 34),
                op["method"].as_str().unwrap_or(""),
                op["access"].as_str().unwrap_or(""),
                clip(op["path"].as_str().unwrap_or(""), 40),
                note.dimmed()
            );
        }
        return Ok(());
    }

    let mut body = source;
    body["name"] = json!(args.name);
    body["replace"] = json!(args.replace);
    if let Some(b) = args.base_url {
        body["base_url"] = json!(b);
    }
    if let Some(t) = args.auth {
        let mut auth = json!({ "type": t });
        if let Some(n) = args.auth_name {
            auth["name"] = json!(n);
        }
        if let Some(u) = args.token_url {
            auth["token_url"] = json!(u);
        }
        if let Some(sc) = args.scopes {
            auth["scopes"] = json!(sc);
        }
        body["auth"] = auth;
    }
    if !args.operation.is_empty() {
        body["operations"] = json!(args.operation);
    }
    let secrets = pairs(&args.secret, "--secret")?;
    if !secrets.is_empty() {
        body["secrets"] = Value::Object(secrets);
    }
    println!();
    print_install(&client.import_openapi(&body).await?);
    Ok(())
}

async fn list(client: &AgentOvenClient) -> anyhow::Result<()> {
    println!("\n  🔧 MCP Tools:\n");

    match client.list_tools().await {
        Ok(tools) => {
            if tools.is_empty() {
                println!("  (no tools registered — use `agentoven tool add`)");
            } else {
                println!(
                    "  {:<24} {:<40} {:<20}",
                    "NAME".bold(),
                    "DESCRIPTION".bold(),
                    "UPDATED".bold()
                );
                println!("  {}", "─".repeat(84).dimmed());
                for t in &tools {
                    let name = t["name"].as_str().unwrap_or("-");
                    let desc = t["description"].as_str().unwrap_or("-");
                    let desc_trunc = if desc.len() > 38 { &desc[..38] } else { desc };
                    let updated = t["updated_at"].as_str().unwrap_or("-");
                    let updated_short = if updated.len() > 16 {
                        &updated[..16]
                    } else {
                        updated
                    };
                    println!("  {:<24} {:<40} {:<20}", name, desc_trunc, updated_short);
                }
                println!("\n  {} {} tool(s)", "→".dimmed(), tools.len());
            }
        }
        Err(e) => {
            println!(
                "  {} Could not reach control plane: {}",
                "⚠".yellow().bold(),
                e.to_string().dimmed()
            );
        }
    }
    Ok(())
}

/// The input schema from `--schema` or `--schema-file`: a JSON object.
fn read_schema(inline: Option<&str>, file: Option<&str>) -> anyhow::Result<Option<Value>> {
    let (text, from) = match (inline, file) {
        (Some(s), _) => (s.to_string(), "--schema".to_string()),
        (None, Some(path)) => (
            std::fs::read_to_string(path)
                .map_err(|e| anyhow::anyhow!("cannot read {path}: {e}"))?,
            path.to_string(),
        ),
        (None, None) => return Ok(None),
    };
    let schema: Value =
        serde_json::from_str(&text).map_err(|e| anyhow::anyhow!("{from} is not JSON: {e}"))?;
    if !schema.is_object() {
        anyhow::bail!("{from} must be a JSON object (a JSON Schema)");
    }
    Ok(Some(schema))
}

/// The body `POST /api/v1/tools` takes for `tool add`. The schema goes in `schema`, the field the
/// control plane reads (it ignores any other name).
fn add_body(args: &AddArgs) -> anyhow::Result<Value> {
    let mut body = json!({ "name": args.name });
    if let Some(desc) = &args.description {
        body["description"] = json!(desc);
    }
    if let Some(e) = &args.endpoint {
        body["endpoint"] = json!(e);
    }
    if let Some(t) = &args.transport {
        body["transport"] = json!(t);
    }
    if let Some(s) = read_schema(args.schema.as_deref(), args.schema_file.as_deref())? {
        body["schema"] = s;
    }
    if args.disabled {
        body["enabled"] = json!(false);
    }
    Ok(body)
}

/// The body `PUT /api/v1/tools/{name}` takes for `tool update`: only what was given changes.
fn update_body(args: &UpdateArgs) -> anyhow::Result<Value> {
    let mut body = json!({});
    if let Some(desc) = &args.description {
        body["description"] = json!(desc);
    }
    if let Some(e) = &args.endpoint {
        body["endpoint"] = json!(e);
    }
    if let Some(t) = &args.transport {
        body["transport"] = json!(t);
    }
    if let Some(s) = read_schema(args.schema.as_deref(), args.schema_file.as_deref())? {
        body["schema"] = s;
    }
    if args.enable || args.disable {
        body["enabled"] = json!(args.enable);
    }
    if body.as_object().is_some_and(|o| o.is_empty()) {
        anyhow::bail!("nothing to update: give --description, --endpoint, --transport, --schema, --schema-file, --enable or --disable");
    }
    Ok(body)
}

async fn add(args: AddArgs, client: &AgentOvenClient) -> anyhow::Result<()> {
    println!("\n  🔧 Adding tool: {}\n", args.name.bold());
    let body = add_body(&args)?;
    let tool = client
        .add_tool(body)
        .await
        .map_err(|e| refs::failed("Adding the tool", e))?;
    println!("  {} Tool '{}' added!", "✓".green().bold(), args.name);
    if tool["endpoint"].as_str().unwrap_or("").is_empty() {
        println!(
            "  {} It has no endpoint, so agents cannot call it yet: `agentoven tool update {} --endpoint <url>`.",
            "→".dimmed(),
            args.name
        );
    }
    Ok(())
}

async fn get(args: GetArgs, client: &AgentOvenClient) -> anyhow::Result<()> {
    println!("\n  🔧 Tool: {}\n", args.name.bold());
    let t = client
        .get_tool(&args.name)
        .await
        .map_err(|e| refs::failed("Reading the tool", e))?;
    let field = |k: &str| match &t[k] {
        Value::String(s) if !s.is_empty() => s.clone(),
        Value::Bool(b) => b.to_string(),
        _ => "-".to_string(),
    };
    for (label, key) in [
        ("Name:", "name"),
        ("Description:", "description"),
        ("Endpoint:", "endpoint"),
        ("Transport:", "transport"),
        ("Enabled:", "enabled"),
        ("Updated:", "updated_at"),
    ] {
        println!("  {:<16} {}", label.bold(), field(key));
    }
    if let Some(schema) = t.get("schema").filter(|s| !s.is_null()) {
        println!("\n  {}:", "Input Schema".bold());
        println!("  {}", serde_json::to_string_pretty(schema)?.dimmed());
    }
    Ok(())
}

async fn update(args: UpdateArgs, client: &AgentOvenClient) -> anyhow::Result<()> {
    println!("\n  🔧 Updating tool: {}\n", args.name.bold());
    let body = update_body(&args)?;
    client
        .update_tool(&args.name, body)
        .await
        .map_err(|e| refs::failed("Updating the tool", e))?;
    println!("  {} Tool '{}' updated.", "✓".green().bold(), args.name);
    Ok(())
}

async fn remove(args: RemoveArgs, client: &AgentOvenClient) -> anyhow::Result<()> {
    if !args.force {
        let confirm = dialoguer::Confirm::new()
            .with_prompt(format!("  Remove tool '{}'?", args.name))
            .default(false)
            .interact()?;
        if !confirm {
            println!("  {} Cancelled.", "→".dimmed());
            return Ok(());
        }
    }

    match client.delete_tool(&args.name).await {
        Ok(()) => println!("  {} Tool '{}' removed.", "✓".green().bold(), args.name),
        Err(e) => return Err(refs::failed("Removing the tool", e)),
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use clap::Parser;

    #[derive(Parser)]
    struct Cli {
        #[command(subcommand)]
        cmd: ToolCommands,
    }

    fn parse(args: &[&str]) -> ToolCommands {
        Cli::try_parse_from(std::iter::once("tool").chain(args.iter().copied()))
            .unwrap()
            .cmd
    }

    #[test]
    fn add_sends_the_endpoint_transport_and_schema_where_the_server_reads_them() {
        let ToolCommands::Add(a) = parse(&[
            "add",
            "issue_refund",
            "--endpoint",
            "http://127.0.0.1:9/rpc",
            "--transport",
            "http",
            "--schema",
            r#"{"type":"object","properties":{"order":{"type":"string"}}}"#,
            "-d",
            "Refund an order",
        ]) else {
            panic!("not add")
        };
        let body = add_body(&a).unwrap();
        assert_eq!(body["endpoint"], "http://127.0.0.1:9/rpc");
        assert_eq!(body["transport"], "http");
        assert_eq!(body["schema"]["properties"]["order"]["type"], "string");
        assert!(
            body.get("input_schema").is_none(),
            "the server has no input_schema field"
        );
        assert!(
            body.get("enabled").is_none(),
            "registered switched on unless --disabled"
        );
    }

    #[test]
    fn add_refuses_a_schema_that_is_not_an_object_and_an_unknown_transport() {
        let ToolCommands::Add(a) = parse(&["add", "t", "--schema", "[1]"]) else {
            panic!()
        };
        assert!(add_body(&a).is_err());
        assert!(Cli::try_parse_from(["tool", "add", "t", "--transport", "grpc"]).is_err());
        assert!(
            Cli::try_parse_from(["tool", "add", "t", "--schema", "{}", "--schema-file", "x"])
                .is_err()
        );
    }

    #[test]
    fn update_sends_only_what_was_given_and_enable_disable_as_enabled() {
        let ToolCommands::Update(u) =
            parse(&["update", "t", "--endpoint", "http://h/rpc", "--disable"])
        else {
            panic!()
        };
        assert_eq!(
            update_body(&u).unwrap(),
            json!({"endpoint": "http://h/rpc", "enabled": false})
        );
        let ToolCommands::Update(u) = parse(&["update", "t", "--enable"]) else {
            panic!()
        };
        assert_eq!(update_body(&u).unwrap(), json!({"enabled": true}));
        let ToolCommands::Update(u) = parse(&["update", "t"]) else {
            panic!()
        };
        assert!(
            update_body(&u).is_err(),
            "an update with nothing in it is refused"
        );
        assert!(Cli::try_parse_from(["tool", "update", "t", "--enable", "--disable"]).is_err());
    }
}
