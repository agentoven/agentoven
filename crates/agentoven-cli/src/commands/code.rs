//! `agentoven deploy`, `agentoven code` and `agentoven vars` — an agent's code versions and variables
//! (ADR-0064 parts 4 and 6).
//!
//! Deploy makes a version, not a running process: the folder (or a public repository at a branch, resolved to a
//! commit) is stored under the digest of its content, and new runs use the current version.

use clap::{Args, Subcommand};
use colored::Colorize;
use std::collections::BTreeMap;
use std::path::PathBuf;
use std::process::Command;

#[derive(Args)]
pub struct DeployArgs {
    /// The agent the code belongs to.
    pub agent: String,
    /// The folder to deploy (default: the current folder). Ignored with --git.
    #[arg(default_value = ".")]
    pub dir: PathBuf,
    /// Deploy a public https repository instead of a folder.
    #[arg(long)]
    pub git: Option<String>,
    /// The branch, tag or commit to deploy with --git (default: the repository's default branch).
    #[arg(long = "ref", default_value = "")]
    pub git_ref: String,
    /// Make the new version current at once (new runs use it).
    #[arg(long)]
    pub activate: bool,
}

#[derive(Subcommand)]
pub enum CodeCommands {
    /// List an agent's code versions.
    List { agent: String },
    /// Make a version the one new runs use.
    Activate {
        agent: String,
        #[arg(value_name = "NUMBER")]
        number: u64,
    },
    /// Delete a version (not the current one, nor one a run waits on).
    Delete {
        agent: String,
        #[arg(value_name = "NUMBER")]
        number: u64,
    },
}

#[derive(Subcommand)]
pub enum VarsCommands {
    /// List an agent's variables.
    List { agent: String },
    /// Set variables: NAME=value ...
    Set {
        agent: String,
        #[arg(required = true)]
        pairs: Vec<String>,
    },
    /// Remove variables by name.
    Unset {
        agent: String,
        #[arg(required = true)]
        names: Vec<String>,
    },
}

/// Pack a folder as a gzip-compressed tar archive with the system's `tar`, leaving out version-control data.
fn pack(dir: &PathBuf) -> anyhow::Result<Vec<u8>> {
    if !dir.is_dir() {
        anyhow::bail!("{} is not a folder", dir.display());
    }
    let out = Command::new("tar")
        // macOS tar otherwise adds ._ resource-fork files, which would change the version's digest
        .env("COPYFILE_DISABLE", "1")
        .arg("--exclude=.git")
        .arg("--exclude=__pycache__")
        .arg("--exclude=.venv")
        .arg("--exclude=.DS_Store")
        .arg("-czf")
        .arg("-")
        .arg("-C")
        .arg(dir)
        .arg(".")
        .output()
        .map_err(|e| anyhow::anyhow!("could not run tar to pack the folder: {e}"))?;
    if !out.status.success() {
        anyhow::bail!(
            "tar could not pack {}: {}",
            dir.display(),
            String::from_utf8_lossy(&out.stderr).trim()
        );
    }
    Ok(out.stdout)
}

pub async fn deploy(args: DeployArgs) -> anyhow::Result<()> {
    let client = agentoven_core::AgentOvenClient::from_env()?;
    let reply = match &args.git {
        Some(url) => {
            println!(
                "\n  📦 Deploying {} at {} for {}",
                url.bold(),
                if args.git_ref.is_empty() {
                    "its default branch"
                } else {
                    args.git_ref.as_str()
                },
                args.agent.bold()
            );
            client
                .deploy_code_from_git(&args.agent, url, &args.git_ref)
                .await?
        }
        None => {
            let archive = pack(&args.dir)?;
            println!(
                "\n  📦 Deploying {} ({} KiB) for {}",
                args.dir.display(),
                archive.len() / 1024,
                args.agent.bold()
            );
            client.upload_code(&args.agent, archive).await?
        }
    };
    let v = &reply["version"];
    let number = v["number"].as_u64().unwrap_or(0);
    if reply["created"].as_bool() == Some(false) {
        println!(
            "  {} Same code as version {}; nothing new was stored.",
            "→".dimmed(),
            number
        );
    } else {
        println!(
            "  {} Version {} stored ({})",
            "✓".green().bold(),
            number,
            v["digest"].as_str().unwrap_or("").dimmed()
        );
    }
    if let Some(commit) = v["commit"].as_str() {
        println!("  {} commit {}", "→".dimmed(), commit);
    }
    let missing: Vec<&str> = reply["missing_variables"]
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(|m| m.as_str())
        .collect();
    if !missing.is_empty() {
        println!(
            "  {} Required variables with no value: {} (agentoven vars set {} NAME=value)",
            "⚠".yellow(),
            missing.join(", "),
            args.agent
        );
    }
    if args.activate {
        client.activate_code_version(&args.agent, number).await?;
        println!("  {} Version {} is current", "✓".green().bold(), number);
    }
    println!();
    Ok(())
}

