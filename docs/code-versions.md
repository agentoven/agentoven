# Code versions and variables

An agent that runs code of its own (a LangGraph, LangChain, Deep Agents or CrewAI graph, or custom code) is
deployed as a **version**. Deploying stores the code; it does not start anything. New runs use the agent's
**current** version, and a run stays on the version it started on.

## Deploy

From a folder:

```bash
agentoven deploy my-agent ./my-agent
```

From a public repository (the branch is resolved to a commit now, and that commit is the version):

```bash
agentoven deploy my-agent --git https://github.com/acme/my-agent --ref main
```

The CLI packs the folder without `.git`, `__pycache__`, `.venv` and desktop metadata files. The same files
always give the same digest, so deploying unchanged code makes no new version. A failed clone fails the deploy.
Addresses must be `https` with no user or token in them.

Limits: 50 MiB compressed, 200 MiB uncompressed, 10,000 files. Links and special files are refused.

## The manifest

`agentoven.yaml` (or `agentoven.yml`, `agentoven.json`) at the root of the code says how to start it and what
it needs:

```yaml
entrypoint: python agent.py
framework: langgraph        # langgraph, langchain, deepagents, crewai or custom
variables:
  - name: ORDERS_URL
    required: true
    description: Where the order service is
```

The code reads its variables as ordinary environment variables.

## Versions

```bash
agentoven code list my-agent          # versions, the current one, runs still waiting on each
agentoven code activate my-agent 3    # new runs use version 3
agentoven code delete my-agent 1
```

The first version deployed becomes current. Activating a version is refused while a variable it declares as
`required` has no value. A version is kept while it is current or a run that started on it has not finished.

## Variables

```bash
agentoven vars set my-agent ORDERS_URL=https://orders.internal
agentoven vars list my-agent
agentoven vars unset my-agent ORDERS_URL
```

Variables are plain values. The community edition stores no secrets: code that declares a variable as
`secret: true` is refused at deploy, and a value that names a secret (`secret://`, `vault://` and the like) is
refused.

## API

| Route | |
|---|---|
| `POST /api/v1/agents/{name}/code` | upload a `tar.gz` body as a new version |
| `POST /api/v1/agents/{name}/code/git` | `{"repo_url", "ref"}` |
| `GET /api/v1/agents/{name}/code` | versions, `current`, `runs_waiting` per version |
| `GET /api/v1/agents/{name}/code/{n}` | one version |
| `POST /api/v1/agents/{name}/code/{n}/activate` | make it current |
| `DELETE /api/v1/agents/{name}/code/{n}` | delete it |
| `GET`, `PUT /api/v1/agents/{name}/variables` | the agent's variables |

The SDKs have the same calls: Python `upload_code`, `deploy_code_from_git`, `list_code_versions`,
`activate_code_version`, `delete_code_version`, `get_variables`, `set_variables`, and TypeScript the same in
camelCase.

Versions are kept under the data directory (`AGENTOVEN_DATA_DIR/code`), for one control plane.
