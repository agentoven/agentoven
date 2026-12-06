//! Using agents from the command line (ADR-0045): `connect`, `agent run`, `run status|wait|approvals`, and the
//! deciding half of `approvals`. It is the same connection API the SDKs offer, with its approvals and
//! signatures, so what a script can do here an application can do too.

use std::io::Write;
use std::time::Duration;

use agentoven_core::{
    AgentOvenClient, AgentOvenConfig, Approval, ApprovalFilter, Connection, Run, RunOptions,
    SignMethod, SignPrompt, SignatureRequired,
};
use clap::{Args, Subcommand};
use colored::Colorize;
use serde_json::{json, Value};

use super::signing::{clip, password_from};

const PASSWORD_ENV: &str = "AGENTOVEN_SIGNING_PASSWORD";

// ── connect ──────────────────────────────────────────────────

#[derive(Args)]
pub struct ConnectArgs {
    /// The control plane's address, for example https://agents.example.com. It may end in ?kitchen=NAME.
    /// Pass a key with --api-key (or a signed-in person's token with --token), never in the address.
    pub server: String,
    /// A signed-in person's token. Only a person can sign decisions.
    #[arg(long, env = "AGENTOVEN_TOKEN", hide_env_values = true)]
    pub token: Option<String>,
}

/// The saved profile after `connect`. A credential saved for one server is never carried to another.
pub fn apply_profile(
    mut cfg: AgentOvenConfig,
    server: &str,
    api_key: Option<&str>,
    token: Option<&str>,
    kitchen: Option<&str>,
) -> anyhow::Result<(AgentOvenConfig, bool)> {
    // The SDK's rules for a connection URL: http(s), no credential, nothing but ?kitchen=.
    let mut probe = agentoven_core::connect(server);
    if let Some(k) = kitchen {
        probe = probe.kitchen(k);
    }
    probe.open()?;
    let mut url = reqwest_url(server)?;
    let from_url = url
        .query_pairs()
        .find(|(k, _)| k == "kitchen")
        .map(|(_, v)| v.into_owned());
    url.set_query(None);
    let moved = reqwest_url(&cfg.url)
        .map(|old| old.origin() != url.origin())
        .unwrap_or(true);
    let mut dropped = false;
    if moved {
        dropped = cfg.api_key.is_some() || cfg.token.is_some();
        cfg.api_key = None;
        cfg.token = None;
        cfg.token_expires_at = None;
        cfg.kitchen = None;
        cfg.edition = None;
    }
    cfg.url = url.as_str().trim_end_matches('/').to_string();
    if let Some(k) = kitchen.map(String::from).or(from_url) {
        cfg.kitchen = Some(k);
    }
    if let Some(t) = token {
        cfg.token = Some(t.to_string());
        cfg.api_key = None;
        dropped = false;
    } else if let Some(k) = api_key {
        cfg.api_key = Some(k.to_string());
        cfg.token = None;
        dropped = false;
    }
    Ok((cfg, dropped))
}

fn reqwest_url(s: &str) -> anyhow::Result<url::Url> {
    Ok(url::Url::parse(s)?)
}

pub async fn connect(
    args: ConnectArgs,
    api_key: Option<String>,
    kitchen: Option<String>,
) -> anyhow::Result<()> {
    // The file alone: what the environment sets must not be written into it.
    let saved = AgentOvenConfig::load_from_file().unwrap_or_default();
    let (cfg, dropped) = apply_profile(
        saved,
        &args.server,
        api_key.as_deref(),
        args.token.as_deref(),
        kitchen.as_deref(),
    )?;
    let client = AgentOvenClient::from_config(&cfg)?;
    let info = client.server_info().await;
    cfg.save()?;
    println!(
        "\n  {} Connected to {} (kitchen {})",
        "✓".green().bold(),
        cfg.url.cyan(),
        cfg.kitchen.as_deref().unwrap_or("default")
    );
    match info {
        Ok(v) => println!(
            "  {} {} {}",
            "→".dimmed(),
            v["edition"].as_str().unwrap_or("community"),
            v["version"].as_str().unwrap_or("")
        ),
        Err(e) => println!(
            "  {} Saved, but the server could not be asked about itself: {e}",
            "⚠".yellow().bold()
        ),
    }
    if dropped {
        println!(
            "  {} This is a different server, so the saved key was removed. Pass --api-key or --token.",
            "⚠".yellow().bold()
        );
    }
    println!();
    Ok(())
}

