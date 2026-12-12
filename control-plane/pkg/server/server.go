// Package server provides the public entry point for initializing the
// AgentOven control plane server.
//
// This package exists in pkg/ (not internal/) so that the enterprise repo
// (agentoven-pro) can import it and compose the full server with Pro overrides.
//
// Usage (OSS):
//
//	srv, err := server.New(ctx)
//	http.ListenAndServe(":8080", srv.Handler)
//
// Usage (Pro):
//
//	srv, err := server.New(ctx)
//	proHandler := tierEnforcer.Middleware(srv.Handler)
//	http.ListenAndServe(":8080", proHandler)
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/agentoven/agentoven/control-plane/internal/worker"
	"os"
	"path/filepath"
	"strings"
	"time"

	"net/http"

	"github.com/agentoven/agentoven/control-plane/internal/api"
	"github.com/agentoven/agentoven/control-plane/internal/api/handlers"
	aoauth "github.com/agentoven/agentoven/control-plane/internal/auth"
	"github.com/agentoven/agentoven/control-plane/internal/catalog"
	"github.com/agentoven/agentoven/control-plane/internal/config"
	"github.com/agentoven/agentoven/control-plane/internal/embeddings"
	grails "github.com/agentoven/agentoven/control-plane/internal/guardrails"
	"github.com/agentoven/agentoven/control-plane/internal/integrations/picoclaw"
	"github.com/agentoven/agentoven/control-plane/internal/mcpgw"
	"github.com/agentoven/agentoven/control-plane/internal/notify"
	"github.com/agentoven/agentoven/control-plane/internal/process"
	ragpkg "github.com/agentoven/agentoven/control-plane/internal/rag"
	"github.com/agentoven/agentoven/control-plane/internal/retention"
	modelrouter "github.com/agentoven/agentoven/control-plane/internal/router"
	"github.com/agentoven/agentoven/control-plane/internal/secretref"
	"github.com/agentoven/agentoven/control-plane/internal/sessions"
	"github.com/agentoven/agentoven/control-plane/internal/store"
	"github.com/agentoven/agentoven/control-plane/internal/telemetry"
	"github.com/agentoven/agentoven/control-plane/internal/toolbroker"
	"github.com/agentoven/agentoven/control-plane/internal/vectorstore"
	"github.com/agentoven/agentoven/control-plane/internal/workflow"
	"github.com/agentoven/agentoven/control-plane/pkg/a2aauth"
	"github.com/agentoven/agentoven/control-plane/pkg/agentexec"
	"github.com/agentoven/agentoven/control-plane/pkg/blobstore"
	"github.com/agentoven/agentoven/control-plane/pkg/contracts"
	"github.com/agentoven/agentoven/control-plane/pkg/models"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog/log"
)

// Config is the public configuration for the control plane server.
type Config struct {
	Port         int
	Version      string
	OTELEnabled  bool
	OTELEndpoint string
	ServiceName  string
}

