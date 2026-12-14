# Changelog

All notable changes to AgentOven will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

---

## [Unreleased]

## [0.12.0] — 2026-12-14

Follows 0.10.1; version 0.11 is not used.

- **Open-source licences and an SBOM.** `make sbom` (`scripts/sbom/sbom.py`, Python standard library, no network) writes a CycloneDX 1.5 SBOM of what a release ships: the Go modules compiled into the server, the dashboard's npm packages, the CLI and Python SDK crates, and the OS packages of the published image. It also writes `THIRD-PARTY-LICENSES.txt` (the licence and NOTICE texts the components require, and where the source of the GPL packages in the image is published) and a report of licences it could not find and of copyleft licences. The dashboard shows it under **About > Open-source licences**, with downloads of the SBOM and the texts. 0.12.0: 400 components, every licence identified.
- **Fixed: building for Linux against `golang.org/x/sys` v0.49 failed** in the worker sandbox, whose Landlock struct changed field names between x/sys releases. The struct is declared in the package with the kernel's layout; what is passed to the kernel is unchanged.
- **Fixed: an agent's system prompt listed a tool's parameters in a different order on each call** (the map was read unordered), which defeated prompt caching and made runs of one agent see different prompts. They are sorted.
- **Fixed: Anthropic refused a request after a tool call with empty or unparsable arguments** (`tool_use.input: Field required`): the `input` field was dropped. It is always sent, `{}` when empty.
- **Fixed: with `AGENTOVEN_API_KEYS` set, every other bearer token was refused** as an invalid API key before the OIDC, dashboard and model-gateway providers could see it. An unknown bearer token now passes to them; an unknown `X-API-Key` is still refused.
- **Extension points for an edition's guardrails, inactive by default.** `contracts.ToolCallGuard` (installed with `Handlers.SetToolCallGuard`) is consulted before and after every tool call the executor runs; a refused call is not run and the agent sees the reason. `contracts.WithGuardrailsApplied` marks a model call made to judge text for a guardrail, so the kitchen's rules do not judge that call again. The community edition installs neither, and nothing changes without one.