// ── runs ─────────────────────────────────────────────────────

#[derive(Args)]
pub struct AgentRunArgs {
    /// Agent name.
    pub name: String,
    /// The message to send.
    pub input: String,
    /// Continue this session (see `agentoven session open`).
    #[arg(long)]
    pub session: Option<String>,
    /// Print the answer as it is written.
    #[arg(long)]
    pub follow: bool,
    /// If the run pauses for a person, wait this many seconds for the decision.
    #[arg(long, value_name = "SECONDS")]
    pub wait: Option<u64>,
}

#[derive(Subcommand)]
pub enum RunCommands {
    /// Where a run stands, what it waits for and, once finished, what it answered.
    Status(RunIdArgs),
    /// Block until the run finishes, or pauses on something new.
    Wait(WaitArgs),
    /// What this run is waiting for.
    Approvals(RunIdArgs),
}

#[derive(Args)]
pub struct RunIdArgs {
    /// The run id (an agent run or a recipe run).
    pub run_id: String,
}

#[derive(Args)]
pub struct WaitArgs {
    /// The run id.
    pub run_id: String,
    /// Give up after this many seconds.
    #[arg(long)]
    pub timeout: Option<u64>,
}

fn approval_json(a: &Approval) -> Value {
    a.raw.clone()
}

pub fn run_json(run: &Run) -> Value {
    json!({"id": run.id, "status": run.status, "agent": run.agent, "session_id": run.session_id,
        "output": run.output, "error": run.error, "pending": run.pending.iter().map(approval_json).collect::<Vec<_>>()})
}

fn calls_line(a: &Approval) -> String {
    a.tool_calls()
        .iter()
        .map(|c| format!("{} {}", c["name"].as_str().unwrap_or("?"), c["arguments"]))
        .collect::<Vec<_>>()
        .join("; ")
}

/// `answer_shown` leaves the answer out, for a caller that already printed it as it was written.
pub fn render_run(run: &Run, answer_shown: bool) -> String {
    let mut out = format!("\n  {} {}", "Run".bold(), run.id);
    out.push_str(&format!("  [{}]\n", run.status.bold()));
    if !run.session_id.is_empty() {
        out.push_str(&format!("  session {}\n", run.session_id));
    }
    if run.completed() && !answer_shown {
        out.push_str(&format!("\n  {}\n", run.text().replace('\n', "\n  ")));
    }
    if !run.error.is_empty() {
        out.push_str(&format!("  {} {}\n", "✗".red().bold(), run.error));
    }
    if run.content_withheld {
        out.push_str("  (your role may not read what this run said)\n");
    }
    if run.result_blocked {
        out.push_str("  (the answer was withheld by output guardrails)\n");
    }
    if !run.pending.is_empty() {
        out.push_str("\n  Waiting for a person:\n");
        for a in &run.pending {
            out.push_str(&format!(
                "   • {}  {}\n     {}\n",
                a.id.bold(),
                a.gate,
                a.title
            ));
            let calls = calls_line(a);
            if !calls.is_empty() {
                out.push_str(&format!("     {}\n", clip(&calls, 200)));
            }
        }
        let first = &run.pending[0];
        let sign = if first.signature_required {
            " --sign"
        } else {
            ""
        };
        out.push_str(&format!(
            "\n  Decide with: agentoven approvals approve {}{sign}\n               agentoven approvals reject {} --reason \"…\"{sign}\n",
            first.id, first.id
        ));
    }
    out
}