// Server holds the initialized AgentOven control plane.
type Server struct {
	// Handler is the HTTP handler with all routes and middleware.
	Handler http.Handler

	// Mux is the underlying chi router, exposed so Pro can mount
	// additional routes (e.g. /api/v1/test-suites) without forking.
	// Use Mux.Route("/api/v1/...", func(r chi.Router) { ... }) to add routes.
	Mux *chi.Mux

	// Store is the data store (in-memory for OSS).
	// Exposed so Pro can use it in TierEnforcer and other middleware.
	Store store.Store

	// Router is the model router instance.
	// Exposed so Pro can call RegisterDriver() to add enterprise drivers.
	Router *modelrouter.ModelRouter

	// MCPGateway dispatches tool calls to the kitchen's registered MCP tools.
	// Exposed so Pro can forward a scenario episode's live tool calls through
	// the same path production uses.
	MCPGateway agentexec.ToolGateway

	// Notifier is the notification service.
	// Exposed so Pro can call RegisterDriver() to add Slack, Teams, etc.
	Notifier *notify.Service

	// Handlers is the HTTP handler collection.
	// Exposed so Pro can swap PromptValidator or other dependencies.
	Handlers *handlers.Handlers

	// RAGHandlers holds RAG/embedding/vectorstore HTTP handlers.
	RAGHandlers *handlers.RAGHandlers

	// EmbeddingRegistry holds registered embedding drivers.
	// Exposed so Pro can call Register() to add enterprise drivers.
	EmbeddingRegistry *embeddings.Registry

	// VectorStoreRegistry holds registered vector store drivers.
	// Exposed so Pro can call Register() to add enterprise drivers.
	VectorStoreRegistry *vectorstore.Registry

	// RAGRegistry holds registered RAG service providers.
	// The built-in pipeline registers automatically. External systems
	// (LlamaIndex, Haystack, etc.) can be registered at runtime or via API.
	// Exposed so Pro can register enterprise RAG providers.
	RAGRegistry *ragpkg.Registry

	// Config is the server configuration.
	Config *Config

	// Port is the port the server should listen on.
	Port int

	// RetentionJanitor runs periodic data retention cleanup.
	RetentionJanitor *retention.Janitor

	// PlanResolver resolves Kitchen → PlanLimits.
	// Exposed so Pro can replace with license-aware resolver.
	PlanResolver contracts.PlanResolver

	// TierEnforcer is HTTP middleware for quota enforcement.
	// OSS: no-op pass-through. Pro: checks plan limits.
	TierEnforcer contracts.TierEnforcer

	// AuthChain is the pluggable authentication provider chain.
	// OSS registers API key + service account providers.
	// Pro adds OIDC, SAML, LDAP, mTLS providers via RegisterProvider().
	AuthChain *aoauth.ProviderChain

	// Catalog is the live model capability database.
	// Exposed so Pro can trigger refreshes or register custom models.
	Catalog *catalog.Catalog

	// SecretResolver resolves k8s:// and env:// secret references.
	// Exposed so Pro can call SetK8sReader() to enable k8s:// refs.
	SecretResolver *secretref.Resolver

	// SessionStore manages multi-turn conversation sessions.
	// Exposed so Pro can replace with Redis/PostgreSQL-backed store.
	SessionStore contracts.SessionStore

	// SessionJanitor expires stale sessions periodically.
	SessionJanitor *sessions.ExpiryJanitor

	// ProcessManager manages agent runtime processes (local/docker/k8s).
	// Exposed so Pro can customize with custom images, sidecar injection, etc.
	ProcessManager *process.Manager

	// PicoClawAdapter manages PicoClaw IoT agent registration and relay.
	PicoClawAdapter *picoclaw.Adapter

	// GatewayManager manages chat platform gateways (Telegram, Discord, etc.).
	// Exposed so Pro can register platform-native ChatGatewayDriver implementations.
	GatewayManager *picoclaw.GatewayManager

	// HeartbeatMonitor polls PicoClaw instances for health status.
	HeartbeatMonitor *picoclaw.HeartbeatMonitor

	// ServerInfo holds the response for GET /api/v1/info.
	// OSS populates with CommunityServerInfo(); Pro overrides with license data.
	ServerInfo *models.ServerInfo

	// retentionCancel cancels the retention janitor goroutine.
	retentionCancel context.CancelFunc

	// ShutdownFunc should be called on graceful shutdown to flush telemetry.
	ShutdownFunc func(context.Context) error
}

// LoadConfig loads configuration from environment variables.
func LoadConfig() *Config {
	cfg := config.Load()
	return &Config{
		Port:         cfg.Port,
		Version:      cfg.Version,
		OTELEnabled:  cfg.Telemetry.Enabled,
		OTELEndpoint: cfg.Telemetry.OTLPEndpoint,
		ServiceName:  cfg.Telemetry.ServiceName,
	}
}

// New initializes all OSS control plane components and returns a ready Server.
// This is the primary entry point for both OSS and Pro main.go.
func New(ctx context.Context) (*Server, error) {
	return NewWithConfig(ctx, LoadConfig())
}

// NewWithConfig initializes the control plane with an explicit configuration.
func NewWithConfig(ctx context.Context, pubCfg *Config) (*Server, error) {
	// Build internal config from public config
	cfg := config.Load()
	if pubCfg.Port > 0 {
		cfg.Port = pubCfg.Port
	}

	// Initialize telemetry
	shutdown, err := telemetry.Init(cfg.Telemetry)
	if err != nil {
		return nil, fmt.Errorf("init telemetry: %w", err)
	}

	// OSS uses in-memory store (single kitchen, zero configuration)
	dataStore := store.NewMemoryStore()
	log.Info().Msg("✅ In-memory store initialized")

	return buildServer(ctx, cfg, pubCfg, dataStore, shutdown)
}