- **Security: a caller of the API can no longer make the server run a command or read its settings.** Starting an agent's own `entrypoint`, or cloning its `repo_url`, is now off until the operator sets `AGENTOVEN_ALLOW_LOCAL_EXEC=true` (it was open to a caller with no credential when sign-in is not required). A local agent process starts with a short allowlist of the server's environment (`PATH`, `HOME`, locale, proxy and CA settings) plus what the control plane sets for that agent; `DATABASE_URL`, `AGENTOVEN_SA_SECRET`, `AGENTOVEN_SECRET_KEK` and the like are no longer inherited. Repository clones take `https` and `ssh` addresses only (no `file://`, paths, `git://`, `ext::` or option-like addresses), run with no git or ssh identity of the server's user, never prompt, and do not print a token written into the address. A pod no longer gets a one-year `CONTROL_PLANE_TOKEN` (another agent's process could use it to approve a paused call); delegation and tool calls use the per-call broker token. A framework runtime with no `entrypoint` is refused at start instead of being answered by the embedded runner. **Changed:** a setup that starts agents from their own command must set `AGENTOVEN_ALLOW_LOCAL_EXEC=true`, and an agent that read a provider key from the server's environment must be given it another way.
- **The community router offers fallback only.** `cost-optimized`, `latency-optimized` and `round-robin` were implemented in the community router and accepted by `POST /api/v1/models/route`, although the plan limits say `["fallback"]` and nothing enforced it. A request that names one is now ordered as fallback unless the edition turns the strategy on (`ModelRouter.AllowStrategies`).
- **`POST /api/v1/rag/query` with an unknown `strategy` answers 400** and lists the strategies the service offers (it was a 500).
- The 401 an unauthenticated invoke or A2A call gets names `X-Agent-Key` among the accepted headers, and the README says that running an agent needs a key (`AGENTOVEN_API_KEYS`) even on a local server.
- **Retrieval benchmark.** `internal/rag/beir_bench_test.go` (skipped unless `AGENTOVEN_BEIR_DIR` is set) measures the built-in pipeline on a BEIR dataset; `benchmarks/retrieval/` has the converter and the results.
- **A2A: the gateway answers the 1.0 method names, and the agent card says only what it does.** `SendMessage`, `GetTask` and `CancelTask` on `/a2a`, `/agents/{name}/a2a` and `/env/{env}/agents/{name}/a2a` return the 1.0 shapes (`TASK_STATE_*` states, parts without a `type` field, `artifactId`, `contextId`, `ROLE_*`); a client written to the specification got "Method not found" before. `returnImmediately` maps to a non-blocking send. The older `tasks/send`, `tasks/get`, `tasks/cancel` are unchanged, because the workflow engine and the embedded runner use them. Streaming (`SendStreamingMessage`, `SubscribeToTask`), push notification configuration and `ListTasks` answer the error the specification names. The cards (`/a2a/.well-known/agent-card.json` and each agent's) advertised `streaming` and `pushNotifications` as true, which nothing implements; they now say false, name the binding `JSONRPC`, give the interface URL its scheme, and carry the required `defaultInputModes`, `defaultOutputModes` and `skills`. A card for an agent that does not exist answers 404 instead of a card.
- **Fixed: a hosted agent's `agentoven_delegate` got 401.** The embedded runner delegated by posting to `/api/v1/agents/{name}/invoke` with no credential, and that route has required an identity since the A2A and invoke fix, so every delegation from a runner-hosted agent failed (for example a recipe step whose agent hands work to a sub-agent). Delegation now goes through `POST /api/v1/internal/tool-calls` with the call's run token, like every other tool call of a hosted process (ADR-0044), so the Subagents allowlist, the depth and cycle checks, the guardrails and the audit apply as they do in the Go loop. An agent with tools and no Subagents is still refused; an agent with no tools of its own may delegate within its kitchen, as before.
- **Prompt rollback.** `POST /api/v1/prompts/{name}/rollback` with `{"version": N}` makes an earlier version current again by saving its template and tags as a new version; nothing is deleted. CLI `prompt rollback <name> <version>`. Each prompt version now records its own `updated_at` (an edit kept the first version's time).
- **The SDKs have the prompt store.** Python `list_prompts`, `create_prompt`, `get_prompt`, `update_prompt`, `delete_prompt`, `validate_prompt`, `prompt_versions`, `get_prompt_version`, `rollback_prompt`; TypeScript the same in camelCase. `diff_prompt` / `diffPrompt` and CLI `prompt diff` call the version diff, which is an AgentOven Pro route.
- **A Pro command on a community server says so.** The SDKs and the CLI carry every command, the Pro ones included. A call that reaches no route (the router's bare `404 page not found`) on a server that reports `edition: community` is now a `ProFeatureRequired` error (Python, TypeScript, Rust) naming the route and how to reach us, instead of `HTTP 404: 404 page not found`. A 404 for a missing entity is unchanged, and the extra `GET /api/v1/info` is made only after a route miss.
- `agentoven prompt update` printed `updated to v0`; it reads the version from the reply's `prompt`.
- README and site: the prompt row no longer claims a diff view and A/B variants in the community edition, and cross-org federation is marked planned (it is not built).
- **One engine for native agents (ADR-0064 Phase 1).** An agent with no framework runtime and no entrypoint of its own is run by the control plane's Go loop on every route: `/invoke`, `/invoke/stream`, `/agents/{name}/a2a` (and its environment path), recipe steps and background tasks. Before, `/agents/{name}/a2a` and `/invoke` sent it to the embedded `agent_runner.py` whenever its process was up, so one agent ran on two engines, with two sets of model clients, depending on the route. Baking such an agent starts no process, and `agent_runner.py` is removed. On the per-agent A2A path the agent in the URL is the one that runs, whatever `metadata.agent_name` says. **Changed:** the per-agent A2A path of a native agent answers `tasks/send`, `tasks/get` and `tasks/cancel` (and the 1.0 names); older names such as `message/send` and `message/stream` are refused with -32601. Agents with a framework runtime or an entrypoint run in their own process as before.
- **A run's spec is pinned when it starts (ADR-0064 part 3).** Each agent run records what it is: agent, configuration version and fingerprint, runtime, engine (`loop` or `worker`), provider and model with the backup, prompt and tools by name, version and digest, guardrails, environment and variable names, with one digest for the whole. `GET /api/v1/runs/{id}` returns it as `spec`. It holds no prompt text, endpoint or credential.
- **A worker can write its run's record (ADR-0064 part 8).** `POST/GET /api/v1/internal/runs/{id}/effects`, `GET .../effects/{key}` (or `.../effects/by-position?position=N&args_digest=D`) and `PUT/GET .../state/{name}`, authorised by the run token the control plane gives a hosted process, for that run only. An effect (model call, tool call or event) is keyed by run, position and argument digest; recording a key that is already recorded returns the first answer, so a replayed or resumed step never runs an effect twice, and an outcome replaces an effect recorded as `unknown`. Both the file journal and the shared log journal hold them; nothing more is recorded once the run has finished.
- **Code versions and variables (ADR-0064 Phase 2).** An agent's code is deployed as a version: `agentoven deploy <agent> ./folder` or `--git https://... --ref main` (public repositories, resolved to a commit at deploy; a failed clone fails the deploy). The version is stored under the digest of its content, so unchanged code makes no new version. `agentoven.yaml` at the root names the entrypoint, the framework and the variables the code reads. `agentoven code list|activate|delete` and `agentoven vars list|set|unset`; activating is refused while a required variable has no value; the current version and one a run still waits on are kept. Plain variables only: code that declares a secret, and a value that names one, are refused. API under `/api/v1/agents/{name}/code` and `/variables`; SDK methods in Python and TypeScript. See `docs/code-versions.md`.
- **Workers run an agent's own code, driven by the control plane (ADR-0064 Phases 3 and 4, first part).** An agent with a framework runtime or custom code and a deployed code version is run on a worker beside the server: `/invoke` starts a run, pins its spec (with the code version), and runs one step in a clean process that gets its run, a run-scoped token, its tools by name and schema, its model and its declared variables, and nothing of the server's environment. The code attaches what the control plane configured with one explicit line (`import agentoven_runtime as ao`, then `ao.model()`, `ao.tools()`, `ao.call_model()`, `ao.call_tool()`, `ao.now()`); the runtime is shipped inside the server and needs no install. Every model call and tool call is recorded in the run; a tool call is run at most once (a call that started and never finished is not repeated unless the tool is idempotent). A tool call that needs a person **pauses the run durably**: the worker exits, nothing holds a request open, and the decision dispatches a new step on the same version. Custom code is **replayed** from the start, its earlier model answers and tool results coming from the record. `entry: module:attribute` in `agentoven.yaml` names what runs. New internal routes: `/api/v1/internal/runs/{id}/effects/lookup`, `/outcome`, `/heartbeat`.
- **Inline workers are sandboxed (ADR-0064 part 7.3).** On Linux the server starts itself as a launcher that sets resource limits and no-new-privileges, applies a Landlock ruleset (read and execute the system and the worker's own code and runtime, write the step's folder only, and on kernels with Landlock network rules connect only to the control plane's and the model's ports) and a seccomp filter (no ptrace, mounts, kernel modules, namespaces, keyrings, BPF), then execs Python. It needs nothing installed and works in an unprivileged Alpine container; where the kernel lacks Landlock the worker runs with what is available and says so (`AGENTOVEN_WORKER_SANDBOX=strict` refuses instead). On macOS (development) `sandbox-exec` confines writes, reads of the server's data and outbound connections. `AGENTOVEN_WORKER_PYTHON`, `AGENTOVEN_WORKER_READ_PATHS`, `AGENTOVEN_WORKER_MEMORY_MB` and `AGENTOVEN_WORKER_STEP_TIMEOUT` tune it.
- **LangGraph, LangChain and Deep Agents run step-driven on workers (ADR-0064 part 7.2).** The entry is a graph (compiled or not) or a function returning one; `ao.model()` is a LangChain chat model whose calls are recorded in the run, and `ao.tools()` are LangChain tools run by the control plane. A tool call that needs a person raises LangGraph's own interrupt; the checkpoint is kept in the run, not the worker; the next step resumes the graph with the decision. Tested with LangGraph 1.3 (`create_react_agent`): paused, worker gone, approved later, the model not asked again, the tool run once. A worker agent also answers A2A (`tasks/send`, `tasks/get`, `tasks/cancel`; `input-required` while a person decides).
- **CrewAI runs by replay, and deploy checks that a pause can resume (ADR-0064 Phase 4).** `ao.model()` is a CrewAI LLM whose calls are recorded and answered from the record, and `ao.tools()` are CrewAI tools run by the control plane; the entry is a Crew or a function returning one. A tool call that needs a person stops the crew (it cannot swallow the pause), and the next step replays it. Tested with CrewAI 1.15: paused, approved later, the model's first answer from the record, the tool run once. **Deploy-time replay check:** a new version of code resumed by replay (custom code, CrewAI) is run twice in the background against a scripted model, with tool calls recorded and never run; if the second run asks anything the first did not (a wall-clock time in a prompt, a random value), the version is marked `pause_safe: false` ("cannot pause safely"), shown by `agentoven code list`.
- **Secrets for an agent's own code, and their redaction, where an edition provides secrets (ADR-0064 part 6).** The dispatcher can resolve a variable that names a secret (`secret://name` or `vault://name`) when a step starts, give the value to the code, and redact it and its common encodings (base64, hex, URL) from the reply, the reported outcome and the run record. The community edition has no secret store and still refuses such variables.
- A deploy from git may name a `credential` for a private repository where an edition provides secrets; the token reaches git as an HTTP header through its environment, never in the address, the arguments or an error. The community edition refuses it (public repositories only).
- **Changed: the `docker` and `k8s` execution modes are no longer in the community edition.** An agent's own process runs locally or as a worker; a server started with an agent in either mode (or `AGENTOVEN_DEFAULT_EXEC_MODE=docker|k8s`) refuses to start it with a message saying the mode is an AgentOven Pro feature. The executors moved out of this repository; `contracts.ModeExecutor` and `Manager.RegisterExecutor` are how an edition provides them.
- **The community plan limits are enforced:** at most 10 agents and 2 model providers across the installation; creating more is refused (403 `plan_limit`) with a message saying how to get more. They were reported by `/api/v1/info` and never checked.
- Setting a variable whose name looks like a credential (`*_PASSWORD`, `*_TOKEN`, `*_KEY`, `*SECRET*` and the like) is accepted with a warning: variables are stored in plain text and not redacted. The CLI prints it; the SDKs' `set_variables` / `setVariables` return it.
- **Fixed: an approval and an expiry of the same pause could both win.** A decision sent while another caller had just claimed the pause (the run was briefly "running") carried the run on without a claim, so the run could be expired and also run. A decision is now refused unless the run is paused.
- **Fixed: a control plane that released its recipe runs kept renewing their leases.** After `ReleaseRuns` (a graceful shutdown) the same process's lease loop extended the leases again, and could take the runs back, so the process started in its place could not take over a run paused at a gate until the old one exited.

---

## [0.10.0] — 2026-12-06

Connection-style SDKs and pending approvals (ADR-0045), sessions scoped to their kitchen and agent (security), tool calls of hosted agents through the control plane (ADR-0044), restart-safe recipe runs (ADR-0043), and the CLI and SDKs sending agents and providers in the shape the control plane takes.

- **Security: a session id is no longer enough to read a conversation.** `/invoke`, `/invoke/stream` and `POST /tasks` loaded any `session_id` by id alone, so a caller who knew the id of another kitchen's or another agent's session got that conversation into the model's context and appended to it. Such a session now answers 404 (and the executor ignores it on every path); a session that has ended or used its `max_turns` answers 409, as the session message route already did.
- **Connection-style SDKs and CLI (ADR-0045).** `connect(url)` then `agent(name).run|stream|session()` in Python, TypeScript and Rust: a run returns when it finishes or pauses for a person, pauses are listed and decided from the run, with `on_approval` and `on_sign` handlers; streaming, resume and held tool calls are handled inside. CLI: `connect`, `agent run`, `run status|wait|approvals`, `session open|approvals`, `approvals list|show|approve|reject|watch`. **Changed:** `session send` runs the agent with its tools (through `/invoke`), and `approvals list` lists what is waiting; Pro's announced view is `approvals list --announced`.
- **`GET /api/v1/approvals/pending` and `GET /api/v1/runs/{runId}`.** One list of tool approvals, budget and stall pauses and recipe gates, filtered by run, session, agent or gate; and where one run stands, with its answer through the output guardrails. Decisions go to the existing routes.
- A native agent's call that names a stored session runs on the control plane's loop even while its runner is up (the runner kept no history and returned no session id). A held tool call of a hosted agent carries the caller's session id. Paused `/invoke` replies include `session_id`; budget and stall stream events name the run.
- **The server reports the version it was built as.** It reported `0.5.1` (a default in the code) unless `AGENTOVEN_VERSION` was set, and nothing set it in the image or the release binaries. The version is now built in (`-X …/internal/config.BuildVersion`, from `control-plane/VERSION` in the image and from the tag in the release); `AGENTOVEN_VERSION` still overrides it, and a plain build from a checkout says `dev`.
- **Run journals are kept in the data folder.** They were always in `~/.agentoven/journal`, whatever `AGENTOVEN_DATA_DIR` said, so every server on a machine saw every other's runs and pending approvals. They are now in `<data folder>/journal` (`AGENTOVEN_JOURNAL_DIR` still overrides it; without a data folder it is `~/.agentoven/journal`, as before). A server started with a data folder whose journal is new, while `~/.agentoven/journal` exists, says at start that runs kept there are not read and how to keep using that folder.
- **CLI: `tool add` and `tool update` make a tool agents can call.** They take `--endpoint`, `--transport` (http, sse, stdio), `--schema` / `--schema-file` and `--disabled` / `--enable` / `--disable`. The schema was sent as `input_schema`, a field the control plane does not have, so it was dropped without a word, and there was no way to give the endpoint. `tool get` shows the endpoint, transport, whether it is on and the schema; tool commands exit 1 when the server refuses.
- **CLI and Rust client: tools that need approval.** `Agent::approval_tool(name)` (the field `approval_tools`), `agentoven agent register --approval-tool <tool>` (repeatable; also `approval_tools:` in a `--from` or `--config` file and in an `apply` manifest), `agent update --approval-tool <tool>` (replaces the list) and `--no-approval-tools`; `agent get` shows them. The TypeScript native client takes `approvalTools`.
- **Fixed: `agentoven agent bake` of an edited agent was refused** with `409 version 0.1.0 already holds a different configuration`. The Rust client sent the agent's current version with every bake, and a version in a bake names the version it makes. `AgentOvenClient::bake` now leaves it out (the control plane names it) and `bake_as(name, Some(version), env)` names one; `agent bake --version` names the version the bake makes (it was described as baking an older stored version, which the control plane does not do) and goes with `--validate`. The TypeScript native `bake` had the same fault.
- CLI: deciding an approval that needs a signature without `--sign` says to add `--sign` (or `--browser`); it ended with the SDK's wording, "set on_sign on the connection".
- Fixed: `agentoven provider add` and `agentoven local up` had clashing flags (a debug build panicked on them). `provider add --kind` no longer has the short form `-k`, which is `--kitchen` everywhere. A test now checks the whole command tree.

- **Tool calls of a hosted agent process go through the control plane (ADR-0044).** The embedded runner (`agent_runner.py`), which runs a recipe's agent steps, used to call each tool's endpoint itself, which skipped the approval policy, the tool guardrails, the egress guard and the audit, and could not reach a native (`pack://`) tool. It now posts the call to `POST /api/v1/internal/tool-calls` with a run token the control plane minted for the one call it is handling (HMAC-signed under its own key derived from the A2A secret; bound to kitchen, agent and run; at most 15 minutes, `AGENTOVEN_TOOL_TOKEN_TTL`; refused once the relayed call ends; at most `AGENTOVEN_TOOL_SCOPE_MAX_CALLS` (200) calls, 8 at once; carried in a request header, never in the environment or a log), and the control plane runs it like a turn of its own loop. A tool that needs approval pauses as a held run that the usual signed decision releases (`AGENTOVEN_TOOL_APPROVAL_WAIT`, default 4 minutes; a call nobody decides is refused). The route needs no sign-in and is valid with the token only, so `AGENTOVEN_REQUIRE_AUTH` is unaffected. A process is no longer told its tools' endpoints, and is pointed at the server on loopback unless `AGENTOVEN_CONTROL_PLANE_URL` says otherwise (a container or pod must set it). `AGENTOVEN_BACKEND_CALL_TIMEOUT` (default 5 minutes) replaces the fixed 60 second wait for a hosted process's answer, and a recipe step with a longer `timeout_secs` is no longer cut at two minutes. SDK route fixture gains the route.
- **Sign-in options are readable before sign-in.** The community auth middleware lists `GET /auth/methods` as a public path (exactly that path, nothing under or beside it), so an edition that has a sign-in page can show its buttons when `AGENTOVEN_REQUIRE_AUTH=true`. `/api/v1/info` is unchanged: it still needs an identity under that flag, and the community edition still never requires authentication unless the flag is set. `sdk/fixtures/server-routes.json` gains the route.
- **SAML single sign-on (Pro, ADR-0058 there).** No community change except the route list the SDK contract tests read (`sdk/fixtures/server-routes.json` gains `/auth/saml/*` and `/api/v1/saml/*`). `/auth/saml` was already a public path of the auth middleware; the community edition has no SAML provider and adds no mandatory authentication.
- **Docs for the curated tool packs (Pro).** `docs/curated-tool-pack-format.md` (the manifest format), `docs/tool-pack-servicenow.md`, `docs/tool-pack-salesforce.md` and an example, `examples/claim-triage` (a Salesforce Case becomes a ServiceNow incident after a person approves). The packs themselves are Pro (ADR-0061 there); no community code changed.
- **Recipe runs survive a restart (ADR-0043).** A run waiting at a human gate or a wait step is taken over after a restart or crash and carries on: steps are checkpointed on the stored run as they start and end, a process leases the runs it executes (`AGENTOVEN_RUN_LEASE_SECONDS`, default 20; switch off with `AGENTOVEN_RUN_RESUME=false`), a gate re-attaches to its approval record without asking again, a wait keeps its original end and a gate its SLA (kept by the store, on its own clock), and a gate decided while the server was down proceeds once. A decision is written only while the gate is pending, so two answers, or an answer and an expiry, cannot both take effect. A step that was running when the process died is not run again (it may have acted) unless it says `config.on_restart: rerun`; a run whose recipe changed since it started is failed instead of resumed. `StepResult.resumed`; `Engine.SetResumeHook`, `ReleaseRuns` (graceful shutdown). Docs: `docs/restart-safe-runs.md`.
- **Owner decisions of 2026-11-03 (ADR-0042).** A reader without the right to read trace content no longer sees an approval's inputs or comment, only that it exists, its step and who decided it (A3). A `PUT /agents/{name}` with JSON `null` for an optional field clears it; `null` for the model or mode is a `400` (A4). A retired agent refuses an edit, bake, re-cook, cool and rewarm with `409` (A8). Notification channels have their own egress allowlist, `AGENTOVEN_CHANNEL_EGRESS_ALLOW` and a kitchen list; `AGENTOVEN_TOOL_EGRESS_ALLOW` no longer admits a channel (S10). Hooks for an edition: `BakeDeployments` (A7), `SetOwnEndpointPolicy` (S7). The SDK edit mirrors follow `null`, and clear `skills` with `[]` as the server does.
- **See what the next bake would change.** `GET /api/v1/agents/{name}/draft/diff` returns the field-level difference between a baked agent and its draft (lists by element, secrets masked, `has_draft`, `baked_version`, `changes_behaviour`); clients `agent_draft_diff` (Python, Rust) and `agentDraftDiff` (TypeScript). Owner decision A1.
- **`agentoven agent register --system-prompt` works again.** The CLI sent the prompt as a top-level `system_prompt` field, which the control plane does not have, so `register` was refused with `422 system_prompt: there is no such field`, `agent update --system-prompt` likewise, and `agent recook --system-prompt` was accepted with the prompt silently dropped. The Rust client now sends the prompt as the agent's inline prompt ingredient (`{name: "system-prompt", kind: "prompt", config: {text}}`), as the dashboard and the Python SDK do; a prompt ingredient the agent declares itself wins. `update` and `recook` read the agent and send its ingredients (its draft's, for a baked agent) with the prompt replaced, since an edit's ingredient list replaces the whole list; `""` removes it. `register` of an agent that exists and declares no ingredients keeps the ones it has. `agent get` shows the prompt from the ingredient. New: `AgentOvenClient::system_prompt_ingredients`, `client::with_system_prompt`, `Agent::system_prompt_text`.
- **The CLI and the Rust client send and read the shapes the control plane has.** Each of these failed against a real control plane:
  - `agentoven agent bake` printed "Bake failed: error decoding response body" though the bake went on: the `202` answer is a receipt, not the agent. `AgentOvenClient::bake` now returns a `BakeAccepted` (`name`, `version`, `environment`, `status: "baking"`, `agent_card`) instead of an `Agent`; read the agent to see whether it ended `ready` or `burnt`.
  - Tags are `key -> value` on the control plane. `Agent.tags` is now a map (`agentoven_core::Tags`); `--tag team=billing` or a bare `--tag nightly` (an empty value) is sent as an object (a list was refused with 422 "tags: must be an object"), and an agent with tags, such as a burnt agent with `tags.error`, no longer breaks `agent get` and `agent update`. A list is still read, as keys with empty values.
  - An ingredient's `provider` and `role` travel in `config` (`config.provider`, `config.role`), where the control plane reads them; at the top level they were refused ("ingredients[0].provider: there is no such field"), which broke `agent register --config`/`--from` files and `agentoven apply` manifests with ingredients. A model ingredient's `config.model` is its name, and one without a provider gets the agent's. A tool's `protocol` goes to `config.protocol`. The Python SDK's `ingredient_to_wire` does the same, for dict ingredients too.
  - `--guardrail` takes the control plane's kinds (`content_filter`, `pii_detection`, `topic_restriction`, `max_length`, `regex_filter`, `prompt_injection`, `llamaguard`, `custom`) and stages (`input`, `output`, `both`, `retrieval`, `all`; default `input`), refuses others before sending, and takes the kind's settings as JSON: `max_length:output:{"max_characters":2000}`. The rule is sent with `enabled: true`: without it the control plane stored the rule as disabled and never checked it, so `content-filter:pre` (the old help example) was accepted and did nothing. `Guardrail` has `enabled`, `Guardrail::parse` and `Guardrail::new`.
  - `agent update ... --validate` (and every client-side check) failed with "/api/v1/skills did not answer with a list (got an object)": the skill list comes wrapped (`{"skills": [...]}`, `null` for none) and is read as such.
  - `agent test NAME -m TEXT` printed no reply: the answer's text is `response` and its thinking `thinking_blocks`.
  - A refused agent write (register, update, bake, recook) says why: the error is an `ApiError` with the server's message instead of "HTTP status client error (400 Bad Request)".
  - `agentoven provider add` no longer panics in a debug build (`-k` was both `--kind` and `--kitchen`; `--kind` has no short form).
- **The SDKs register agents the control plane accepts.**
  - Python: an ingredient with `provider=` or `role=` (`Ingredient.model("gpt-4o", provider="my-openai")`, the README's advanced example) was refused with `422 ingredients[0].provider: there is no such field`. The native client now sends `provider`, `role` and `protocol` inside `config`, where the control plane reads them; what `config` says wins.
  - Python, Rust and the TypeScript native client: an agent has one model ingredient, so a second model ingredient with the role `fallback` (or `backup`) is sent as the backup model (`backup_provider` / `backup_model`) instead of being refused as a second model. `client::take_fallback_model` (Rust) and `agentoven.agents.take_fallback_model` (Python, also used by `validate=True`).
  - TypeScript native `AgentOvenClient`: `registerAgent` sent only the name, version and description; it now sends `modelProvider`, `modelName`, `backupProvider`, `backupModel`, `systemPrompt`, `maxTurns`, the framework and the `ingredients` (with `provider`, `role` and `config`). `bake(name, environment?)` and `cool(name)` were stubs that returned a message and sent nothing; they now bake and cool the agent. `listAgents` fills the model, backup, system prompt and framework.
- **The CLI says when the control plane refuses, and `provider` speaks the server's shape** (found against a Pro server with sign-in required).
  - `agentoven provider add NAME --api-key ... --base-url ... --model ...` created a provider with no key, no endpoint and no models and printed ✓: it sent `api_key`, `base_url` and `default_model`, which the control plane ignores. It now sends `config.api_key`, `endpoint` and `models`. `provider update` likewise (`--model` puts that model first and keeps the others); `--enabled` is refused with an explanation, since a provider has no on/off switch.
  - `provider test` said "Test failed" for a healthy provider (it read `success`; the answer is `healthy`), and `provider discover` listed nothing (it read `models`; the answer is `discovered`). `provider list`/`get` show the models, the endpoint, whether a key is set and the last test.
  - A command whose request the control plane refused (401, 403, 404, 500) printed "failed" and exited 0, so a script or CI job carried on. `agent register|update|bake|recook|cool|rewarm|retire|delete|get|list|invoke|test -m|config|card|versions` and every `provider` command now exit 1. `register` no longer says "Start the control plane to register remotely" to a server that answered; when nothing answers, the commands say so.
  - Every Rust client call reports the server's reason (`HTTP 403: permission_denied: ...`) instead of "HTTP status client error (403 Forbidden) for url ...": `cool`, `rewarm`, `delete`, the provider, tool, prompt, kitchen, session, trace and recipe calls go through the same error handling as the agent writes.
  - `agent update --validate` failed on Pro for every edit: Pro answers `GET /api/v1/environments` with `null` for a kitchen with none, which the Rust catalog read refused. A `null` list is now an empty one.

---

## [0.9.6] — 2026-11-03

### 🔖 Agent versions move only when what runs changes

- **A version is a bake of a configuration.** The first bake of an agent is `0.1.0`; a bake whose configuration differs takes the next minor version; a bake that changes nothing writes nothing; moving a version between environments never changes it. Every version is kept as it was baked. Version names must be `MAJOR.MINOR.PATCH`, above the latest, or equal to the current one with the same configuration (ADR-0036).
- **Editing a baked agent saves a draft.** `PUT /agents/{name}` on a baked agent changes nothing that runs until a bake or re-cook applies it; the dashboard marks unbaked edits. The configuration that counts as "what runs" covers every behaviour field, and a test fails when a new agent field is not classified. `PUT` now keeps `context_budget`, `reasoning_strategy`, `summary_*`, `approval_tools` and `subagents` (it used to drop them) and clears `skills`, `approval_tools` and `subagents` with `[]`.
- A bake no longer overwrites edits made while it ran (the tail writes status only), concurrent re-cooks are serialised, and an update from a stale copy is refused with 409.

### ✅ Configuration is checked against what exists

- **One checker** (`pkg/refcheck`) validates an agent or recipe on create, update, bake, re-cook and run: models of a provider, prompts, tools, skills, scenarios, subagents, compaction model (`summary_provider` is new), channels, environments, unknown fields, wrong types, out-of-range numbers, duplicates, circular steps. A bad configuration is a `422` with `{code: "invalid_configuration", problems}`; each problem has a path, the bad value and the nearest valid values. Another kitchen's resources read as "does not exist". `GET /agents/{name}/validate` and `GET /recipes/{name}/validate` list problems of what is already saved; saved agents with bad references keep running and are refused at their next bake.
- **Dropdowns, not free text,** in both dashboards for everything that refers to something that exists; a custom model id is offered only after choosing a provider that takes open model lists.
- **SDKs and CLI** have an optional client-side `validate` with did-you-mean, sharing one 71-case fixture with the server.
- Behaviour changes: a sub-recipe step must name an existing recipe; the top-level `skills` list must be registered skills; bake failures answer `422` (was `400`).

### 🛡️ Guardrail actions, more detectors and more places to check

- A rule can **block** (as before, still the default), **redact** or **mask** (typed placeholders; the redacted text is what continues; originals are kept out of traces, spans, audit events, the journal, call captures and sessions), **warn**, or **require approval** for tool calls.
- Validated detectors: cards (Luhn), IBAN, Aadhaar, PAN, UK NINO and NHS numbers, SSN rules, EU VAT and Spanish DNI, IPs, phones, cloud/GitHub/Slack/JWT/PEM keys; regex rules on a linear-time engine with size limits; unicode-normalised matching.
- Guardrails now also judge **retrieved chunks**, **tool results**, **delegation** and **A2A messages** (all part kinds, one canonical text); the model's reply is judged before anything keeps it, including text beside tool calls; every model call passes one chain (guardrails, cache, spend gate, rate limits, provider). `POST /api/v1/guardrails/test` and `GET /api/v1/guardrails/kinds`.
- Behaviour changes: `credit_card` and `ssn` now validate, so numbers failing the check are no longer flagged.

### 📄 Documents and media

- **Word, Excel, HTML, CSV, RTF and PDF pages are read in-process** (sheet/range/row addressing, hidden text dropped, zip/XML/PDF bombs bounded) and become text before a provider that cannot read them natively. `POST /api/v1/documents/extract`, `/ocr` (scanned pages through the kitchen's vision model; confidence is `unverified` unless a second model agrees) and `/fields` (JSON-schema fields, each with a page and a quote that is checked against the text).
- **A blob API** (`/api/v1/blobs`) for large media by reference, kitchen scoped; images, PDF, audio and video as typed content parts; Gemini Files, LiteLLM and Ollama pass-through; background tasks take `content_parts`.

### 🧰 Tools and secrets

- **Tool packs seam**: a `native` tool transport and a per-call tool approval policy, so installable packs (Pro) can run governed tools; a tool owned by a pack cannot be edited through `/tools`.
- Tool authentication is `bearer`, `api-key` or `basic` and nothing else; secrets are sealed in the vault when there is one. Endpoints in the private, loopback, link-local and metadata ranges are refused at registration and at every call unless allowlisted (`pkg/netguard`).
- Secret references from a kitchen resolve only through that kitchen's `vault://` names; `env://` and `k8s://` references are platform-level.
- **Provider keys are pinned to the provider's host**: changing the endpoint of a provider that holds a key needs the key re-entered or a platform permission, and redirects to another host are refused.

### 🔐 Kitchen isolation and security fixes

- Every route that takes an id (recipe runs, gates, approvals, sessions, test runs, workloads, guardrails, tasks, traces, blobs, keys, saved views) checks that the id belongs to the caller's kitchen; an empty kitchen is an error, not "all". A cross-kitchen walker test fails for any new unclassified by-id route.
- `/models/route` and the raw model routes take the kitchen from the caller and validate `agent_ref` (an unknown agent is `404`); the MCP gateway follows `AGENTOVEN_REQUIRE_AUTH` like every other route and takes its kitchen from the identity; A2A bodies are bounded and every part kind is guarded; LangFuse ingest is bounded.
- Community authentication is unchanged: the opt-in flag still decides, and nothing in this release makes authentication mandatory in the community edition. Enterprise-only enforcement is provided through seams (route guard, after-authentication hook, trace-content guard).
- Refusals are `402`/`429`/`403`/`503` on every route (streams, sessions, voice, provider test), a streamed call that dies is charged for what was generated, and one provider's refusals no longer open the circuit for every kitchen.

### ⏱️ Long runs and budgets

- Task journal on PostgreSQL with leases fenced against frozen replicas, a spend reserve with a ledger, signed budget raises, rate limits (memory or PostgreSQL), an opt-in exact-match response cache, and delegation held to the target's own guardrails. A run with approvals waiting is announced through an observer and an expirer seam so a person is told, reminded and escalated, and an unanswered gate is refused, never approved.

### 🧑‍💻 SDKs and CLI

- `register_agent` creates or updates; tools can be registered; blobs, tasks, replay, datasets, signing, secrets, guardrails, documents, triggers, budgets and limits, approvals and validation are available from Python, TypeScript and the Rust CLI. A route-contract test checks every SDK call against the server's route list; clients time out (120 s default), do not follow redirects with the key, escape path segments, and the Rust config file is written `0600`.

### 🔭 Traces you can search, compare and rate; recipes you archive instead of delete

- **Traces got the tools a tracing product has.** The list filters by agent, recipe, status, model, provider, tag, session, text (input, output, agent, ID), cost, latency and time, sorts by time, cost, latency or tokens, and pages with a total. `GET /api/v1/traces/stats` gives the count, error count, tokens, cost and p50/p95 latency of whatever a filter matches, and `/traces/sessions` groups traces into conversations. The dashboard has all of it, with the filters kept in the address, a summary strip, a Sessions tab and Export.
- **A trace page that reads like a conversation.** A tree of spans beside the selected span: its input as chat messages, its answer, thinking, tool calls and arguments, tokens in and out, cache, cost (flagged when the price is a placeholder) and latency; a table of model calls by model; search and kind filters over the spans; links to the parent trace, the child traces (a recipe run's steps), the recipe run and the session.
- **Feedback and tags.** Rate a trace Good or Bad with a comment (`POST /api/v1/traces/{id}/scores`, also usable from an evaluator or a pipeline) and tag it (`PATCH /api/v1/traces/{id}`). What a trace says happened is not editable.
- **Compare two traces** side by side: latency, tokens, cost, input, output and spans, with the difference.
- **Deleting a recipe archives it.** Its runs are records of what models did and what they cost, so they are kept: the recipe and its runs are hidden (and so are the traces they made, unless "Include archived recipes" is on), the recipe cannot be run or edited, and its name stays taken. `POST /api/v1/recipes/{name}/restore` brings it back. The recipes list has "Show archived", Runs and Restore.
- **Run a recipe run again** with the same input (or an edited one): `POST /api/v1/recipes/{name}/runs/{runId}/rerun`, and a Run again button on the run and in the runs list. The new run says which run it repeats.
- **A recipe's runs have a page of their own** at `/recipes/<name>/runs`, and the Back button on a run returns there (the old `/dishshelf/<name>` addresses redirect). The Python and TypeScript clients gained `restore_recipe` / `restoreRecipe` and `rerun_recipe_run` / `rerunRecipeRun`; `delete_recipe` and `agentoven recipe delete` now archive.

### 🩹 Hosted agents answer again: A2A and recipe runs

- **A hosted agent's process is brought back when it is needed.** After a server restart (or a crash) an agent was still `ready` but its process was gone, so A2A calls failed with "Backend unreachable: connection refused" and every recipe step that used the agent failed with them. The first call that needs the process now starts it (once, even when several recipe steps need it together) and records where it is. Agents on Kubernetes and external agents are left alone.
- **The built-in runner speaks the model gateway.** With Pro's metered gateway in front of model calls (the default in Pro) the runner built the wrong URL and used the provider's own wire format, so every model call was refused and A2A tasks and recipe steps failed. It now sends gateway calls in the OpenAI shape with its credential, the `provider/model` name and its run's ID.
- **A port something else holds is skipped.** An agent process was given port 9100 and up without checking, so a leftover process on that port made the bake fail with "exited before becoming ready" and burn the agent.
- **A recipe step whose agent refuses the call now fails.** A 401 from the agent's process (its body is not a JSON-RPC answer) was recorded as a completed step whose output was the error text, so a recipe reported success while no agent had run.
- **Agents stored before agents had a mode** (`mode` empty) are treated as managed everywhere, as they always were when finding a backend. The A2A proxy only signed calls to agents whose mode said "managed", so these agents' processes refused every call from the control plane.
- **Agents stored without a resolved config** (their model is only on the agent) now get their process started with the provider's key, or the gateway, instead of none. Their first model call failed with "x-api-key header is required".
- **Recipe steps on a hosted agent carry tokens, cost and spans.** The runner reports each turn in its A2A reply, the engine prices the turns at the agent's provider's price for the model, and the step's trace has `llm` and `tool` spans with model, provider, thinking and price source. Before, such steps showed no tokens and no cost.
- **Pro now stops agent processes on shutdown.** Its `main` returned as soon as the HTTP server closed, before the shutdown goroutine had stopped the agent processes, so some were left running (and holding their ports) after every restart.

### 🔎 Calls the platform makes for itself are named in traces

- Skill verification (the model review that decides whether a skill can be used) was recorded as an anonymous `router` call. It is now `skill-verifier`, with `purpose: skill_verification` and the skill's name on the trace and its root span, and shows its prompt, the verdict and the provider it went to as spans. The RAG pipeline's own model calls (HyDE, question decomposition, the answer) are `rag:hyde`, `rag:decompose` and `rag:answer`.

---

## [0.9.5] — 2026-10-26

### 🧠 Thinking, spans and per-model pricing

- **Thinking is now asked for and kept.** `thinking_enabled` was accepted by the API but never sent to a provider, so nothing was ever captured. It is now sent in each provider's form (Anthropic extended thinking with a budget, `reasoning_effort` for OpenAI reasoning models, `thinkingConfig` for Gemini, a reasoning budget for OpenRouter, `reasoning_effort` for Ollama), and what comes back is read from `reasoning_content`, `reasoning`, `reasoning_details`, `<think>` tags, Anthropic thinking blocks and Gemini thought parts. It appears on the response, the `llm` span, the trace, and in the dashboard. Anthropic's signed thinking blocks are kept and sent back with tool results, which it requires. Thinking is not sent to a model that is not known to reason.
- **Calls through the router leave spans.** A routed call used to leave a flat trace. It now has a root span and one `llm` span per provider tried: failed ones with their error, the one that answered with model, usage, cost and thinking. A request every provider refused is a failed trace. The router's streaming fallback no longer drops thinking and now goes through the spend gate.
- **Hosted agents leave spans, thinking and cost.** An agent baked as a hosted process reported only token totals, with no spans, no thinking and a cost of `0`. The runner now reports each turn (model, usage, thinking, tool calls) and the control plane records spans and prices them.
- **Each model is priced at its own rate, not an average.** Order: `config.model_costs` for the model, the catalog, the built-in table, then the provider's `cost_per_1k_*` default (which used to override every model on the provider, and now only prices models that have no price of their own), then a placeholder that is flagged (`usage.price_source: "fallback"`). Dated snapshots resolve to their model; the catalog's bare-name entries no longer depend on map order. Cost-optimised routing ranks by the price of the model asked for.
- **Cost is computed from the parts.** Cache reads and writes are priced at their own rates (Anthropic's cache tokens were not counted at all; OpenAI's cached tokens are now separated), Gemini's thinking tokens are billed as output (they were left out), long-context tiers apply, and `usage` carries `cached_tokens`, `cache_savings_usd`, `thinking_tokens` and `price_source`. `InputTokens` now counts the whole prompt for Anthropic (cached parts included), as it does for the other providers.
- Providers added from outside (Pro's Bedrock, Vertex and Foundry drivers) that report tokens but no cost are priced by the router instead of recorded as `0`.

### 🔐 vault:// secret references

- A provider's `secret_ref` (and each key in its rotation pool) can now be `vault://<credential-name>`, a credential in the kitchen's vault, next to `env://` and `k8s://`. It is read on every model call and never cached, so rotating the credential takes effect on the very next call and deleting it stops the provider at once. A reference only reaches the credentials of its own kitchen.
- The vault itself is part of Pro. In the community edition `vault://` is refused with a message saying so, and a key pasted into a provider is stored as before.
- With a vault, a key pasted into a provider is moved there and only the reference is stored, so it is no longer in the provider record, a backup of the database, or an export. Sending a new key rotates that credential in place; deleting the provider deletes the credentials it made (never one it only pointed at). `POST /api/v1/models/providers/seal-keys` moves providers made earlier.

### 🧭 Dashboard navigation

- A rail of sections (Home, Build, Observe) with a panel for the selected one, in place of one long list of groups. Routes are unchanged.
- Providers and Models, and Pipelines, Embedding models and Vector stores, now share tabs.
- Agents are shown as a list by default, with cards one click away; page actions sit on the right and wrap on narrow screens.
- Dropdowns and number fields look the same in Safari as in other browsers.
- Each agent has one page with tabs: Overview, Test, Configuration, Ingredients, Guardrails and Traces. The Test tab shows latency, tokens, cost and steps beside the conversation.
- The agent form now saves guardrails as on or off. Before, a guardrail added from the dashboard had no enabled flag and so was never enforced.
- Choosing a model is one searchable list grouped by provider, with what each provider can handle beside it. "Add a provider" opens a side panel, so a half-filled agent form is kept.

### 🍳 Recipe builder

- Recipes are built by adding steps one after another, with Yes and No paths where a recipe has to choose and groups of steps that run at the same time. Start from a template, blank, or an imported file. The builder writes the same steps the engine already runs, and a recipe it cannot draw safely is shown read-only and left as it is.
- The recipe list shows each recipe's steps in order and when it last ran. DishShelf shelves every run by where it stands: waiting for a person, running, finished, or needs a look.
- A "Decide" step's condition can use `text`, the words of the previous step's reply (for example `lower(text) contains "refund"`).
- Starting a recipe from the dashboard now sends its input as the API expects (`{"input": …}`); before, the input was dropped.
- Engine tests no longer read or write the developer's `~/.agentoven` data.

### 🙋 Approvals that lead somewhere

- A person's approval can follow its own paths. With `on_reject: branch` in a human gate's config, a "no" no longer stops the run: it follows the step's `default_next`, and a "yes" follows the branch on `approved == true`. `on_timeout: branch` does the same when nobody answers in time. The gate's result now always says `decision` (`approved`, `rejected` or `timed_out`), and carries the approver and the reason, so a later step or branch can use them.
- A gate that asks for paths but has none to follow still stops on a "no", so a rejection can never fall through as an approval.
- In the recipe builder, "Ask a person" has "If the answer is no": stop the recipe, or follow a Rejected path (for example send the draft back to be revised). "Review and approve" starts with Approved and Rejected paths.
- The run page can approve or reject a paused run. Before, the community dashboard had no way to answer a waiting step. A rejection can say why; the reason is recorded and passed on.


### 🧩 More recipe steps

- **Run a recipe as a step** — the builder has "Run a recipe": pick one of your recipes (not the one you are editing), and optionally choose what it receives and what comes back (`input_mapping`, `output_mapping`). The step finishes when that recipe does and fails if it fails; a run page step links to the run it started, and DishShelf marks runs that were started by another recipe. The Python and TypeScript SDKs build it with `sub_recipe(...)` / `subRecipe(...)`, pinned to the dashboard by the shared fixtures
- **A recipe cannot run itself** — saving a recipe whose "run a recipe" steps lead back to it, directly or through other recipes, is refused with the path (`a → b → a`). Before, the run failed after five levels of nesting
- **Wait step** — pause a recipe for a length of time (`30s`, `5m`, `2h`, `3d`) or until a time, then carry on. In the builder it is "Wait" under Timing. While a run waits, the step shows as `waiting` with the time it ends, on the run page and DishShelf, and "End the wait now" (`POST /recipes/{recipe}/runs/{runId}/steps/{step}/release`) lets it carry on at once; canceling the run ends it too. A wait lasts at most 30 days, and a length or time the control plane cannot read is refused when the recipe is saved. A wait is held in memory, so it does not survive a restart. Python `wait(title, "5m")` / `wait(title, until=...)` with `client.release_wait`, TypeScript `wait(title, { duration })` with `pro.releaseWait`
- **Notify step and live-feed channels** — a `notify` step pushes a message out when the recipe reaches it, then carries on: put one just before an approval to tell people a person is needed, or after a stage to say it is done. It sends to notification channels by name and to tools that can send a message. The message and subject can use `{{run_id}}`, `{{recipe}}`, `{{step}}`, `{{text}}`, `{{input.field}}` and `{{step-name.field}}`, and extra `payload` fields are added. The step fails if a target cannot be reached, unless `on_failure` is `carry_on`; the run page lists who each message reached. In the builder it is "Notify", with a picker for channels and tools
- **WebSocket channels** — a channel of kind `websocket` is a live feed: every notification sent through it (a notify step, or the platform's own events for channels that subscribe) is pushed to the connections listening at `GET /api/v1/channels/{name}/ws`, with how many it reached recorded on the step. Nothing is kept, so a listener sees only what is sent after it connects. A browser cannot send headers on a WebSocket, so a backend asks `POST /api/v1/channels/{name}/ws-ticket` for a one-minute ticket for that channel and the page offers it as the `agentoven-token.<ticket>` subprotocol; the ticket is the only thing that skips authentication, and only on that route. A listener that falls 64 messages behind is dropped. Python `client.create_notification_channel`, `client.listen(...)` and `client.notification_ticket`, TypeScript `pro.createChannel`, `listenToChannel(...)` and `pro.channelTicket`; `notify(...)` builds the step in both
- **Notification channel routes read the kitchen from the request** — they read a raw `X-Kitchen` header, so a channel created without it was filed under no kitchen and never matched

### 🧰 Recipes from the SDKs and the CLI

- **Build a recipe in code, the way the dashboard builds it** — Python (`agentoven.flow`: `Flow`, `agent`, `check`, `lookup`, `decide`, `mentions`, `ask`, `together`, `each`, `sub_recipe`) and TypeScript (`Flow` and the builders under `flow`). A recipe is steps in order, with Yes and No paths, an approval with its own Approved and Rejected paths, and steps at the same time. It is written step for step as the dashboard builder writes it, so it opens there. Both SDKs are tested against `sdk/fixtures/recipe-flows.json`, which is generated from the dashboard builder and checked by its tests, so the three cannot drift. A flow is checked before it is sent and a `FlowError` lists every problem; `check_agents` (`checkAgents`) also requires the agents to exist
- **Run, wait, answer** — `create_recipe` / `update_recipe` / `delete_recipe` / `run_recipe` / `list_recipe_runs` / `wait_for_recipe_run` / `approve_gate` / `reject_gate` in Python, and the same in the TypeScript `ProClient` (`createRecipe`, `updateRecipe`, `runRecipe`, `waitForRecipeRun`, `approveGate`, `rejectGate`). `wait_for_recipe_run` returns at an approval with `pending_gates`, so a script can answer it
- **The older Python `Recipe` and `Step` classes wrote fields the engine does not read** — a timeout (`"30s"`) and a notify list were dropped and a branch's target was saved empty, so the recipe ran without them. They now write `timeout_secs`, `notify_tools` and `next_step`, a timeout that cannot be read is an error, and `bake(recipe, input="text")` sends the input as an object. The TypeScript `Step` and `RecipeRun` types now describe what the control plane returns
- **`agentoven recipe create` and `agentoven apply` wrote recipes that could not run** — a gate was saved as `human-gate` (the engine runs `human_gate`), timeouts, retries, conditions, routes and sub-recipes were dropped, and `apply` reported a failure for a recipe that had been created. One mapping (in `agentoven-core`) now writes the engine's field names, accepts both spellings of a kind, reports an unknown kind as an error and a setting nothing reads as a warning. The recipe guide's manifest example used `id:` where the CLI reads `name`; it is corrected, with a table of every key

### 🤖 Agentic bots (computer-use agents)
- **`agenticbot` runtime (seam)** — `Agent.Bot` (`BotConfig`), `contracts.BotControl` (Pro is the sole manager; the community edition refuses), `SandboxProfile` applied by the docker and Kubernetes executors (read-only rootfs, capabilities dropped, non-root, resource limits, runtime class, egress NetworkPolicy), no general control-plane token or provider key inside a bot, every run registered before it starts, a 30-minute invoke timeout for bots. A2A messages and `agentoven_delegate` calls that start a bot run are registered with the bot manager first; `contracts.ToolRunner` lets a bot gate run kitchen tools (and skill tools) in the control plane under the executor's guardrails; a bot's environment carries no tool JSON; `BotConfig` gains shell/files/persistence/takeover/tools settings. See ADR-0029

### 🔒 Security
- **An agent no longer holds its provider's key** — bake used to copy the provider's `api_key` (and embedding keys) into the agent's `resolved_config`, where `GET /agents`, `GET /agents/{name}`, `/agents/{name}/config`, the version list and the update response returned it in clear text, and where it was saved with the agent. `ResolvedModel` and `ResolvedEmbedding` now have no key field. The key is read from the provider each time it is needed: on a model call (as before), when a hosted process starts, and on each embedding call. Rotating or revoking a provider's key takes effect on the next call with no re-bake; a running hosted process keeps the key it started with until it is re-cooked. Records written by older versions lose the key the next time they are saved (Pro removes them from the database on start). If you ran with the default open setup, treat provider keys baked into agents as exposed and rotate them
- **Secrets are masked wherever a config is returned** — agent ingredient config and provider responses now mask any secret-looking setting (`key`, `token`, `secret`, `password`, and so on), not only `api_key` and `api_secret`, and provider responses now mask every key in the rotation pool (`api_keys`), which was returned in clear text. Settings such as `max_tokens` are left readable. Saving an object that still carries the mask (a client that read it and wrote it back) keeps the stored secret instead of replacing it with `sk-p****`
- **Gemini keys are no longer put in the URL** — the key went in `?key=…`, so every transport error, provider test result (`last_test_error`) and log line repeated it. It is now sent in the `x-goog-api-key` header
- **Providers that keep their key outside `config.api_key` work everywhere** — a provider with only a `secret_ref` (or only a key pool) failed on streaming, the provider test and health check, model discovery, embeddings and bake (the agent ended `burnt` with `api_key not configured`). Every path to a driver now selects the key the same way a model call does. Embeddings read their provider on each call instead of the copy taken at startup, so a rotated key is used at once. `PUT /models/providers/{name}` accepts `secret_ref`
- **Guardrails hold on every runtime** — streamed replies (`/invoke/stream`, A2A `message/stream`) from a framework-native agent with output rules are held back and released only after the check; the per-agent A2A gateway checks the message text (not the JSON-RPC envelope) in and the reply out; a framework-native agent's session messages reach its process instead of the raw model; a resumed run's answer is checked. An agent with no output rule still streams as it arrives. Guardrail-evaluator errors on the new paths fail closed
- **Hosted processes can be kept off the provider's key** — with a model gateway installed (Pro), a process is given a credential that opens only the gateway
- **Local process executor** — `Stop` and the exit monitor both called `cmd.Wait` (a data race); one goroutine now reaps the process

### ✨ Long-running agents
- **Per-run budgets** — `Agent.Budget` / per-request `budget` caps cost, tokens, active time and turns; a run that reaches a cap checkpoints and pauses (HTTP 402 with the numbers), and resumes with an `extend`. Subagents draw from a reserved share of the parent's. A dollar cap on a model with no known price is refused (422). Previously uncounted spend (the paused turn, delegated children, summaries) is counted
- **Background tasks** — `POST /api/v1/tasks`, `GET /tasks[/{id}]`, an SSE event stream, `cancel` and `resume`; A2A `tasks/send` with `configuration.blocking=false`, `tasks/get`, `tasks/cancel`. Default per-task caps, per-kitchen concurrency, optional automatic crash recovery (`AGENTOVEN_TASK_RECOVERY=auto`)
- **Journal v2** — delta records (linear growth), the model's reply and each tool result journaled as they land, crash-safe mid-turn recovery, a sidecar index and a janitor (`AGENTOVEN_JOURNAL_RETENTION_DAYS`). Old journals still replay; new ones cannot be resumed by an older binary
- **Long-run context hygiene** — capped tool results, in-loop history compaction, a pinned `agentoven_notes` memory, stall detection, bounded retries of transient model errors
- **Deep Agents runtime** — `runtime: deepagents`, with `DeepAgentsAdapter` and `build_deep_agent` in the Python SDK, a guide and an example. The SDK server now implements the full process contract (`/health`, `/invoke/stream`, `/a2a`, the pod token, `AGENT_PORT`, `AGENT_READY`); Kubernetes honours `Entrypoint`
- **Seams for Pro** — `contracts.SubagentRuntime` (dynamic subagents), `ModelRouter.SetSpendGate`, `contracts.RunScopes` and `process.Manager.SetModelGateway`

### 🐛 Fixes
- A framework-native agent's `session_id` is passed to its process as `thread_id` on invoke and stream
- `A2A tasks/get` is scoped to the caller's kitchen
- `ResumeRun` checks that the run belongs to the agent in the URL; one of several concurrent resumes of the same pause wins
- A run whose caller went away stops at the next turn instead of running to completion
- A run that ran out of turns is recorded as `max_turns`, not as a success

---

## [0.9.0] — 2026-10-09

### 🔒 Security
- **A2A needs an identity** — only `GET` agent cards stay public. Every A2A `POST` route (`/a2a`, `/a2a/agents/{name}`, the environment route, the legacy route) now requires an authenticated caller, the same as `/invoke`. **Anonymous A2A task execution no longer works**; callers must send an API key or token
- **Trusted internal callers** — the recipe engine and managed agent pods are recognised by an internal key or an HMAC pod token (`pkg/a2aauth`), not by network path. The key derives from a shared secret (`AGENTOVEN_A2A_SECRET` or `AGENTOVEN_SA_SECRET`, else a persisted `a2a.secret`), so replicas agree
- **Pods verify the control plane** — managed agent processes are started with `AGENT_A2A_TOKEN` and reject callers without it (401). The token is sent only to agents the platform launched, never to an external agent URL
- **Provider TLS overrides** — a CA bundle or skip-verify on `tasks/send` is honoured only for internal callers
- **Tool credentials never returned** — a tool's authentication is redacted from every API response
- **Snapshot file mode** — the in-memory store's snapshot is written `0600`

### 🧩 Skills and MCP
- **MCP client gateway** — the gateway is a real MCP client (official Go SDK, streamable HTTP), so a skill can serve a hosted MCP server's tools; new transport `mcp`
- **Plugin import** — `POST /api/v1/skills/import` imports skills from a Claude Code or Codex plugin in a git repository (https only, pinned to a commit, `dry_run` supported). Also in the dashboard (Import plugin) and the CLI (`agentoven skills import`)
- **Tool authentication by reference** — a tool stores the name of a credential, not its value (`credential_ref`, `pkg/toolauth`); the gateway resolves it on every call, so rotating a credential needs no re-registration
- **Unapproved skills are unusable** — the gateway denies a tool whose skill is not accepted on each call and hides it from `tools/list`
- **Skill route guard** — an optional `SkillRouteGuard` lets an edition with roles decide who may register, approve or delete skills
- **CLI** — `agentoven skills catalog` and `import`
- **Example** — `examples/skills/firecrawl`

### 🎙️ Modalities
- **Gemini web modality** — the Gemini driver and realtime package handle the web modality; SDK helpers updated

### 🔧 Build
- CI, release workflow and the control-plane image build with **Go 1.27** (`go.mod` requires 1.26)

### 📦 Versioning
- Release line advanced to **0.9.0** for the control plane, Rust crates, dashboard, Python SDK and TypeScript SDK
- This release also carries work that landed after 0.8.6 and was not recorded here: the durable streaming harness, the kitchen skill registry and `agentoven skills` CLI, multimodal input, cascaded voice and the realtime relay, workspace guardrails that fail closed, and kitchen-scoped provider CRUD

### 🎙️ SDK: Modalities, Media and Voice
- **Provider modalities** — Python (`Modalities`, `AudioConfig`, `RealtimeConfig`, `CLEAR`) and TypeScript (`modalities()` builder) helpers for `config.modalities`, validated client-side with the server's rules; wired into new `create_provider` / `update_provider` (`createProvider` / `updateProvider`) plus `list_providers` / `get_provider`, which expose the effective `modalities`
- **Agent card** — `client.agent_card(name)` / `pro.agentCard(name)` expose `modalities`, with `supports(...)`
- **Cascaded voice** — `invoke(audio=..., voice_output=True, voice=...)` returns the transcript and decoded reply audio, with a save helper; `AudioModalityError` for an agent whose provider does not offer audio
- **Attachments** — images, PDFs, audio and video as typed `content_parts` on session messages (`send_session_message` / `sendSessionMessage`), from path, bytes or URL with MIME inference
- **Realtime tokens** — `realtime_token` / `realtimeToken` and token auth for browsers (`agentoven.v1` + `agentoven-token.<token>` subprotocols; Python `realtime(token=...)`, TypeScript `connectRealtime({ token })`); a guardrail close (1008) now surfaces as a `RealtimeError` with the reason
- **Docs** — "Modalities" sections in the Python and new TypeScript SDK READMEs

---

## [0.8.5-beta-3] — 2026-06-08

### 🔧 SDK Contract Hardening
- **Recipe bake payload alignment** — Rust core and Python native SDKs now send the server-expected envelope `{ "input": ... }` to `/api/v1/recipes/{recipeName}/bake`
- **Kitchen header compatibility** — Rust core, Python, and TypeScript clients now send both `X-Kitchen` and `X-Kitchen-Id` to avoid tenant-resolution drift across mixed middleware paths
- **Promotion payload fix in CLI** — `agentoven environment promote` now sends `agent_name`, `from_env`, and `to_env` to match the backend request contract

### 🧰 SDK Surface Parity
- **Python SDK parity expansion** — added scoped key lifecycle methods (list/create/get/revoke/usage/delete), credentials methods (list/create/delete), and license endpoints (`/license/status`, `/license/phone-home`)
- **Python robustness** — `list_agents()` now includes a REST fallback path when native typed decoding fails due API shape drift
- **TypeScript Pro client parity expansion** — added scoped key lifecycle methods, credentials methods, and license methods
- **TypeScript type alignment** — `ServerInfo` and `ScopedAPIKey` typings updated to match backend response shapes

### 📦 Versioning
- Release line advanced to **0.8.5-beta-3** for Rust and TypeScript artifacts
- Python package uses the PEP 440-equivalent prerelease version **0.8.5b3**

## [0.8.5-beta-1] — 2026-06-02

### 🔐 Recipe Approver Constraints
- **Per-step approver fields** — `Step` struct gains `approver_emails`, `approver_roles`, `approver_domain`, and `require_same_tenant` fields; recipe designers specify who may approve a `human_gate`, not the API-key holder
- **Engine enforcement** — `ApproveGateWithMetadata` validates the caller against the step's constraints; returns `ErrApproverUnauthorized` (HTTP 403) when the caller is not allowed
- **Same-tenant OIDC check** — when `require_same_tenant: true` and an OIDC issuer is configured, the approver's token issuer must match the configured OIDC provider's issuer URL
- **OIDC issuer propagation** — Pro server calls `engine.SetOIDCIssuer` after OIDC provider registration; issuer is extracted from `Identity.Claims["iss"]` per request
- **Cross-tenant allow-list** — callers explicitly listed in `approver_emails` bypass the same-tenant check, enabling external approvers with explicit opt-in

### 🎨 Dashboard Output Rendering
- **Smart output renderer** — step output panel now uses `SmartOutputRenderer` instead of raw `JSON.stringify`; prose fields (`text`, `response`, `result`, `content`, `summary`, etc.) render as readable paragraphs
- **Gate approval card** — `human_gate` completions render as a coloured approval/rejection card showing approver email, channel, resolved time, and comments
- **Collapsible complex values** — nested objects and arrays collapse to a summary row and expand inline on click
- **Key-value table** — scalar fields render as a clean two-column table rather than raw JSON

### 🛠 Internal
- `contracts.WorkflowService.ApproveGateWithMetadata` signature updated to include `approverIssuer` and return `(bool, error)`

---

## [0.8.0] — 2026-05-31

### 📈 Release 8 Observability Hardening
- **OTEL metrics runtime enabled** — control plane now initializes both tracer and meter providers; metrics are exported over OTLP alongside traces
- **Canonical telemetry instruments added** — HTTP request totals/failures/latency, provider call duration, token counters, cost counter, provider errors, audit event counters, guardrail block counters, compliance stream concurrency
- **Executor metrics emission** — every model-router turn now emits provider/model latency, token, and cost metrics for time-series analysis
- **Compliance stream metrics** — active SSE compliance stream connections are tracked as live up/down counters
- **Guardrail audit metrics** — persisted guardrail events now emit audit and blocked-operation counters

### 🧱 Collector + Sink Pipeline Alignment
- **Prometheus exporter enabled** — collector now exposes AgentOven metrics on `:8889` (`agentoven.*` namespace)
- **Multi-sink external pipelines** — opt-in OTLP HTTP forwarding pipelines for traces, metrics, and logs via `OTEL_SINK_ENDPOINT` + `OTEL_SINK_TOKEN`
- **Docker compose update** — collector Prometheus scrape port (`8889`) is published for local dashboards

### 🛡️ Consistency + Tech Debt Fixes
- **Trace/span tenant hardening** — trace and span detail endpoints now enforce kitchen scoping before returning data
- **Audit tenant source unification** — audit list/count now resolve kitchen from middleware context instead of raw request header reads
- **Audit contract compatibility** — audit API now includes `created_at` alias mapped from canonical `timestamp` to keep older dashboard consumers stable
- **Audit filter parity** — `count` endpoint now supports the same `action`, `user_id`, and `resource` filters as `list`
- **Stream relay robustness** — fixed missing scanner error check in managed stream relay path

## [0.7.0] — 2026-05-14

### 🤝 Framework-Native Managed Agents
- **`runtime` field on Agent** — `agentoven` (default) | `langchain` | `langgraph` | `crewai` | `custom`; AgentOven still owns lifecycle, tracing, guardrails, and provider management — only the LLM loop moves to the user's process
- **`entrypoint` field on Agent** — shell command for user's process (local mode); Docker CMD override (docker mode); K8s container command (k8s mode)
- **`IsFrameworkNative()`** helper — routes InvokeAgent / TestAgent / A2A `tasks/send` to `proxyToProcess()` instead of the Go executor
- **`proxyToProcess()`** — opens OTel `agent.run` span, POSTs to `{process.endpoint}/invoke`, stores Trace record; 30-second timeout; input/output guardrails still apply
- **Richer env injection** — `AGENT_RUNTIME`, `AGENT_TOOLS_JSON`, `AGENT_PROMPT_TEMPLATE`, `AGENT_DATA_SOURCES_JSON`, `AGENTOVEN_CONTROL_PLANE_URL` injected by ProcessManager
- **`agentoven.runtime` Python SDK module** — `AgentOvenRuntime` (reads env vars, builds LLM + MCP tools), `AgentOvenServer` (FastAPI, prints `AGENT_READY`, serves `/invoke` + `/status` + `/.well-known/agent-card.json`), `LangChainAdapter`, `LangGraphAdapter`, `serve()` convenience entry point
- **LangGraph → Recipe mapping** — recommended pattern: LangGraph nodes → Recipe `agent` steps; `interrupt_before` → `human_gate` steps (no engine changes needed)
- **Dashboard** — runtime dropdown + entrypoint field + SDK install snippet in AgentForm (mode=managed only)
- **ADR-0017** — framework-native managed agents

---

## [0.5.2] — 2026-03-16

### 🚀 Declarative Agent Management
- **`agentoven apply -f`** — new CLI command for declarative agent, recipe, and tool registration from YAML/JSON/TOML manifests
- **Multi-document YAML** — single file can define agents, recipes, and tool sets separated by `---`
- **`--dry-run` flag** — validate manifests without applying changes
- **`--from` flag on `agent register`** — register agents from definition files (YAML/JSON/TOML)
- **`--from` flag on `recipe create`** — now actually parses steps from files (was a stub)

### 🔧 Bulk Tool Registration
- **`POST /api/v1/tools/bulk`** — new endpoint for registering multiple MCP tools in a single request
- **`bulk_add_tools()`** — added to Rust `AgentOvenClient` SDK
- **Input validation** — `RegisterAgent` requires non-empty name; `RegisterMCPTool` validates name and transport enum

### 🏗️ Workflow Engine: All 6 Agentic Patterns
- **Chaining** — sequential step execution with data flow
- **Parallelization** — concurrent fan-out/fan-in execution
- **Routing** — expression-based conditional branching (via `expr-lang/expr`)
- **Orchestrator-Worker** — hierarchical delegation pattern
- **Evaluator-Optimizer** — iterative refinement loops
- **Autonomous** — self-directing agent loops with exit conditions

### 🔐 Pluggable Auth (Release Seven)
- **AuthProvider interface** — pluggable authentication chain (API keys, service accounts, HMAC-signed tokens)
- **ISS-022 CORS fix** — env-configurable origins, no credentials with wildcard
- **ISS-021 Tier enforcer** — exact path matching replaces `strings.Contains`

### 🌐 Community & Docs
- **Discord invite** — added across README, landing page navbar, and footer
- **"Why Us" section** — competitive comparison on landing page (vs LangChain, CrewAI, Portkey)
- **CLI docs updated** — `agentoven apply`, `--from` flags documented
- **ADR-0014** — Microsoft MCP Gateway as Pro-only upstream provider

### 📦 Model
- **`MCPUpstream` struct** — data model for Microsoft MCP Gateway integration (Pro, ADR-0014)

---

## [0.5.1] — 2026-03-04

### 🧠 Context Window Management & Prompt Caching
- **ContextBudgetReport** — every session response now includes token utilization metrics (budget, used, remaining, utilization %)
- **Sliding context window** — `SendSessionMessage` trims history to 80% of model context window, prepends summary of dropped turns
- **Prompt caching** — `CacheControl` on `ChatMessage`, `EnableCaching` on `RouteRequest`, `MarkCacheBreakpoints` for Anthropic-style ephemeral breakpoints
- **Cache metrics** — `CacheHits`, `CachedTokens`, `CacheCreation`, `CacheSavingsUSD` on `TokenUsage`
- **Shared `ctxwindow` package** — `EstimateTokens`, `TrimToSlidingWindow`, `BuildReport`, `MarkCacheBreakpoints`, `FormatSummaryMessage`

### 🧹 Session Lifecycle
- **ExpiryJanitor** — background goroutine sweeps expired/idle sessions every 5 min (2h idle timeout)
- **Wired into Server lifecycle** — starts on boot, stops on graceful shutdown

### 🔒 ADR Hygiene
- **ADR-0008, 0009, 0010 redacted** — removed Pro implementation details from OSS ADRs to prevent code leakage
- **Pro ADR-0005, 0006 created** — moved enterprise content (RBAC matrix, ABAC policies, compliance validators) to Pro repo

### 📦 Housekeeping
- **Homebrew formula** — updated license from MIT to Apache-2.0, bumped tag URL
- **Go config default** — fixed stale version constant (was 0.3.0)

## [0.5.0] — 2026-03-03

### 📜 License Change
- **Switched from MIT to Apache 2.0** — adds trademark protection, patent grant, and NOTICE file requirement
- **Added NOTICE file** — copyright attribution, trademark notice, AI code generation notice
- **Added .github/AI-POLICY.md** — comprehensive list of Pro-only interfaces that should not be AI-generated
- **Updated all manifests** — Cargo.toml, pyproject.toml, package.json, README badge, CONTRIBUTING.md

---

## [0.4.3] — 2026-03-03

### 🖥️ CLI: Local Server & Config Management (Release Nine)

#### `agentoven local` — On-Demand Local Server
- **Docker-first** — `agentoven local up` auto-pulls `ghcr.io/agentoven/agentoven` + PostgreSQL, starts in containers
- **Binary fallback** — `agentoven local up --binary` downloads pre-built Go binary from GitHub releases (no Docker needed)
- **Lifecycle commands** — `up`, `down`, `status`, `logs`, `reset` for full server lifecycle management
- **Auto-configures CLI** — after startup, the CLI points at `localhost:8080` automatically
- **Memory-only mode** — `--no-pg` flag for quick ephemeral testing without PostgreSQL
- **Cross-platform** — supports macOS (arm64/amd64), Linux (arm64/amd64), Windows

#### CLI Config & Pro Gating
- **`agentoven config`** — `set-url`, `set-key`, `set-kitchen`, `show` subcommands; config persisted at `~/.agentoven/config.toml`
- **`agentoven use <kitchen>`** — switch active kitchen with access verification (401/403/404 handling)
- **`agentoven login`** — Pro-only; community users directed to `config set-key`
- **Runtime Pro gating** — CLI discovers features from `GET /api/v1/info`; Pro commands (`environment`, `test-suite`, `service-account`) show upgrade message on community servers
- **Kitchen CRUD** — `agentoven kitchen create` / `delete` subcommands
- **Enhanced status** — `agentoven status` shows server edition, version, URL, kitchen

#### Server Info & License
- **`GET /api/v1/info`** endpoint (OSS) — returns edition, features, limits, auth config
- **Pro ServerInfo override** — license-derived features, limits, auth providers
- **`GET /api/v1/license/status`** endpoint (Pro) — license validity, expiry, plan
- **Phone-home client** (Pro) — periodic license validation with usage metering and revocation detection
- **Pro requires PostgreSQL** — removed in-memory fallback from Pro binary

---

## [0.4.1] — 2026-02-28

### 🛡️ Guardrails Enforcement

- **Input guardrails before status check** — `InvokeAgent` handler now evaluates input guardrails before checking agent status, ensuring bad input is rejected regardless of agent state (security-first)
- **Guardrails on TestAgent endpoint** — `POST /agents/{name}/test` (Simple mode in dashboard) now evaluates both input and output guardrails; previously it bypassed guardrails entirely

---

## [0.4.0] — 2026-02-28

### 🤖 Agentic Behaviour & Sliding Context (Release Eight)

#### Agentic  Behavior
- **AgentBehavior enum** — `reactive` (single-turn) and `agentic` (multi-turn, tool use) modes
- **ReasoningStrategy enum** — `react` (Reason + Act), `plan-and-execute`, `reflexion`
- **Agent model fields** — `Behavior`, `ContextBudget`, `SummaryModel`, `ReasoningStrategy`
- **Dashboard UI** — purple-bordered Agent Behavior card in both create and edit forms with conditional agentic fields
- **Agent card badge** — amber "agentic" badge on agent list cards

#### Sliding Context Window
- **3-tier context management** — system prompt (never compressed) + summary buffer (compressed older messages) + recent window (most recent N messages)
- **Token budget estimation** — chars/4 heuristic with per-message overhead
- **Automatic summarization** — calls Model Router with SummaryModel to compress conversation history when context budget exceeded
- **Fallback truncation** — graceful degradation when no summary model available

#### Native Tool Calling
- **RouteRequest.Tools** populated with `[]ToolDefinition` for managed agents
- **ToolChoice: "auto"** — lets the model decide when to call tools
- **Prefer native ToolCalls** — `extractToolCalls()` prefers `RouteResponse.ToolCalls` over text parsing
- **FinishReason-aware** — checks `finish_reason == "tool_calls"` for reliable detection

#### Agent Delegation
- **`agentoven.delegate` virtual tool** — enables agents to invoke other agents in the same kitchen
- **Recursive execution** — managed target agents run through the same Executor
- **Kitchen-scoped discovery** — target agent lookup validates existence and ready status

#### Session Integration
- **SessionStore in Executor** — sessions loaded/created/persisted across agentic turns
- **Session-aware context** — sliding context builds from session message history
- **ExecutionTrace.SessionID** — traces linked to sessions for observability

---

## [0.3.2] — 2026-02-25

### 🔐 Pluggable Auth & Security Hardening (Release Seven)

#### Authentication Architecture (OSS)
- **AuthProvider interface** + **AuthProviderChain** in `pkg/contracts/auth.go`
- **Identity context helpers** (`SetIdentity`/`GetIdentity`) in `pkg/middleware/identity.go`
- **ProviderChain** — walks providers in priority order (internal/auth/chain.go)
- **APIKeyProvider** — wraps existing API key logic as pluggable AuthProvider
- **ServiceAccountProvider** — HMAC-SHA256 signed tokens via `X-Service-Token` header
- **AuthMiddleware** — replaces old `APIKeyAuth`, uses pluggable provider chain

#### Security Fixes
- **ISS-022** — CORS origins now env-configurable (`AGENTOVEN_CORS_ORIGINS`), no credentials with wildcard
- **ISS-023** — BakeAgent JSON decode error now checked + returns 400 for malformed JSON
- **ISS-021** — Tier enforcer uses exact path matching instead of `strings.Contains`

#### Bug Fixes
- **DeleteAgent handler** — returns 404 (not 500) when agent doesn't exist
- **Memory store DeleteAgent** — returns `ErrNotFound` for non-existent agents
- **Dashboard api.ts** — guards against `res.json()` on 204 No Content responses
- **Dashboard Agents.tsx** — catches all error types (not just `APIError`), adds toast notifications

#### Testing
- Added `handlers_test.go` — 10 unit tests for HTTP handler layer
- Added `sdk/python/tests/test_agent_crud.py` — 7 integration tests for Python SDK CRUD lifecycle

#### Enterprise (Pro)
- `getUserFromContext()` reads Identity from auth chain context
- SSO fail-open closed (ISS-019) — rejects when enabled but not configured
- RBAC context wired (per-route enforcement deferred to R8)

---

## [0.3.1] — 2026-02-24

### 🖥️ CLI Overhaul — Full Control Plane Parity

The CLI has been completely rewritten to cover all ~90 control plane API endpoints. Previously 19 subcommands with many placeholders, now **55+ subcommands** across 13 command groups — all wired to real API calls.

#### New Command Groups

- **`agentoven provider`** — 7 subcommands: list, add, get, update, remove, test, discover
- **`agentoven tool`** — 5 subcommands: list, add, get, update, remove (with `--schema-file` support)
- **`agentoven prompt`** — 7 subcommands: list, add, get, update, remove, validate, versions
- **`agentoven session`** — 6 subcommands: list, create, get, delete, send, chat (interactive REPL)
- **`agentoven kitchen`** — 4 subcommands: list, get, settings, update-settings
- **`agentoven rag`** — 2 subcommands: query (5 strategies), ingest (with progress bar)

#### Enhanced Commands

- **`agentoven agent`** — expanded from 8 to **15 subcommands**: added update, delete, recook, invoke, config, card, versions. Register now supports dual-mode (TOML config file **or** direct CLI flags with `--mode`, `--model-provider`, `--guardrail`, etc.)
- **`agentoven recipe`** — expanded from 4 to **7 subcommands**: added get, delete, approve. All handlers now call real API endpoints.
- **`agentoven trace`** — expanded from 3 to **4 subcommands**: added audit. All handlers now call real API endpoints with structured table output.

#### Core SDK Updates

- **`AgentMode`** enum — `Managed` (AgentOven executor) vs `External` (A2A proxy)
- **`Guardrail`** struct — kind, stage, config fields for the guardrails engine
- **12 new Agent fields** — model_provider, model_name, backup_provider, backup_model, system_prompt, max_turns, skills, guardrails, a2a_endpoint, mode, etc.
- **4 new IngredientKind variants** — Observability, Embedding, VectorStore, Retriever
- **`AgentOvenClient`** — expanded from ~19 to **59 HTTP client methods** covering all control plane endpoints

### 📦 Version Bumps

| Package | Previous | Now |
|---------|----------|-----|
| `a2a-ao` (crate) | 0.3.0 | 0.3.1 |
| `agentoven-core` (crate) | 0.3.0 | 0.3.1 |
| `agentoven-cli` (crate) | 0.3.0 | 0.3.1 |
| `agentoven` (PyPI) | 0.3.0 | 0.3.1 |
| `@agentoven/sdk` (npm) | 0.3.0 | 0.3.1 |

---

## [0.3.0] — 2026-02-22

### 🧠 Model Catalog & Intelligence

- **Live Model Catalog** — enriched capability database auto-populated from LiteLLM model metadata + provider discovery. Lists context windows, costs, supported features (tools, vision, streaming, JSON mode, thinking).
- **ModelDiscoveryDriver interface** — providers can implement `DiscoverModels()` to list available models at runtime. OpenAI and Ollama discovery drivers ship built-in.
- **LiteLLM Proxy Driver** — first-class `litellm` provider kind. Point AgentOven at any LiteLLM proxy and get unified routing across 100+ LLM providers.
- **Catalog API endpoints** — `GET /api/v1/catalog`, `GET /api/v1/catalog/{model_id}`, `POST /api/v1/catalog/refresh`, `POST /api/v1/catalog/discover/{provider}`, `GET /api/v1/catalog/discovery-drivers`.

### 🔄 Session Management

- **Multi-turn sessions** — create sessions per agent with conversation memory, token/cost tracking, and configurable max turns.
- **Session API endpoints** — `POST /agents/{name}/sessions`, `GET /agents/{name}/sessions`, `GET /agents/{name}/sessions/{id}`, `DELETE /agents/{name}/sessions/{id}`, `POST /agents/{name}/sessions/{id}/messages`.
- **SessionStore interface** — pluggable storage with in-memory implementation shipping by default.

### 🤖 Agent Enhancements

- **A2A Agent Card** — `GET /agents/{name}/card` returns an A2A-compatible agent card with capabilities, skills, and supported input/output content types.
- **Semver agent versioning** — agents now track semantic versions. Re-cook bumps the patch version and preserves history.
- **Re-cook lifecycle** — edit a ready agent → re-cook → auto-bump version → re-validate → re-bake.
- **Rewarm lifecycle** — cooled agents can be rewarmed back to ready status.
- **Integration panel (Dashboard)** — the "Invoke" button on agent cards is replaced with an "Integrate" button showing curl, CLI, and Python SDK commands for all 3 endpoints (test, invoke, sessions).

### 🔐 Pluggable Authentication (Release 7)

- **AuthProvider interface** — extensible authentication with `AuthProviderChain` that walks providers in priority order.
- **APIKeyProvider** — wraps existing API key auth as a pluggable provider.
- **ServiceAccountProvider** — HMAC-SHA256 signed tokens via `X-Service-Token` header for agent-to-agent and CI/CD auth.
- **AuthMiddleware** — replaces legacy `APIKeyAuth`, supports public path exemptions, `AGENTOVEN_REQUIRE_AUTH` env var.

### 🛡️ Security Fixes

- **ISS-022**: CORS origins now configurable via `AGENTOVEN_CORS_ORIGINS` (was hardcoded `*` with credentials).
- **ISS-023**: BakeAgent JSON decode errors now return 400 (was silently ignored).
- **ISS-021**: Tier enforcer uses exact path matching (was substring `strings.Contains`).

### 🖥️ Dashboard

- **Model Catalog page** — browse all discovered models with provider filter, capability badges, cost display.
- **Embeddings / VectorStore health fix** — health endpoints now return 200 with per-driver status (was 503 crashing dashboard).
- **Agent card improvements** — mode badge (managed/external), version display, re-cook and rewarm buttons.

### 🏗️ Infrastructure

- **Enriched RouteRequest** — supports `response_format`, `top_p`, `frequency_penalty`, `presence_penalty`, `stop`, `seed`, `user`, `tools`, `tool_choice`.
- **Enriched ChatMessage** — supports `tool_calls`, `tool_call_id`, `name` fields for full tool-calling flows.
- **RouteResponse** — includes `usage` (prompt/completion/total tokens, estimated cost), `model`, `provider`, `trace_id`, `finish_reason`.
- Dashboard built into Go binary — `agentoven-server` serves SPA from embedded `dashboard/dist/`.

### 📦 Version Bumps

| Package | Previous | Now |
|---------|----------|-----|
| `a2a-ao` (crate) | 0.2.3 | 0.3.0 |
| `agentoven-core` (crate) | 0.2.3 | 0.3.0 |
| `agentoven-cli` (crate) | 0.2.3 | 0.3.0 |
| `agentoven` (PyPI) | 0.1.0 | 0.3.0 |
| `@agentoven/sdk` (npm) | 0.1.0 | 0.3.0 |
| Dashboard | 0.2.3 | 0.3.0 |
| Control Plane (Go) | 0.2.2 | 0.3.0 |

---

## [0.2.3] — 2026-01-15

### Added
- PicoClaw IoT integration (A2A adapter, heartbeat monitor, chat gateway manager)
- Docker multi-platform images → GHCR
- npm publish pipeline (napi-rs 6-target matrix)
- Custom domains: agentoven.dev + docs.agentoven.dev

## [0.2.0] — 2025-12-01

### Added
- Initial release with A2A + MCP protocol support
- Rust CLI (13 commands), Go control plane, Python SDK, TypeScript SDK
- Model Router (OpenAI, Azure OpenAI, Anthropic, Ollama)
- MCP Gateway (JSON-RPC 2.0, SSE)
- Workflow Engine (DAG, human gates, retries)
- RAG pipeline (5 strategies), embeddings, vector stores
- Prompt management, notifications, retention engine
- Dashboard (12 pages)