fn print_run(run: &Run, as_json: bool) {
    show_run(run, as_json, false);
}

fn show_run(run: &Run, as_json: bool, answer_shown: bool) {
    if as_json {
        println!(
            "{}",
            serde_json::to_string_pretty(&run_json(run)).unwrap_or_default()
        );
    } else {
        println!("{}", render_run(run, answer_shown));
    }
}

pub async fn agent_run(
    args: AgentRunArgs,
    client: AgentOvenClient,
    as_json: bool,
) -> anyhow::Result<()> {
    let conn = Connection::from_client(client);
    let agent = conn.agent(&args.name);
    let mut printed = false;
    let options = RunOptions {
        session_id: args.session.clone(),
        ..Default::default()
    };
    let mut run = if args.follow {
        let mut stream = agent.stream(&args.input, options).await?;
        while let Some(event) = stream.next().await? {
            match event.kind.as_str() {
                "token" if !as_json => {
                    print!("{}", event.content);
                    std::io::stdout().flush()?;
                    printed = true;
                }
                "tool_call_start" if !as_json => {
                    eprintln!("  → {}", event.tool_call["name"].as_str().unwrap_or("tool"));
                }
                "approval_needed" if !as_json => {
                    for a in &event.approvals {
                        eprintln!(
                            "\n  ⏸  {} — agentoven approvals approve {}{}",
                            a.title,
                            a.id,
                            if a.signature_required { " --sign" } else { "" }
                        );
                    }
                }
                _ => {}
            }
        }
        if printed {
            println!();
        }
        stream.run
    } else {
        agent.run_with(&args.input, options).await?
    };
    if let (Some(seconds), true) = (args.wait, run.paused()) {
        eprintln!("  waiting up to {seconds}s for a decision…");
        if let Err(e) = run.wait(Some(Duration::from_secs(seconds))).await {
            // Nobody decided in time: that is not a failure of the run. Anything else is.
            if !run.paused() {
                return Err(e);
            }
            eprintln!("  nobody decided yet");
        }
        printed = false;
    }
    show_run(&run, as_json, printed);
    Ok(())
}

pub async fn execute(
    cmd: RunCommands,
    client: AgentOvenClient,
    as_json: bool,
) -> anyhow::Result<()> {
    let conn = Connection::from_client(client);
    match cmd {
        RunCommands::Status(a) => print_run(&conn.run(&a.run_id).await?, as_json),
        RunCommands::Wait(a) => {
            let mut run = conn.run(&a.run_id).await?;
            if !run.finished() {
                run.wait(a.timeout.map(Duration::from_secs)).await?;
            }
            print_run(&run, as_json);
        }
        RunCommands::Approvals(a) => {
            let found = conn.approvals(ApprovalFilter::run(a.run_id)).await?;
            print_approvals(&found, as_json);
        }
    }
    Ok(())
}

// ── approvals ────────────────────────────────────────────────

pub fn render_pending(approvals: &[Approval]) -> String {
    if approvals.is_empty() {
        return "\n  Nothing is waiting for a person.\n".to_string();
    }
    let mut out = format!(
        "\n  {:<40} {:<18} {:<16} {}\n",
        "ID", "GATE", "AGENT / RECIPE", "WHAT"
    );
    for a in approvals {
        let who = if a.agent.is_empty() {
            &a.recipe
        } else {
            &a.agent
        };
        let calls = calls_line(a);
        let what = if calls.is_empty() {
            a.title.clone()
        } else {
            calls
        };
        out.push_str(&format!(
            "  {:<40} {:<18} {:<16} {}{}\n",
            a.id,
            a.gate,
            clip(who, 16),
            clip(&what, 70),
            if a.signature_required {
                "  (signature)".dimmed().to_string()
            } else {
                String::new()
            }
        ));
    }
    out
}

pub fn print_approvals(approvals: &[Approval], as_json: bool) {
    if as_json {
        let items: Vec<Value> = approvals.iter().map(approval_json).collect();
        println!(
            "{}",
            serde_json::to_string_pretty(&items).unwrap_or_default()
        );
    } else {
        println!("{}", render_pending(approvals));
    }
}