// NewWithStore initializes the control plane with an externally-provided store.
// This is the primary entry point for Pro, which passes its PostgresStore.
// The caller is responsible for running migrations and closing the store.
func NewWithStore(ctx context.Context, dataStore store.Store) (*Server, error) {
	return NewWithStoreAndConfig(ctx, dataStore, LoadConfig())
}

// NewWithStoreAndConfig initializes the control plane with an external store and explicit config.
func NewWithStoreAndConfig(ctx context.Context, dataStore store.Store, pubCfg *Config) (*Server, error) {
	cfg := config.Load()
	if pubCfg.Port > 0 {
		cfg.Port = pubCfg.Port
	}

	shutdown, err := telemetry.Init(cfg.Telemetry)
	if err != nil {
		return nil, fmt.Errorf("init telemetry: %w", err)
	}

	log.Info().Msg("✅ External store provided")

	return buildServer(ctx, cfg, pubCfg, dataStore, shutdown)
}

// buildServer is the shared constructor that wires all services.
func buildServer(ctx context.Context, cfg *config.Config, pubCfg *Config, dataStore store.Store, shutdown func(context.Context) error) (*Server, error) {

	// Seed default kitchen
	seedDefaultKitchen(ctx, dataStore)

	// If AGENT_NAME is set, this binary is running as an agent pod.
	// Register itself so the A2A endpoint can resolve and execute it.
	seedAgentFromEnv(ctx, dataStore)

	// Initialize services
	mr := modelrouter.NewModelRouter(dataStore)

	// Wire secret resolver for provider key references (k8s://, env://)
	secretRes := secretref.New()
	mr.SetSecretResolver(secretRes)

	gw := mcpgw.NewGateway(dataStore)
	ns := notify.NewService(dataStore)
	baseURL := fmt.Sprintf("http://localhost:%d", cfg.Port)
	wf := workflow.NewEngine(dataStore, ns, baseURL)
	wf.SetPricer(mr.Settle)
	// Runs survive a restart (ADR-0043): this process takes over the runs an earlier one left, once it is serving.
	wf.SetReadyURL(baseURL + "/health")
	wf.EnableResume(ctx, "")

	log.Info().Msg("✅ Model Router initialized")
	log.Info().Msg("✅ MCP Gateway initialized")
	log.Info().Msg("✅ Notification Service initialized")
	log.Info().Msg("✅ Workflow Engine initialized")

	// ── Model Catalog (Release 8) ──────────────────────────
	cat := catalog.NewCatalog("")
	cat.Start(ctx)
	mr.SetCatalog(cat) // wire catalog into router for model-level pricing

	// Media parts (images, PDFs, audio) referenced by blob_ref are read from
	// here. AGENTOVEN_BLOB_DIR points it at a persistent volume; on serverless
	// platforms the default under the temp dir is scratch only, so durable
	// media should go through provider file IDs instead.
	blobDir := os.Getenv("AGENTOVEN_BLOB_DIR")
	if blobDir == "" {
		blobDir = os.TempDir() + "/agentoven-blobs"
	}
	// Size and retention: AGENTOVEN_BLOB_MAX_BYTES (default 25 MB per blob and per upload) and
	// AGENTOVEN_BLOB_TTL_DAYS (default 7; a blob nobody reads or writes for that long is removed,
	// 0 keeps blobs forever). Pro, which can swap the store through Router.SetBlobStore, starts
	// the same sweeper for its own store with blobstore.StartJanitorFromEnv.
	if bs, bErr := blobstore.NewLocalStore(blobDir, blobstore.WithMaxBlobBytes(blobstore.MaxBytesFromEnv())); bErr != nil {
		log.Warn().Err(bErr).Str("dir", blobDir).Msg("Blob store unavailable — blob_ref media parts will be refused")
	} else {
		mr.SetBlobStore(bs)
		blobstore.StartJanitorFromEnv(ctx, bs)
	}
	log.Info().Msg("✅ Model catalog initialized")

	// ── Session Store (Release 8) ───────────────────────────
	sessStore := sessions.NewMemorySessionStore()
	log.Info().Msg("✅ Session store initialized (in-memory)")

	// ── Session Expiry Janitor (Release 10) ─────────────────
	sessJanitor := sessions.NewExpiryJanitor(sessStore, sessions.DefaultExpiryInterval, sessions.DefaultIdleTimeout)
	sessJanitor.Start()
	log.Info().Msg("✅ Session expiry janitor started (5m interval, 2h idle timeout)")

	// ── Process Manager (Release 8) ─────────────────────────
	// Manages agent runtime processes (local Python / Docker / K8s).
	// Agents are spawned at bake time and stopped at cool/retire/delete.
	pm := process.NewManager()
	pm.SetProviderKeys(mr) // a hosted process gets its provider's key when it starts, never one saved on the agent
	log.Info().Msg("✅ Process manager initialized (local/docker/k8s)")

	// Build handlers + API router
	h := handlers.New(dataStore, mr, gw, wf, cat, sessStore, pm)
	// Every model call is judged by the kitchen's workspace guardrails inside the router, whichever route,
	// process or reader made it (router/guard.go); callers that judged it with the agent's rules too say so.
	mr.SetContentGuard(h.ModelGuard())
	h.Notifier = ns

	// The key agent pods' A2A tokens are derived from: each pod is started holding a token for
	// itself, and the control plane presents it when it relays a call. Without it pods behave
	// as before (they accept the call), and that is logged rather than silent.
	if a2aSecret, err := a2aauth.Secret(config.DataDir()); err != nil {
		log.Warn().Err(err).Msg("⚠️  No key for agent pod A2A tokens: pods will not authenticate the control plane")
	} else {
		h.A2ASecret = a2aSecret
		pm.SetA2ASecret(a2aSecret)
		a2aauth.UseSecret(a2aSecret)
		h.SetToolBroker(toolbroker.New(a2aSecret, nil))
		// Where a hosted process asks for its tool calls to be run (ADR-0044). A process on this machine reaches the
		// server on loopback; one in a container or a pod needs AGENTOVEN_CONTROL_PLANE_URL to say where the server is.
		cpURL := strings.TrimSpace(os.Getenv("AGENTOVEN_CONTROL_PLANE_URL"))
		if cpURL == "" {
			cpURL = fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)
			log.Info().Str("url", cpURL).Msg("AGENTOVEN_CONTROL_PLANE_URL is not set: hosted agent processes are pointed at loopback, which works for processes on this machine only (a container or pod needs it set to ask for its tool calls)")
		}
		pm.SetControlPlaneURL(cpURL)

		// Workers run agents whose code is deployed as versions, one step at a time, beside this server
		// (ADR-0064 part 7). They reach the server the way a hosted process does.
		workers := &worker.Dispatcher{
			Exec: h.Executor, Store: dataStore, Broker: h.ToolBroker, CodeStore: h.CodeVersions,
			Host: &worker.InlineHost{Sandbox: worker.PlatformSandbox()}, ControlPlaneURL: cpURL,
			CacheDir: filepath.Join(config.DataDir(), "workers"), Python: strings.TrimSpace(os.Getenv("AGENTOVEN_WORKER_PYTHON")),
			Keys: mr, DenyRead: config.DataDir(),
		}
		if d, err := time.ParseDuration(os.Getenv("AGENTOVEN_WORKER_STEP_TIMEOUT")); err == nil && d > 0 {
			workers.StepTimeout = d
		}
		h.Workers = workers
		h.Executor.SetWorkerResumer(workers.Continue)
	}
	h.SecretResolver = secretRes
	// Secrets sealed into agents' ingredients and guardrail rules are read back from the vault, which Pro
	// installs on the resolver after this point; the source is asked on every use.
	h.Resolver.UseVault(secretRes.Vault)
	grails.UseVault(secretRes.Vault)
	h.ServerInfo = models.CommunityServerInfo(pubCfg.Version)

	// ── Guardrails (R9) ────────────────────────────────────
	// Community guardrail service provides built-in heuristic evaluation.
	// Pro can override h.Guardrails with LLM-judge or external policy engines
	// — if it does, it must also call h.Executor.SetGuardrails(h.Guardrails)
	// again afterward, since the Executor holds its own reference (set below)
	// rather than reading h.Guardrails live on every tool call.
	h.Guardrails = &grails.CommunityGuardrailService{}
	h.Executor.SetGuardrails(h.Guardrails)
	log.Info().Msg("✅ Guardrail service initialized (community)")

	// ── Pluggable Auth (Release 7) ─────────────────────────
	// Build the auth provider chain. Pro adds enterprise providers
	// (OIDC, SAML, LDAP, mTLS) by calling AuthChain.RegisterProvider()
	// on the returned Server struct.
	authChain := aoauth.NewProviderChain()

	// Register OSS auth providers (API key + service account)
	apiKeyProvider := aoauth.NewAPIKeyProvider()
	if apiKeyProvider.Enabled() {
		authChain.RegisterProvider(apiKeyProvider)
	}
	svcAcctProvider := aoauth.NewServiceAccountProvider()
	if svcAcctProvider.Enabled() {
		authChain.RegisterProvider(svcAcctProvider)
	}

	// Register scoped key provider — enables X-Agent-Key authentication
	// for consumer-facing agent access (Agent Viewer, embeds, external consumers).
	scopedKeyProvider := aoauth.NewScopedKeyProvider(dataStore)
	authChain.RegisterProvider(scopedKeyProvider)
	log.Info().Msg("✅ Scoped key auth provider registered")

	// ── RAG & Intelligence (Release 5) ──────────────────────

	// Initialize embedding registry.
	// Provider-first model: embeddings are auto-discovered from configured
	// model providers. If a provider's driver implements EmbeddingCapableDriver,
	// its embedding models are automatically available — no separate config needed.
	embReg := embeddings.NewRegistry()

	// Auto-discover embeddings from providers in the default kitchen.
	// When a provider (e.g. OpenAI) is configured with an API key,
	// its embedding capabilities are automatically registered.
	providers, _ := dataStore.ListProviders(ctx, "default")
	for i := range providers {
		p := &providers[i]
		ecd, embModels := mr.DiscoverEmbeddingsForProvider(p)
		if ecd == nil {
			continue
		}
		// Register the first (default) embedding model from each provider.
		// All models remain discoverable via the API for explicit selection.
		if len(embModels) > 0 {
			kitchen, name := p.Kitchen, p.Name
			adapter := embeddings.NewProviderEmbeddingAdapter(ecd, p, embModels[0]).
				WithFresh(func(ctx context.Context) (*models.ModelProvider, error) { return mr.FreshProvider(ctx, kitchen, name) })
			regName := fmt.Sprintf("%s:%s", p.Kind, p.Name)
			embReg.Register(regName, adapter)
			log.Info().
				Str("provider", p.Name).
				Str("kind", p.Kind).
				Str("model", embModels[0].Model).
				Int("dims", embModels[0].Dimensions).
				Msg("✅ Embedding auto-discovered from provider")
		}
	}

	// Fallback: env-var-based embedding registration for users who haven't
	// configured providers via the API yet. These will be superseded by
	// provider-discovered drivers if both exist.
	if len(embReg.List()) == 0 {
		if apiKey := os.Getenv("OPENAI_API_KEY"); apiKey != "" {
			model := os.Getenv("AGENTOVEN_EMBEDDING_MODEL")
			if model == "" {
				model = "text-embedding-3-small"
			}
			embReg.Register("openai", embeddings.NewOpenAIDriver(apiKey, model))
			log.Info().Msg("ℹ️  Embedding registered via OPENAI_API_KEY env var (configure a provider for auto-discovery)")
		}

		ollamaURL := os.Getenv("OLLAMA_URL")
		if ollamaURL == "" {
			ollamaURL = os.Getenv("OLLAMA_HOST")
		}
		if ollamaURL != "" {
			model := os.Getenv("AGENTOVEN_OLLAMA_EMBED_MODEL")
			if model == "" {
				model = "nomic-embed-text"
			}
			embReg.Register("ollama", embeddings.NewOllamaDriver(ollamaURL, model))
			log.Info().Msg("ℹ️  Embedding registered via OLLAMA_URL env var (configure a provider for auto-discovery)")
		}
	}

	// Initialize vector store registry with embedded (in-memory) driver
	vsReg := vectorstore.NewRegistry()
	embeddedVS := vectorstore.NewEmbeddedStore()
	vsReg.Register("embedded", embeddedVS)
	log.Info().Msg("✅ Embedded vector store registered (in-memory, 50K max)")

	// Auto-register pgvector if a dedicated URL is set
	if pgURL := os.Getenv("AGENTOVEN_PGVECTOR_URL"); pgURL != "" {
		dims := 1536 // default for OpenAI text-embedding-3-small
		pgvs, err := vectorstore.NewPgvectorStore(ctx, pgURL, dims)
		if err != nil {
			log.Warn().Err(err).Msg("⚠️  pgvector store init failed (AGENTOVEN_PGVECTOR_URL), using embedded only")
		} else {
			vsReg.Register("pgvector", pgvs)
			log.Info().Msg("✅ pgvector store registered (dedicated URL)")
		}
	} else if dbURL := os.Getenv("DATABASE_URL"); dbURL != "" {
		// Fallback: reuse the main DATABASE_URL for pgvector.
		// The same PostgreSQL instance used for the data store can host
		// the pgvector extension. This enables pgvector automatically
		// when running `agentoven local up` with PostgreSQL.
		dims := 1536
		pgvs, err := vectorstore.NewPgvectorStore(ctx, dbURL, dims)
		if err != nil {
			log.Warn().Err(err).Msg("ℹ️  pgvector not available on DATABASE_URL (install the vector extension to enable)")
		} else {
			vsReg.Register("pgvector", pgvs)
			log.Info().Msg("✅ pgvector store auto-registered from DATABASE_URL")
		}
	}

	// Build RAG registry (orchestrator-first: multiple RAG services can be registered)
	ragRegistry := ragpkg.NewRegistry()
	embDriverNames := embReg.List()
	if len(embDriverNames) > 0 {
		defaultEmb, _ := embReg.Get(embDriverNames[0])
		defaultVS, _ := vsReg.Get("embedded")
		ragPipeline := ragpkg.NewPipeline(defaultEmb, defaultVS, mr)
		ragRegistry.Register("built-in", ragPipeline)
		log.Info().Str("embedding", embDriverNames[0]).Msg("✅ Built-in RAG pipeline registered")
	} else {
		log.Info().Msg("ℹ️  No embedding drivers configured — RAG pipeline disabled (set OPENAI_API_KEY or OLLAMA_URL)")
	}

	rh := &handlers.RAGHandlers{
		Embeddings:  embReg,
		VectorStore: vsReg,
		RAGRegistry: ragRegistry,
	}

	// Wire RAG registry into the Executor so retriever ingredients
	// can perform automatic RAG retrieval at invoke time.
	h.Executor.SetRAGRegistry(ragRegistry)

	// ── PicoClaw IoT Integration ────────────────────────────
	// Create PicoClaw adapter, gateway manager, and heartbeat monitor.
	// These are exposed on the Server struct so Pro can register
	// ChatGatewayDriver implementations and customize heartbeat behavior.
	pcAdapter := picoclaw.NewAdapter(dataStore)
	pcGateway := picoclaw.NewGatewayManager(dataStore, pcAdapter)
	pcHeartbeat := picoclaw.NewHeartbeatMonitor(dataStore, pcAdapter, 60*time.Second)

	router := api.NewRouter(cfg, h, rh, authChain, pcAdapter, pcGateway)

	// Start heartbeat monitor (ISS-008: was never wired before)
	pcHeartbeat.Start(context.Background())
	log.Info().Msg("✅ PicoClaw heartbeat monitor started")

	// Start retention janitor (runs every 6 hours)
	janitor := retention.NewJanitor(dataStore, 6*time.Hour)

	// Register OSS default archive driver (local JSONL files)
	localArchiver := retention.NewLocalFileArchiver("", true) // default path, gzip on
	janitor.RegisterArchiver(localArchiver)
	log.Info().Str("driver", localArchiver.Kind()).Msg("✅ Local file archiver registered")

	retCtx, retCancel := context.WithCancel(context.Background())
	go janitor.Start(retCtx)

	// Community plan resolver + tier enforcer (no-op in OSS).
	// Pro overrides these on the returned Server struct before starting.
	planResolver := &contracts.CommunityPlanResolver{}
	tierEnforcer := &contracts.CommunityTierEnforcer{}

	srvInfo := models.CommunityServerInfo(pubCfg.Version)

	return &Server{
		Handler:             router,
		Mux:                 router,
		Store:               dataStore,
		Router:              mr,
		MCPGateway:          gw,
		Notifier:            ns,
		Handlers:            h,
		RAGHandlers:         rh,
		EmbeddingRegistry:   embReg,
		VectorStoreRegistry: vsReg,
		RAGRegistry:         ragRegistry,
		Config:              pubCfg,
		Port:                cfg.Port,
		RetentionJanitor:    janitor,
		PlanResolver:        planResolver,
		TierEnforcer:        tierEnforcer,
		AuthChain:           authChain,
		Catalog:             cat,
		SecretResolver:      secretRes,
		SessionStore:        sessStore,
		SessionJanitor:      sessJanitor,
		ProcessManager:      pm,
		PicoClawAdapter:     pcAdapter,
		GatewayManager:      pcGateway,
		HeartbeatMonitor:    pcHeartbeat,
		ServerInfo:          srvInfo,
		retentionCancel:     retCancel,
		ShutdownFunc:        shutdown,
	}, nil
}