pub async fn execute_code(cmd: CodeCommands) -> anyhow::Result<()> {
    let client = agentoven_core::AgentOvenClient::from_env()?;
    match cmd {
        CodeCommands::List { agent } => {
            let out = client.list_code_versions(&agent).await?;
            println!("\n  📦 Code versions of {}:\n", agent.bold());
            let versions = out["versions"].as_array().cloned().unwrap_or_default();
            if versions.is_empty() {
                println!("  (none — use `agentoven deploy {agent} ./folder`)\n");
                return Ok(());
            }
            println!(
                "  {:<4} {:<8} {:<8} {:<12} {:<22} {}",
                "".bold(),
                "VERSION".bold(),
                "SOURCE".bold(),
                "WAITING RUNS".bold(),
                "CREATED".bold(),
                "DIGEST / COMMIT".bold()
            );
            for v in versions {
                let current = if v["current"].as_bool() == Some(true) {
                    "▶".green().to_string()
                } else {
                    " ".to_string()
                };
                let created = v["created_at"].as_str().unwrap_or("");
                let pause = match v["pause_safe"].as_bool() {
                    Some(false) => format!(" {}", "cannot pause safely".red()),
                    Some(true) => String::new(),
                    None => String::new(),
                };
                let origin = v["commit"]
                    .as_str()
                    .map(|c| {
                        format!(
                            "{} @ {}",
                            v["repo_url"].as_str().unwrap_or(""),
                            &c[..12.min(c.len())]
                        )
                    })
                    .unwrap_or_else(|| v["digest"].as_str().unwrap_or("").to_string());
                println!(
                    "  {:<4} v{:<7} {:<8} {:<12} {:<22} {}",
                    current,
                    v["number"].as_u64().unwrap_or(0),
                    v["source"].as_str().unwrap_or(""),
                    v["runs_waiting"].as_u64().unwrap_or(0),
                    &created[..19.min(created.len())],
                    format!("{}{}", origin.dimmed(), pause)
                );
            }
            println!();
        }
        CodeCommands::Activate { agent, number } => {
            client.activate_code_version(&agent, number).await?;
            println!(
                "\n  {} Version {} of {} is current; new runs use it.\n",
                "✓".green().bold(),
                number,
                agent.bold()
            );
        }
        CodeCommands::Delete { agent, number } => {
            client.delete_code_version(&agent, number).await?;
            println!(
                "\n  {} Version {} of {} deleted.\n",
                "✓".green().bold(),
                number,
                agent.bold()
            );
        }
    }
    Ok(())
}

pub async fn execute_vars(cmd: VarsCommands) -> anyhow::Result<()> {
    let client = agentoven_core::AgentOvenClient::from_env()?;
    match cmd {
        VarsCommands::List { agent } => {
            let vars = client.get_variables(&agent).await?;
            println!("\n  🔧 Variables of {}:\n", agent.bold());
            if vars.is_empty() {
                println!("  (none)");
            }
            for (k, v) in vars {
                println!("  {} = {}", k.bold(), v);
            }
            println!();
        }
        VarsCommands::Set { agent, pairs } => {
            let mut vars: BTreeMap<String, String> = client.get_variables(&agent).await?;
            for p in pairs {
                let (k, v) = p
                    .split_once('=')
                    .ok_or_else(|| anyhow::anyhow!("{p}: give NAME=value"))?;
                vars.insert(k.to_string(), v.to_string());
            }
            let warnings = client.set_variables(&agent, &vars).await?;
            for w in &warnings {
                println!("  {} {}", "⚠".yellow(), w);
            }
            println!(
                "\n  {} Variables of {} saved.\n",
                "✓".green().bold(),
                agent.bold()
            );
        }
        VarsCommands::Unset { agent, names } => {
            let mut vars: BTreeMap<String, String> = client.get_variables(&agent).await?;
            for n in names {
                vars.remove(&n);
            }
            let warnings = client.set_variables(&agent, &vars).await?;
            for w in &warnings {
                println!("  {} {}", "⚠".yellow(), w);
            }
            println!(
                "\n  {} Variables of {} saved.\n",
                "✓".green().bold(),
                agent.bold()
            );
        }
    }
    Ok(())
}