/// The one waiting approval whose id is `id`, or starts with it.
pub async fn find_approval(conn: &Connection, id: &str) -> anyhow::Result<Approval> {
    let all = conn
        .approvals(ApprovalFilter {
            limit: Some(500),
            ..Default::default()
        })
        .await?;
    if let Some(exact) = all.iter().find(|a| a.id == id) {
        return Ok(exact.clone());
    }
    let matching: Vec<&Approval> = all.iter().filter(|a| a.id.starts_with(id)).collect();
    match matching.as_slice() {
        [one] => Ok((*one).clone()),
        [] => anyhow::bail!("nothing waiting has the id {id}: see `agentoven approvals list`"),
        many => anyhow::bail!(
            "{} waiting approvals start with {id}: give more of the id",
            many.len()
        ),
    }
}

pub fn render_approval(a: &Approval) -> String {
    let mut out = format!("\n  {}\n  {}  [{}]\n", a.title.bold(), a.id, a.gate);
    for (label, value) in [
        ("agent", &a.agent),
        ("recipe", &a.recipe),
        ("step", &a.step),
        ("run", &a.run_id),
        ("session", &a.session_id),
        ("requested", &a.requested_at),
        ("by", &a.requested_by),
    ] {
        if !value.is_empty() {
            out.push_str(&format!("  {label:<10} {value}\n"));
        }
    }
    if a.content_withheld {
        out.push_str("  (your role may not read what is being asked)\n");
    } else if !a.details.is_null() {
        let details = serde_json::to_string_pretty(&a.details).unwrap_or_default();
        out.push_str(&format!("\n  {}\n", details.replace('\n', "\n  ")));
    }
    if a.signature_required {
        out.push_str("\n  Deciding this needs a signature: add --sign.\n");
    }
    out
}

#[derive(Args, Clone, Default)]
pub struct DecideSignArgs {
    /// Sign the decision. A local account's password is read from AGENTOVEN_SIGNING_PASSWORD or asked for;
    /// an account that uses single sign-on gets a link to sign in the browser.
    #[arg(long)]
    pub sign: bool,
    /// Sign in the browser whatever the account, so no password is typed here. Implies --sign.
    #[arg(long)]
    pub browser: bool,
}

fn show_prompt(prompt: &SignPrompt, env_password: Option<String>) -> Option<String> {
    match prompt.method {
        SignMethod::Device => {
            eprintln!(
                "\n  To sign \"{}\", open:\n\n      {}\n\n  and check that the page shows the code {}. Waiting…\n",
                prompt.title,
                prompt.verification_url.cyan(),
                prompt.user_code.bold()
            );
            None
        }
        SignMethod::Password => {
            eprintln!("\n  Signing: {} ({})", prompt.title.bold(), prompt.meaning);
            let ask = || {
                use std::io::IsTerminal;
                anyhow::ensure!(
                    std::io::stdin().is_terminal(),
                    "set {PASSWORD_ENV}, run this in a terminal, or use --browser"
                );
                Ok(dialoguer::Password::new()
                    .with_prompt("  Password (to sign this decision)")
                    .interact()?)
            };
            match password_from(env_password, ask) {
                Ok(password) => Some(password),
                Err(e) => {
                    eprintln!("  {e}");
                    None
                }
            }
        }
    }
}