func seedDefaultKitchen(ctx context.Context, s store.Store) {
	_, err := s.GetKitchen(ctx, "default")
	if err != nil {
		k := &models.Kitchen{
			ID:          "default",
			Name:        "Default Kitchen",
			Description: "The default workspace",
			Owner:       "system",
			Plan:        models.PlanCommunity,
			CreatedAt:   time.Now().UTC(),
		}
		if err := s.CreateKitchen(ctx, k); err != nil {
			log.Warn().Err(err).Msg("Failed to seed default kitchen")
		} else {
			log.Info().Msg("✅ Default kitchen seeded")
		}
	}
}

// seedAgentFromEnv auto-registers this server as an agent when the AGENT_NAME
// environment variable is set (i.e., when the binary is used as an agent pod).
// The agent is seeded into the local in-memory store so that handleA2ATaskSend
// can find it and execute the LLM inline.
func seedAgentFromEnv(ctx context.Context, s store.Store) {
	agentName := os.Getenv("AGENT_NAME")
	if agentName == "" {
		return
	}
	kitchen := os.Getenv("AGENT_KITCHEN")
	if kitchen == "" {
		kitchen = "default"
	}

	modelProvider := os.Getenv("AGENT_MODEL_PROVIDER")
	modelName := os.Getenv("AGENT_MODEL_NAME")
	apiKey := os.Getenv("AGENT_API_KEY")
	apiEndpoint := os.Getenv("AGENT_API_ENDPOINT")

	// Seed the model provider so the resolver can look up credentials at runtime.
	// The resolver reads provider.Config["api_key"], so we must store the key there.
	if modelProvider != "" && apiKey != "" {
		existingProvider, _ := s.GetProvider(ctx, kitchen, modelProvider)
		if existingProvider == nil {
			p := &models.ModelProvider{
				Name:    modelProvider,
				Kitchen: kitchen,
				Kind:    "openai",
				Models:  []string{modelName},
				Config: map[string]interface{}{
					"api_key": apiKey,
				},
				APIKeys: []models.APIKeyEntry{
					{Key: apiKey, Label: "agent-env", Enabled: true},
				},
			}
			if apiEndpoint != "" {
				p.Endpoint = apiEndpoint
			}
			if err := s.CreateProvider(ctx, p); err != nil {
				log.Warn().Err(err).Str("provider", modelProvider).Msg("Failed to seed provider from env")
			} else {
				log.Info().Str("provider", modelProvider).Msg("✅ Provider seeded from environment")
			}
		}
	}

	// Idempotent — skip if already registered
	if _, err := s.GetAgent(ctx, kitchen, agentName); err == nil {
		return
	}

	// Build ingredients so the resolver produces a valid ResolvedIngredients.
	// The resolver only iterates agent.Ingredients — bare ModelProvider/ModelName
	// fields on the Agent struct are not enough on their own.
	var ingredients []models.Ingredient
	if modelProvider != "" && modelName != "" {
		ingredients = append(ingredients, models.Ingredient{
			ID:   "model",
			Name: "model",
			Kind: models.IngredientModel,
			Config: map[string]interface{}{
				"provider": modelProvider,
				"model":    modelName,
			},
			Required: true,
		})
	}
	promptTemplate := os.Getenv("AGENT_PROMPT_TEMPLATE")
	if promptTemplate != "" {
		ingredients = append(ingredients, models.Ingredient{
			ID:   "system-prompt",
			Name: "system-prompt",
			Kind: models.IngredientPrompt,
			Config: map[string]interface{}{
				"template": promptTemplate,
			},
		})
	}

	// Seed tools from AGENT_TOOLS_JSON so the resolver can find them during A2A execution.
	// Without this, handleA2ATaskSend resolves an empty tool set and the LLM has no tools.
	toolsJSON := os.Getenv("AGENT_TOOLS_JSON")
	var seededToolCount int
	if toolsJSON != "" {
		var resolvedTools []struct {
			Name      string                 `json:"name"`
			Endpoint  string                 `json:"endpoint"`
			Transport string                 `json:"transport"`
			Schema    map[string]interface{} `json:"schema"`
		}
		if err := json.Unmarshal([]byte(toolsJSON), &resolvedTools); err != nil {
			log.Warn().Err(err).Msg("Failed to parse AGENT_TOOLS_JSON for seeding")
		} else {
			for _, t := range resolvedTools {
				// Register each tool in the store so the resolver's GetTool finds it
				tool := &models.MCPTool{
					Name:         t.Name,
					Kitchen:      kitchen,
					Endpoint:     t.Endpoint,
					Transport:    t.Transport,
					Schema:       t.Schema,
					Capabilities: []string{"tool"},
					Enabled:      true,
					CreatedAt:    time.Now().UTC(),
					UpdatedAt:    time.Now().UTC(),
				}
				if err := s.CreateTool(ctx, tool); err != nil {
					log.Warn().Err(err).Str("tool", t.Name).Msg("Failed to seed tool from env")
				}
				// Add as ingredient on the agent
				ingredients = append(ingredients, models.Ingredient{
					ID:       "tool-" + t.Name,
					Name:     t.Name,
					Kind:     models.IngredientTool,
					Required: true,
				})
			}
			seededToolCount = len(resolvedTools)
			log.Info().Int("count", seededToolCount).Msg("✅ Tools seeded from AGENT_TOOLS_JSON")
		}
	}

	agent := &models.Agent{
		Name:          agentName,
		Kitchen:       kitchen,
		Description:   os.Getenv("AGENT_DESCRIPTION"),
		ModelProvider: modelProvider,
		ModelName:     modelName,
		Ingredients:   ingredients,
		Mode:          models.AgentModeManaged,
		Status:        models.AgentStatusReady,
		Behavior:      models.BehaviorAgentic,
		CreatedAt:     time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}

	if err := s.CreateAgent(ctx, agent); err != nil {
		log.Warn().Err(err).Str("agent", agentName).Msg("Failed to seed agent from env")
		return
	}
	log.Info().Str("agent", agentName).Str("kitchen", kitchen).
		Str("provider", agent.ModelProvider).Str("model", agent.ModelName).
		Int("tools", seededToolCount).
		Msg("✅ Agent seeded from environment (agent-pod mode)")
}

