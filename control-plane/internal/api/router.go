package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/agentoven/agentoven/control-plane/internal/api/handlers"
	"github.com/agentoven/agentoven/control-plane/internal/api/middleware"
	"github.com/agentoven/agentoven/control-plane/internal/config"
	"github.com/agentoven/agentoven/control-plane/internal/integrations/langchain"
	"github.com/agentoven/agentoven/control-plane/internal/integrations/langfuse"
	"github.com/agentoven/agentoven/control-plane/internal/integrations/picoclaw"
	"github.com/agentoven/agentoven/control-plane/pkg/contracts"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
)

// NewRouter creates the HTTP router with all API routes.
// Phase 2: accepts *handlers.Handlers with store/router/gateway/engine deps.
// Phase 5 (RAG): accepts optional *handlers.RAGHandlers for RAG/embedding/vectorstore routes.
// Phase 7 (Auth): accepts AuthProviderChain for pluggable authentication.
// R10 (ISS-008): accepts PicoClaw adapter and gateway manager, created in buildServer
//
// Returns *chi.Mux (which implements http.Handler) so the Server can expose it
// for Pro to mount additional routes (e.g. /api/v1/test-suites).
func NewRouter(cfg *config.Config, h *handlers.Handlers, rh *handlers.RAGHandlers, authChain contracts.AuthProviderChain, pcAdapter *picoclaw.Adapter, pcGateway *picoclaw.GatewayManager) *chi.Mux {
	r := chi.NewRouter()

	// Global middleware
	r.Use(chimw.RequestID)
	r.Use(chimw.RealIP)
	r.Use(chimw.Recoverer)
	r.Use(middleware.SkipForUpgrade(chimw.Compress(5)))
	r.Use(middleware.Logger)
	r.Use(middleware.TenantExtractor)
	r.Use(middleware.Telemetry)

	// Pluggable auth middleware (R7) — replaces old API key middleware.
	// The auth chain walks registered providers (API key, service account, OIDC, SAML, etc.)
	// and stores the resulting Identity in context for RBAC and handlers.
	if authChain != nil {
		authMW := middleware.NewAuthMiddleware(authChain)
		r.Use(authMW.Handler)
	}

	// CORS — configurable via AGENTOVEN_CORS_ORIGINS env var.
	// ISS-022 fix: when using wildcard origins, AllowCredentials must be false
	// to comply with the Fetch specification and prevent credential-leak attacks.
	corsOrigins := parseCORSOrigins()
	isWildcard := len(corsOrigins) == 1 && corsOrigins[0] == "*"
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   corsOrigins,
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "PATCH", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-Kitchen-Id", "X-Request-Id", "X-API-Key", "X-Service-Token", "X-Agent-Key"},
		ExposedHeaders:   []string{"X-Request-Id", "X-Trace-Id"},
		AllowCredentials: !isWildcard, // safe: only allow credentials with explicit origins
		MaxAge:           300,
	}))

	// The edition's route guard (roles). After CORS so a preflight is answered without it, and after
	// authentication so it sees the identity and the role it holds in the request's kitchen.
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if h.RouteGuard != nil {
				h.RouteGuard(next).ServeHTTP(w, req)
				return
			}
			next.ServeHTTP(w, req)
		})
	})

	// Health & info
	r.Get("/health", healthHandler)
	r.Get("/version", versionHandler(cfg))

	// Server info — tells CLI clients the edition, features, and limits.
	// Pro overrides h.ServerInfo after server construction.
	r.Get("/api/v1/info", h.ServerInfoHandler)

	// API v1
	r.Route("/api/v1", func(r chi.Router) {
		// A hosted agent process asks for a tool call to be run for it (ADR-0044). Public to the auth layer: the
		// only credential is the run token the control plane gave the process, which the handler checks.
		r.Post("/internal/tool-calls", h.BrokeredToolCall)
		// A worker running an agent's own code writes its run's record (ADR-0064 part 8) with the same run token.
		r.Route("/internal/runs/{runId}", func(r chi.Router) {
			r.Post("/effects", h.RecordRunEffect)
			r.Get("/effects", h.ListRunEffects)
			r.Get("/effects/{key}", h.GetRunEffect)
			r.Post("/effects/lookup", h.LookupRunEffect)
			r.Post("/outcome", h.ReportRunOutcome)
			r.Post("/heartbeat", h.RunHeartbeat)
			r.Post("/scripted-model/chat/completions", h.ScriptedModel)
			r.Put("/state/{name}", h.PutRunState)
			r.Get("/state/{name}", h.GetRunState)
		})

		// Background tasks — long-running agent work that outlives the request that started
		// it. Every route needs an identity: starting one spends money, and the rest read or
		// steer it.
		r.Route("/tasks", func(r chi.Router) {
			r.Use(middleware.RequireIdentity)
			r.With(h.LimitTraffic).Post("/", h.CreateTask)
			r.Get("/", h.ListTasks)
			r.Route("/{taskID}", func(r chi.Router) {
				r.Get("/", h.GetTask)
				r.Get("/events", h.TaskEvents)
				r.Post("/cancel", h.CancelTask)
				r.Post("/resume", h.ResumeTask)
			})
		})

		// Agents (the Menu)
		r.Route("/agents", func(r chi.Router) {
			r.Get("/", h.ListAgents)
			r.Post("/", h.RegisterAgent)

			// Durable execution — runs that stopped without finishing, across
			// every agent in this kitchen. Listed before {agentName} so chi's
			// static match takes this over the wildcard.
			r.Get("/runs/unfinished", h.ListUnfinishedRuns)

			r.Route("/{agentName}", func(r chi.Router) {
				r.Get("/", h.GetAgent)
				r.Put("/", h.UpdateAgent)
				r.Delete("/", h.DeleteAgent)
				r.Post("/bake", h.BakeAgent)
				r.Post("/recook", h.RecookAgent)
				r.Post("/cool", h.CoolAgent)
				r.Post("/rewarm", h.RewarmAgent)
				// Every route that runs an agent counts against the edition's invocation limit, not only /invoke.
				r.With(h.LimitTraffic).Post("/test", h.TestAgent)
				r.Get("/config", h.GetAgentConfig)
				r.Get("/validate", h.ValidateAgent)
				r.Get("/draft/diff", h.GetAgentDraftDiff)
				// Code versions and variables (ADR-0064 part 4 and 6).
				r.Route("/code", func(r chi.Router) {
					r.Get("/", h.ListCodeVersions)
					r.Post("/", h.UploadCodeVersion)
					r.Post("/git", h.DeployCodeFromGit)
					r.Get("/{number}", h.GetCodeVersion)
					r.Post("/{number}/activate", h.ActivateCodeVersion)
					r.Delete("/{number}", h.DeleteCodeVersion)
				})
				r.Get("/variables", h.GetAgentVariables)
				r.Put("/variables", h.PutAgentVariables)
				r.Get("/process", h.GetAgentProcess)

				// Invoke routes always require a resolved identity — regardless of the
				// global AGENTOVEN_REQUIRE_AUTH flag. Anonymous callers are rejected with 401.
				// LimitTraffic is the edition's request limit; the community edition has none.
				r.With(middleware.RequireIdentity, h.LimitTraffic).Post("/invoke", h.InvokeAgent)
				r.With(middleware.RequireIdentity, h.LimitTraffic).Post("/invoke/stream", h.StreamInvokeAgent)

				// Durable execution — resume a run paused on an approval-gated
				// tool call, or retry one interrupted mid-loop without pausing.
				r.With(middleware.RequireIdentity, h.LimitTraffic).Post("/runs/{traceID}/resume", h.ResumeRun)

				// Agent card (A2A-compatible metadata)
				r.Get("/card", h.GetAgentCard)

				// Agent versions
				r.Route("/versions", func(r chi.Router) {
					r.Get("/", h.ListAgentVersions)
					r.Get("/{version}", h.GetAgentVersion)
				})

				// Sessions — multi-turn conversations (R8)
				r.Route("/sessions", func(r chi.Router) {
					r.Get("/", h.ListSessions)
					r.Post("/", h.CreateSession)
					r.Route("/{sessionID}", func(r chi.Router) {
						r.Get("/", h.GetSession)
						r.Delete("/", h.DeleteSession)
						r.With(h.LimitTraffic).Post("/messages", h.SendSessionMessage)
					})
				})

				// Live agent logs — streaming and recent
				r.Get("/logs", h.StreamAgentLogs)
				r.Get("/logs/recent", h.GetAgentLogs)

				// Per-agent A2A (also reachable at root /agents/{agentName}/a2a)
				r.Route("/a2a", func(r chi.Router) {
					r.With(middleware.RequireIdentity, h.LimitTraffic).Post("/", h.A2AAgentEndpoint)
					r.Get("/.well-known/agent-card.json", h.ServeAgentSpecificCard)
				})
			})
		})

		// Processes — running agent processes
		r.Get("/processes", h.ListProcesses)
		r.Get("/compliance/failures/stream", h.StreamComplianceFailures)

		// Recipes (workflows)
		r.Route("/recipes", func(r chi.Router) {
			r.Get("/", h.ListRecipes)
			r.Post("/", h.CreateRecipe)
			r.Route("/{recipeName}", func(r chi.Router) {
				r.Get("/", h.GetRecipe)
				r.Put("/", h.UpdateRecipe)
				r.Delete("/", h.DeleteRecipe)
				r.Post("/bake", h.BakeRecipe)
				r.Post("/restore", h.RestoreRecipe)
				r.Get("/validate", h.ValidateRecipe)
				r.Get("/history", h.RecipeHistory)

				// Recipe runs
				r.Route("/runs", func(r chi.Router) {
					r.Get("/", h.RecipeHistory) // alias
					r.Route("/{runId}", func(r chi.Router) {
						r.Get("/", h.GetRecipeRun)
						r.Post("/cancel", h.CancelRecipeRun)
						r.Post("/rerun", h.RerunRecipeRun)
						r.Post("/gates/{stepName}/approve", h.ApproveGate)
						r.Post("/steps/{stepName}/release", h.ReleaseWait)
					})
				})
			})
		})

		// Blobs — upload a file once, name it in messages by blob_ref. Kitchen-scoped: another
		// kitchen's ref answers 404. Storing bytes costs disk: the community edition follows the global
		// auth flag like the rest of /api/v1, and the enterprise edition demands an identity here through
		// its route table (routeguard Rule.Identified).
		r.Route("/blobs", func(r chi.Router) {
			r.Post("/", h.UploadBlob)
			r.Get("/{ref}", h.GetBlob)
			r.Delete("/{ref}", h.DeleteBlob)
		})

		// Documents — read a file into text with its structure (extract: no model), transcribe a
		// scan (ocr) or read schema fields with their source quotes (fields) through the kitchen's
		// own provider. Kitchen-scoped like blobs, and authenticated the same way; ocr and fields spend the
		// kitchen's money.
		r.Route("/documents", func(r chi.Router) {
			r.Post("/extract", h.ExtractDocument)
			r.Post("/ocr", h.OCRDocument)
			r.Post("/fields", h.ExtractDocumentFields)
		})

		// Model Router
		r.Route("/models", func(r chi.Router) {
			r.Post("/route", h.RouteModel)
			r.Post("/route/stream", h.RouteModelStream)
			r.Get("/cost", h.GetCostSummary)

			// Model Catalog — live model capability database (R8)
			r.Route("/catalog", func(r chi.Router) {
				r.Get("/", h.ListCatalog)
				r.Post("/refresh", h.RefreshCatalog)
				r.Get("/{modelID}", h.GetCatalogModel)
			})

			// Discovery — which drivers support model listing (R8)
			r.Get("/discovery/drivers", h.ListDiscoveryDrivers)

			// Provider CRUD
			r.Route("/providers", func(r chi.Router) {
				r.Get("/", h.ListProviders)
				r.Post("/", h.CreateProvider)
				r.Get("/templates", h.ListProviderTemplates)
				r.Post("/seal-keys", h.SealProviderKeys)
				r.Route("/{providerName}", func(r chi.Router) {
					r.Get("/", h.GetProvider)
					r.Put("/", h.UpdateProvider)
					r.Delete("/", h.DeleteProvider)
					r.Post("/test", h.TestProvider)
					r.Post("/discover", h.DiscoverModels) // R8: trigger model discovery
				})
			})
		})

		// MCP Gateway — tool management
		r.Route("/tools", func(r chi.Router) {
			r.Get("/", h.ListMCPTools)
			r.Post("/", h.RegisterMCPTool)
			r.Post("/bulk", h.BulkRegisterMCPTools)
			r.Route("/{toolName}", func(r chi.Router) {
				r.Get("/", h.GetMCPTool)
				r.Put("/", h.UpdateMCPTool)
				r.Delete("/", h.DeleteMCPTool)
			})
		})

		// Skills — the Agent Skills format (https://agentskills.io), register-by-SKILL.md
		r.Route("/skills", func(r chi.Router) {
			// An edition with roles guards who may register, approve or delete a skill. The guard is
			// read per request, so it can be set after the router is built.
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if h.SkillRouteGuard != nil {
						h.SkillRouteGuard(next).ServeHTTP(w, req)
						return
					}
					next.ServeHTTP(w, req)
				})
			})
			r.Get("/", h.ListSkills)
			r.Post("/register", h.RegisterSkill)
			r.Post("/import", h.ImportSkillPlugin)
			r.Route("/upload", func(r chi.Router) {
				r.Post("/begin", h.BeginSkillUpload)
				r.Post("/chunk", h.ChunkSkillUpload)
				r.Post("/commit", h.CommitSkillUpload)
			})
			r.Route("/{name}", func(r chi.Router) {
				r.Get("/", h.GetSkill)
				r.Delete("/", h.DeleteSkill)
				r.Patch("/refresh", h.RefreshSkill)
				r.Post("/approve", h.ApproveSkill)
				r.Post("/reject", h.RejectSkill)
			})
		})

		// Prompt Store — versioned prompt management
		r.Route("/prompts", func(r chi.Router) {
			r.Get("/", h.ListPrompts)
			r.Post("/", h.CreatePrompt)
			r.Route("/{promptName}", func(r chi.Router) {
				r.Get("/", h.GetPrompt)
				r.Put("/", h.UpdatePrompt)
				r.Delete("/", h.DeletePrompt)
				r.Post("/validate", h.ValidatePrompt)
				r.Get("/versions", h.ListPromptVersions)
				r.Get("/versions/{version}", h.GetPromptVersion)
				r.Post("/rollback", h.RollbackPrompt)
			})
		})

		// Kitchen Settings — per-kitchen configuration (API keys, validation config)
		r.Route("/settings", func(r chi.Router) {
			r.Get("/", h.GetKitchenSettings)
			r.Put("/", h.UpdateKitchenSettings)
		})

		// Scoped API Keys — consumer-facing agent access keys
		r.Route("/keys", func(r chi.Router) {
			r.Get("/", h.HandleListScopedKeys)
			r.Post("/", h.HandleCreateScopedKey)
			r.Route("/{keyID}", func(r chi.Router) {
				r.Get("/", h.HandleGetScopedKey)
				r.Delete("/", h.HandleDeleteScopedKey)
				r.Post("/revoke", h.HandleRevokeScopedKey)
				r.Get("/usage", h.HandleGetScopedKeyUsage)
			})
		})

		// Where one agent or recipe run stands, and what it is waiting for (ADR-0045)
		r.Get("/runs/{runId}", h.GetRunStatus)

		// Approvals — durable human gate approvals
		r.Route("/approvals", func(r chi.Router) {
			r.Get("/", h.ListApprovals)
			// Everything waiting for a person, agent pauses included (ADR-0045). A gate key is
			// "<run>:<step>", so no gate can be named "pending".
			r.Get("/pending", h.ListPendingApprovals)
			r.Get("/{gateKey}", h.GetApproval)
			r.Post("/{runId}/{stepName}", h.ApproveGateWithMetadata)
		})

		// Admin operations — kitchen-scoped bulk actions (admin role required)
		r.Route("/admin", func(r chi.Router) {
			r.Delete("/deployments", h.AdminRetireAllDeployments)
			r.Route("/cross-kitchen-grants", func(r chi.Router) {
				r.Get("/", h.HandleListCrossKitchenGrants)
				r.Post("/", h.HandleCreateCrossKitchenGrant)
				r.Delete("/{grantId}", h.HandleRevokeCrossKitchenGrant)
			})
		})

		// Notification Channels — per-kitchen notification configuration
		r.Route("/channels", func(r chi.Router) {
			r.Get("/", h.ListChannels)
			r.Post("/", h.CreateChannel)
			r.Route("/{channelName}", func(r chi.Router) {
				r.Get("/", h.GetChannel)
				r.Put("/", h.UpdateChannel)
				r.Delete("/", h.DeleteChannel)
				r.Get("/ws", h.ChannelListen)
				r.Post("/ws-ticket", h.ChannelTicket)
			})
		})

		// Audit Events — read-only (events are created by middleware)
		r.Route("/audit", func(r chi.Router) {
			r.Get("/", h.ListAuditEvents)
			r.Get("/count", h.CountAuditEvents)
		})

		// Traces & Observability
		r.Route("/traces", func(r chi.Router) {
			r.Get("/", h.ListTraces)
			r.Get("/stats", h.TraceStats)
			r.Get("/sessions", h.ListTraceSessions)
			r.Get("/{traceId}", h.GetTrace)
			r.Patch("/{traceId}", h.UpdateTrace)
			r.Get("/{traceId}/spans", h.ListSpans) // hierarchical spans for waterfall
			r.Get("/{traceId}/timeline", h.TraceTimeline)
			r.Get("/{traceId}/audit", h.TraceAudit)
			r.Get("/{traceId}/scores", h.ListTraceScores)
			r.Post("/{traceId}/scores", h.AddTraceScore)
			r.Delete("/{traceId}/scores/{scoreId}", h.DeleteTraceScore)
		})

		// Saved views of the trace list
		r.Route("/trace-views", func(r chi.Router) {
			r.Get("/", h.ListTraceViews)
			r.Post("/", h.CreateTraceView)
			r.Put("/{viewId}", h.UpdateTraceView)
			r.Delete("/{viewId}", h.DeleteTraceView)
		})

		// Spans — direct span access
		r.Get("/spans/{spanId}", h.GetSpan)

		// Kitchens — CRUD for workspaces / tenant boundaries
		r.Route("/kitchens", func(r chi.Router) {
			r.Get("/", h.ListKitchens)
			r.Post("/", h.CreateKitchen)
			r.Get("/{kitchenId}", h.GetKitchen)
			r.Delete("/{kitchenId}", h.DeleteKitchen)
		})

		// ── RAG & Intelligence (Release 5) ──────────────────

		// RAG Pipeline — query, ingest, and provider management
		if rh != nil {
			r.Route("/rag", func(r chi.Router) {
				r.Post("/query", rh.RAGQuery)
				r.Post("/ingest", rh.RAGIngest)
				r.Get("/providers", rh.ListRAGProviders)
				r.Post("/providers", rh.RegisterExternalRAGProvider)
				r.Delete("/providers/{name}", rh.DeleteRAGProvider)
				r.Get("/health", rh.RAGHealth)
			})

			// Embedding Drivers — list and invoke
			r.Route("/embeddings", func(r chi.Router) {
				r.Get("/", rh.ListEmbeddingDrivers)
				r.Get("/health", rh.EmbeddingHealth)
				r.Post("/{driver}/embed", rh.EmbedText)
			})

			// Vector Store Drivers — list and health
			r.Route("/vectorstores", func(r chi.Router) {
				r.Get("/", rh.ListVectorStoreDrivers)
				r.Get("/health", rh.VectorStoreHealth)
			})

			// Data Connectors — Pro feature placeholder
			r.Route("/connectors", func(r chi.Router) {
				r.Get("/", rh.ListConnectors)
			})
		}

		// Guardrails — list available guardrail kinds + configuration
		r.Route("/guardrails", func(r chi.Router) {
			r.Get("/kinds", h.ListGuardrailKinds)
			r.Post("/test", h.TestGuardrails)
		})
	})

	// MCP Gateway — JSON-RPC endpoint. It runs the kitchen's tools with their stored credentials. It is
	// not a public path: like every route it follows AGENTOVEN_REQUIRE_AUTH, and the kitchen is the one an
	// identity holds when there is one. The enterprise edition demands an identity and a permission here
	// whatever the flag says (routeguard Rule.Identified).
	r.Route("/mcp", func(r chi.Router) {
		r.Post("/", h.MCPEndpoint)
		r.Get("/sse", h.MCPSSEEndpoint)
	})

	// A2A Gateway — agent-to-agent protocol endpoint. Running a task needs an identity, like
	// /invoke does; only the agent card (discovery) is public. See middleware.isAuthPublic.
	r.Route("/a2a", func(r chi.Router) {
		r.With(middleware.RequireIdentity, h.LimitTraffic).Post("/", h.A2AEndpoint)
		r.Get("/.well-known/agent-card.json", h.ServeAgentCard)
	})

	// Per-agent A2A endpoints
	r.Route("/agents/{agentName}/a2a", func(r chi.Router) {
		r.With(middleware.RequireIdentity, h.LimitTraffic).Post("/", h.A2AAgentEndpoint)
		r.Get("/.well-known/agent-card.json", h.ServeAgentSpecificCard)
	})

	// Environment-scoped A2A endpoints — /env/{envSlug}/agents/{agentName}/a2a
	// When environments are configured, bake sets the A2A endpoint here.
	// Clients calling this route get the backend for that specific environment.
	r.Route("/env/{envSlug}/agents/{agentName}/a2a", func(r chi.Router) {
		r.With(middleware.RequireIdentity, h.LimitTraffic).Post("/", h.A2AAgentEnvEndpoint)
		r.Get("/.well-known/agent-card.json", h.ServeAgentSpecificCard)
	})

	// ── Integration Endpoints ────────────────────────────────

	// LangChain adapter — expose AgentOven agents as LangChain tools
	lcAdapter := langchain.NewAdapter(h.Store)
	r.Route("/langchain", func(r chi.Router) {
		r.Get("/tools", lcAdapter.HandleListTools)
		r.With(h.LimitTraffic).Post("/invoke", lcAdapter.HandleInvoke)
	})

	// LangFuse bridge — bidirectional trace exchange with LangFuse
	lfBaseURL := os.Getenv("LANGFUSE_BASE_URL")
	lfPublicKey := os.Getenv("LANGFUSE_PUBLIC_KEY")
	lfSecretKey := os.Getenv("LANGFUSE_SECRET_KEY")
	lfBridge := langfuse.NewBridge(h.Store, lfBaseURL, lfPublicKey, lfSecretKey)
	r.Route("/langfuse", func(r chi.Router) {
		r.Post("/ingest", lfBridge.HandleIngest)                             // import LangFuse traces
		r.With(h.RequireTraceContent).Post("/export", lfBridge.HandleExport) // export AgentOven traces (their bodies)
	})

	// PicoClaw adapter — IoT agent management, A2A relay, chat gateways, heartbeat
	// ISS-008: pcAdapter and pcGateway are created in buildServer and passed in,
	// enabling lifecycle management (heartbeat start/stop, gateway shutdown).
	r.Route("/picoclaw", func(r chi.Router) {
		// Instance management
		r.Get("/instances", pcAdapter.HandleListInstances)
		r.Post("/instances", pcAdapter.HandleRegister)

		// Task relay to PicoClaw instances
		r.Post("/relay", pcAdapter.HandleRelay)

		// Heartbeat / health check
		r.Get("/health", pcAdapter.HandleHealthCheck)

		// Chat gateway management
		r.Get("/gateways", pcGateway.HandleListDrivers)
		r.Post("/gateways", pcGateway.HandleCreateGateway)
		r.Delete("/gateways", pcGateway.HandleStopGateway)
	})

	// Dashboard UI — serve from dashboard/dist (SPA with fallback to index.html)
	dashboardDir := findDashboardDir()
	if dashboardDir != "" {
		fileServer := http.FileServer(http.Dir(dashboardDir))
		r.Get("/*", func(w http.ResponseWriter, req *http.Request) {
			// If the file exists, serve it; otherwise serve index.html (SPA routing)
			path := filepath.Join(dashboardDir, strings.TrimPrefix(req.URL.Path, "/"))
			if _, err := os.Stat(path); os.IsNotExist(err) {
				http.ServeFile(w, req, filepath.Join(dashboardDir, "index.html"))
				return
			}
			fileServer.ServeHTTP(w, req)
		})
	}

	return r
}