pub async fn decide(
    client: AgentOvenClient,
    id: &str,
    approved: bool,
    comment: Option<&str>,
    extend: Option<Value>,
    signing: DecideSignArgs,
    as_json: bool,
) -> anyhow::Result<()> {
    let conn = if signing.sign || signing.browser {
        Connection::from_client_signing(client, signing.browser, |prompt| {
            show_prompt(prompt, std::env::var(PASSWORD_ENV).ok())
        })
    } else {
        Connection::from_client(client)
    };
    let approval = find_approval(&conn, id).await?;
    let outcome = match (&extend, approved) {
        (Some(more), true) => approval.approve_extending(comment, more).await,
        (_, true) => approval.approve(comment).await,
        (_, false) => approval.reject(comment).await,
    };
    let run = match outcome {
        Ok(run) => run,
        Err(e) => {
            // The SDK's error names its own setting (on_sign); here the way to sign is a flag.
            if e.downcast_ref::<SignatureRequired>().is_some() && !(signing.sign || signing.browser)
            {
                return Err(anyhow::anyhow!(
                    "the decision was not applied: this server needs a signature. Add --sign (or --browser)"
                ));
            }
            return Err(e);
        }
    };
    if !as_json {
        println!(
            "\n  {} {}",
            "✓".green().bold(),
            if approved { "Approved." } else { "Rejected." }
        );
    }
    print_run(&run, as_json);
    Ok(())
}

/// Print each approval once as it appears, until interrupted or `timeout` passes.
pub async fn watch(
    client: AgentOvenClient,
    filter: ApprovalFilter,
    timeout: Option<Duration>,
    as_json: bool,
) -> anyhow::Result<()> {
    let conn = Connection::from_client(client);
    let deadline = timeout.map(|t| std::time::Instant::now() + t);
    let mut seen = std::collections::HashSet::new();
    if !as_json {
        eprintln!("  Watching for approvals. Ctrl-C to stop.");
    }
    loop {
        let current = conn.approvals(filter.clone()).await?;
        let fresh: Vec<Approval> = current
            .iter()
            .filter(|a| !seen.contains(&a.key()))
            .cloned()
            .collect();
        for a in &fresh {
            if as_json {
                println!("{}", a.raw);
            } else {
                println!("{}", render_pending(std::slice::from_ref(a)));
            }
        }
        seen = current.iter().map(Approval::key).collect();
        if deadline.is_some_and(|d| std::time::Instant::now() >= d) {
            return Ok(());
        }
        tokio::time::sleep(Duration::from_secs(2)).await;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn saved() -> AgentOvenConfig {
        AgentOvenConfig {
            url: "https://old.example.com".into(),
            api_key: Some("old-key".into()),
            kitchen: Some("finance".into()),
            ..Default::default()
        }
    }

    #[test]
    fn connect_never_carries_a_key_to_another_server() {
        let (cfg, dropped) = apply_profile(
            saved(),
            "https://new.example.com?kitchen=gxp",
            None,
            None,
            None,
        )
        .unwrap();
        assert!(dropped && cfg.api_key.is_none() && cfg.token.is_none());
        assert_eq!(
            (cfg.url.as_str(), cfg.kitchen.as_deref()),
            ("https://new.example.com", Some("gxp"))
        );
        // The same server keeps what it had.
        let (cfg, dropped) =
            apply_profile(saved(), "https://old.example.com/", None, None, None).unwrap();
        assert!(!dropped);
        assert_eq!(
            (cfg.api_key.as_deref(), cfg.kitchen.as_deref()),
            (Some("old-key"), Some("finance"))
        );
        // A new credential is saved, and a person's token replaces a key.
        let (cfg, dropped) = apply_profile(
            saved(),
            "https://new.example.com",
            None,
            Some("me"),
            Some("qa"),
        )
        .unwrap();
        assert!(!dropped && cfg.api_key.is_none());
        assert_eq!(
            (cfg.token.as_deref(), cfg.kitchen.as_deref()),
            (Some("me"), Some("qa"))
        );
        // A different port or scheme is a different server.
        assert!(
            apply_profile(saved(), "http://old.example.com", None, None, None)
                .unwrap()
                .1
        );
    }

    #[test]
    fn connect_refuses_a_credential_in_the_address() {
        for bad in [
            "https://u:p@h.example.com",
            "https://h.example.com?api_key=x",
            "h.example.com",
        ] {
            assert!(
                apply_profile(saved(), bad, None, None, None).is_err(),
                "{bad}"
            );
        }
    }
}