// Shutdown stops all background goroutines (retention janitor, etc.)
// and flushes telemetry. Should be called on graceful shutdown.
func (s *Server) Shutdown(ctx context.Context) error {
	// Give up the leases on running recipes so the next process takes them over at once (ADR-0043).
	if s.Handlers != nil && s.Handlers.Workflow != nil {
		s.Handlers.Workflow.ReleaseRuns(ctx)
	}

	// Stop all running agent processes
	if s.ProcessManager != nil {
		if err := s.ProcessManager.StopAll(ctx); err != nil {
			log.Warn().Err(err).Msg("Error stopping agent processes during shutdown")
		}
	}

	// Stop PicoClaw heartbeat monitor and all chat gateways (ISS-008)
	if s.HeartbeatMonitor != nil {
		s.HeartbeatMonitor.Stop()
	}
	if s.GatewayManager != nil {
		s.GatewayManager.StopAll()
	}

	// Stop session expiry janitor
	if s.SessionJanitor != nil {
		s.SessionJanitor.Stop()
	}

	if s.retentionCancel != nil {
		s.retentionCancel()
	}
	if s.Catalog != nil {
		s.Catalog.Stop()
	}
	if s.ShutdownFunc != nil {
		return s.ShutdownFunc(ctx)
	}
	return nil
}