// parseCORSOrigins reads allowed CORS origins from the environment.
// Default: wildcard (open access, no credentials).
// Production: set AGENTOVEN_CORS_ORIGINS to a comma-separated list.
//
// Examples:
//
//	AGENTOVEN_CORS_ORIGINS=https://agentoven.dev,https://docs.agentoven.dev,http://localhost:5173
//	AGENTOVEN_CORS_ORIGINS=*  (default — open access, credentials disabled)
func parseCORSOrigins() []string {
	originsEnv := os.Getenv("AGENTOVEN_CORS_ORIGINS")
	if originsEnv == "" {
		// Default: wildcard (safe with AllowCredentials=false)
		return []string{"*"}
	}

	var origins []string
	for _, o := range strings.Split(originsEnv, ",") {
		o = strings.TrimSpace(o)
		if o != "" {
			origins = append(origins, o)
		}
	}
	if len(origins) == 0 {
		return []string{"*"}
	}
	return origins
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	json.NewEncoder(w).Encode(map[string]string{
		"status":  "healthy",
		"service": "agentoven-control-plane",
	})
}

func versionHandler(cfg *config.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"version": cfg.Version,
			"service": "agentoven-control-plane",
		})
	}
}

// findDashboardDir looks for the built dashboard UI in several locations.
func findDashboardDir() string {
	candidates := []string{}

	// Highest priority: explicit env var
	if envDir := os.Getenv("AGENTOVEN_DASHBOARD_DIR"); envDir != "" {
		candidates = append(candidates, envDir)
	}

	// Check relative to the binary itself (Homebrew / packaged installs).
	// This runs before CWD-relative paths so packaged installs always win.
	if exe, err := os.Executable(); err == nil {
		// Use the raw (possibly symlinked) path first, then resolved path
		rawDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(rawDir, "..", "share", "agentoven", "dashboard"),
		)

		// Follow symlinks (brew symlinks /opt/homebrew/bin → Cellar/)
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			resolvedDir := filepath.Dir(resolved)
			if resolvedDir != rawDir {
				candidates = append(candidates,
					filepath.Join(resolvedDir, "..", "share", "agentoven", "dashboard"),
				)
			}
		}
	}

	// CWD-relative paths (dev mode)
	candidates = append(candidates,
		"dashboard/dist",               // running from control-plane/ dir
		"../dashboard/dist",            // running from control-plane/cmd/server/
		"control-plane/dashboard/dist", // running from repo root
	)

	for _, dir := range candidates {
		abs, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		// Verify the dir exists AND contains index.html
		if info, err := os.Stat(abs); err == nil && info.IsDir() {
			if _, err := os.Stat(filepath.Join(abs, "index.html")); err == nil {
				return abs
			}
		}
	}
	return ""
}
