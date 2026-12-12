# ADR-0045: Connection-style SDKs and one list of pending approvals

- **Status:** Accepted — built (2026-11-26); audited against the code 2026-12-12.
- **Pro companion:** agentoven-pro ADR-0063 (device-style signing)

## Context

The SDK is how an application talks to agents on AgentOven. An integrator should call a method and get a
result. They should not have to parse server-sent events, poll tasks, or wire notifications to find out that
a person has to approve something. Today the SDKs offer flat calls that take a session id every time, only
task events are streamed, and nothing answers "what is waiting for a person in this run or this session?".

Two facts about the server shaped the design:

1. A run waits for a person in two different places. A recipe's human gate is an approval record. A tool
   approval, a budget pause or a stall pause of an agent run lives only in the run journal.
   `GET /api/v1/approvals` shows the first and filters by status only.
2. `POST /agents/{agent}/sessions/{id}/messages` routes straight to the model. It runs no tools, so it never
   pauses. A session that can reach an approval has to send through `/invoke` with `session_id`.

## Decision

### 1. Sessions belong to a kitchen and an agent

`/invoke`, `/invoke/stream` and `POST /tasks` took any `session_id` and loaded it by id alone, so a caller who
knew another kitchen's session id got that conversation into the model's context and appended to it. Now a
session that belongs to another kitchen or another agent answers 404, and the executor ignores it as well. A
session that is no longer active, or has used its `max_turns`, answers 409, as the session message route
already did.

### 2. `GET /api/v1/approvals/pending`

One list over both places, filtered by `run_id`, `session_id`, `agent`, `gate` and `limit`.

- Gates: `tool_approval`, `budget_extension`, `resume_guidance`, `recipe_gate`.
- `run_id` of a recipe run includes the gates of its sub-recipe runs. A recipe run has no session, so
  `session_id` matches agent runs only.
- What is being asked (tool arguments, gate inputs) is content. A reader who may not read trace content gets
  the item without `details` and with `content_withheld: true`.
- Each item says how it is decided (`decide.path`, and whether a note travels as `note` or `comments`) and
  whether this server requires a signature.

There is **no new decision route**. Every decision goes to the route that already exists for its gate, so the
signing check, the approver rules and Pro's fail-closed audit of decision routes apply unchanged.

Not in this list: promotion, skill, bot-action and legal-hold approvals. They are operator decisions with
their own queues.

### 3. `GET /api/v1/runs/{runId}`

Where a run stands: `running`, `paused`, `completed`, `failed`, `cancelled` or `stalled`, what it is waiting
for, and, once it has finished, its answer. It exists so a caller whose run was approved by somebody else
(in the dashboard or in chat) can still collect the result. The answer passes the agent's output guardrails,
and it is shown to a reader who may read content or to the person who started the run.

### 4. The SDK shape

The same hierarchy in Python, TypeScript and Rust, mirrored by the CLI:

| ADO.NET | AgentOven |
|---|---|
| connection string | `connect(url, kitchen=, api_key= or token=)` |
| `using connection` | `with` / `await using` |
| command | `conn.agent("support").run(input)` |
| data reader | `agent.stream(input)` |
| unit of work | `with agent.session() as s:` then `s.send(text)` |

- `run` and `send` return when the run **finishes or pauses for a person**. A paused result lists its
  approvals and can be approved or rejected. `wait()` blocks until somebody decides, here or elsewhere.
- `on_approval` set once on the connection answers pauses inline: approve, reject, or leave it for others.
- `on_sign` is called only when the server requires a signature. The SDK asks for the challenge, gets the
  password (local accounts) or starts the device flow (single sign-on), and sends the token. A machine
  credential cannot sign; that is the server's rule and the SDK does not soften it.
- The existing flat calls keep working.

### 5. CLI

`agentoven connect <url>`, `agent run <name> "<input>"`, `session open <agent>`,
`session send <agent> <id> --message`, `session approvals <id>`, `run status|wait|approvals <id>`, and
`approvals list|show|approve|reject|watch` with `--run`, `--session`, `--agent` and `--gate`. `approvals list`
now lists what is waiting; Pro's view of announced requests is `approvals list --announced`.

### 6. Where a run waits while its request is open

A native agent's process keeps no conversation, so a call that names a stored session now runs on the control
plane's own loop. A framework agent stays with its process. It calls its own tools, which ADR-0044 does not cover, so they are not
gated. A tool call that a native agent's runner process makes and that needs approval is held while the request
stays open. The held run now carries the caller's `session_id` (it travels in the tool
broker's run token) and `run_id` matches the calling run, and the SDKs look for holds while a request is open,
so a held call comes back as a paused run like any other.

## Consequences

- An application can integrate with approvals without knowing which kind of pause it hit.
- Listing pending approvals reads the journal of every unfinished run in the kitchen. That is fine at today's
  volumes; a journal that keeps the session id and pause in its summary avoids most of the reads, and a
  database journal should index them if this list becomes hot.
- A caller that continued a completed or exhausted session through `/invoke` now gets 409.

## Not decided here

- A .NET SDK. `agentoven/dotnet-sdk` holds only a README. The same shape maps onto ADO.NET directly.

- Signing in to the SDK or CLI with single sign-on. `connect` takes an API key or a person's token. An
  interactive login is a separate feature with its own phishing risks.
- An alert feed (alert rules, budget alerts). It belongs to the operator surface.
