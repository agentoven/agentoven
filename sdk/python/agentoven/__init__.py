"""
AgentOven Python SDK — enterprise agent orchestration.

The tastiest way to manage your AI agents. 🏺

Use agents:
    from agentoven import connect

    with connect("http://localhost:8080", api_key=KEY) as conn:
        with conn.agent("support").session() as s:
            print(s.send("Hello").output)

Build agents:
    from agentoven import Agent, Ingredient, Recipe, Step, AgentOvenClient

    agent = Agent("summarizer", ingredients=[
        Ingredient.model("gpt-4o", provider="azure-openai"),
        Ingredient.tool("doc-reader", protocol="mcp"),
    ])

    client = AgentOvenClient()
    client.register(agent)
    client.bake(agent)
"""

from agentoven._native import (
    Agent,
    AgentStatus,
    AgentOvenClient as _NativeClient,
    Branch,
    Ingredient,
    IngredientKind,
    Recipe,
    Step,
)
from agentoven import flow, refcheck
from agentoven.agents import AgentBuilder
from agentoven.flow import Flow, FlowError
from agentoven.blobs import Blob, Blobs
from agentoven.documents import Documents
from agentoven.client import (
    BUDGET_PERIODS,
    BUDGET_UNITS,
    CACHE_MODES,
    KITCHEN_ROLES,
    LIMIT_SCOPES,
    PERSON_ROLES,
    SIGNING_GATES,
    SIGNING_TOKEN_HEADER,
    TRIGGER_DELIVERY_STATUSES,
    TRIGGER_KINDS,
    sign_webhook,
    AgentOvenAPIError,
    ProFeatureRequired,
    AgentOvenClient,
    AudioModalityError,
    BudgetExceededError,
    ConfigurationError,
    DatasetExport,
    OidcSigningRequired,
    RateLimitedError,
    RealtimeToken,
    budget_record_id,
)
from agentoven.media import Attachment, AudioClip, AudioInput, InvokeResult
from agentoven.modalities import (
    CLEAR,
    AgentCard,
    AudioConfig,
    Modalities,
    ModalitiesError,
    ModalityConfig,
    Provider,
    ProviderUpdate,
    RealtimeConfig,
    validate_modalities,
)
from agentoven.realtime import RealtimeError, RealtimeEvent, RealtimeSession
from agentoven.connection import (
    AgentRef,
    Approval,
    Approve,
    Connection,
    Reject,
    Run,
    RunStream,
    Session,
    SignatureRequired,
    SignPrompt,
    StreamEvent,
    StreamInterrupted,
    connect,
)

__all__ = [
    # The connection-style API: connect, run agents, decide what pauses them (see agentoven.connection)
    "connect",
    "Connection",
    "AgentRef",
    "Session",
    "Run",
    "RunStream",
    "StreamEvent",
    "Approval",
    "Approve",
    "Reject",
    "SignPrompt",
    "SignatureRequired",
    "StreamInterrupted",
    "Blob",
    "Blobs",
    "Documents",
    # Full client (OSS + Pro REST coverage) — use this in new code
    "AgentOvenClient",
    "AgentOvenAPIError",
    "ProFeatureRequired",
    "AudioModalityError",
    "ConfigurationError",
    "OidcSigningRequired",
    "RateLimitedError",
    "BudgetExceededError",
    "budget_record_id",
    "BUDGET_UNITS",
    "BUDGET_PERIODS",
    "LIMIT_SCOPES",
    "CACHE_MODES",
    "DatasetExport",
    "RealtimeToken",
    "KITCHEN_ROLES",
    "PERSON_ROLES",
    "SIGNING_GATES",
    "SIGNING_TOKEN_HEADER",
    "TRIGGER_DELIVERY_STATUSES",
    "TRIGGER_KINDS",
    "sign_webhook",
    "RealtimeError",
    "RealtimeEvent",
    "RealtimeSession",
    # Reference checks: what a configuration names must exist in the kitchen (see agentoven.refcheck)
    "AgentBuilder",
    "refcheck",
    # Recipes built the way the dashboard builds them (see agentoven.flow)
    "Flow",
    "FlowError",
    "flow",
    # Modalities, media and voice
    "AgentCard",
    "Attachment",
    "AudioClip",
    "AudioConfig",
    "AudioInput",
    "CLEAR",
    "InvokeResult",
    "Modalities",
    "ModalitiesError",
    "ModalityConfig",
    "Provider",
    "ProviderUpdate",
    "RealtimeConfig",
    "validate_modalities",
    # Data types
    "Agent",
    "AgentStatus",
    "Branch",
    "Ingredient",
    "IngredientKind",
    "Recipe",
    "Step",
    # Native client (OSS-only, kept for backwards compat)
    "_NativeClient",
]

__version__ = "0.10.0"
