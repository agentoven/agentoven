// Package catalog provides a live model capability database for AgentOven.
//
// The catalog merges three data sources:
//
//  1. **LiteLLM enrichment** — MIT-licensed model_prices_and_context_window.json
//     from github.com/BerriAI/litellm. Vendored locally and auto-refreshed
//     every 24 hours (configurable via AGENTOVEN_CATALOG_REFRESH_INTERVAL).
//
//  2. **Provider discovery** — live queries to provider model-listing APIs
//     (OpenAI GET /v1/models, Anthropic GET /v1/models, Ollama GET /api/tags).
//     Triggered on provider create/update and periodically.
//
//  3. **Manual overrides** — users can set per-model capabilities via API.
//
// The catalog exposes a thread-safe in-memory lookup used by the Model Router
// to enrich requests (choose correct token param, enforce context limits) and
// by the dashboard to show model capability badges.
package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
	"github.com/rs/zerolog/log"
)

const (
	// LiteLLM model pricing data (MIT licensed, maintained by BerriAI).
	litellmURL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"

	// Default refresh interval for fetching updated catalog data.
	defaultRefreshInterval = 24 * time.Hour

	// Local cache file for offline operation.
	defaultCacheFile = "model_catalog_cache.json"
)

// Catalog is a thread-safe, auto-refreshing model capability database.
type Catalog struct {
	mu     sync.RWMutex
	models map[string]*models.ModelCapability // key: "provider/model" or model_id

	client   *http.Client
	cacheDir string
	stopCh   chan struct{}
	running  bool
}

// NewCatalog creates a new model catalog.
// Call Start() to begin background refresh.
func NewCatalog(cacheDir string) *Catalog {
	if cacheDir == "" {
		home, _ := os.UserHomeDir()
		cacheDir = filepath.Join(home, ".agentoven")
	}
	return &Catalog{
		models:   make(map[string]*models.ModelCapability),
		client:   &http.Client{Timeout: 30 * time.Second},
		cacheDir: cacheDir,
		stopCh:   make(chan struct{}),
	}
}

// Start begins the background refresh goroutine.
func (c *Catalog) Start(ctx context.Context) {
	if c.running {
		return
	}
	c.running = true

	// Load from local cache first (instant startup)
	if err := c.loadCache(); err != nil {
		log.Debug().Err(err).Msg("Catalog: no local cache, will fetch fresh data")
	}

	// Load built-in defaults
	c.loadBuiltinDefaults()

	// Fetch fresh data on startup
	go func() {
		if err := c.fetchLiteLLMData(ctx); err != nil {
			log.Warn().Err(err).Msg("Catalog: failed to fetch LiteLLM data on startup")
		}
	}()

	// Background refresh loop
	interval := defaultRefreshInterval
	if v := os.Getenv("AGENTOVEN_CATALOG_REFRESH_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			interval = d
		}
	}

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := c.fetchLiteLLMData(ctx); err != nil {
					log.Warn().Err(err).Msg("Catalog: refresh failed")
				}
			case <-c.stopCh:
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	log.Info().Dur("refresh_interval", interval).Msg("Model catalog started")
}

// Stop halts the background refresh.
func (c *Catalog) Stop() {
	if c.running {
		close(c.stopCh)
		c.running = false
	}
}

// Refresh forces an immediate re-fetch of the LiteLLM catalog data.
func (c *Catalog) Refresh(ctx context.Context) error {
	return c.fetchLiteLLMData(ctx)
}

// Lookup returns the capability data for a model.
// Tries: "provider/model", then just "model".
func (c *Catalog) Lookup(providerKind, modelName string) *models.ModelCapability {
	c.mu.RLock()
	defer c.mu.RUnlock()

	// Try provider-qualified key first. The key "anthropic/claude-haiku-4-5" is also the bare name of a model another
	// provider lists under a prefixed name (deepinfra's "anthropic/claude-haiku-4-5"), and the later write wins, so an entry
	// is taken only when it belongs to the provider asked about; otherwise a limit or a price of another provider's copy
	// (a 200,000-token output limit for a model that stops at 64,000) would be reported.
	if cap, ok := c.models[providerKind+"/"+modelName]; ok && (cap.ProviderKind == providerKind || providerKind == "") {
		return cap
	}
	// Try just model name
	if cap, ok := c.models[modelName]; ok {
		return cap
	}
	// A dated snapshot ("gpt-4o-2024-08-06", "claude-sonnet-4-5-20250929") is priced like the
	// model it is a snapshot of when the catalog has no entry of its own.
	if base := stripDateSuffix(modelName); base != modelName {
		if cap, ok := c.models[providerKind+"/"+base]; ok {
			return cap
		}
		if cap, ok := c.models[base]; ok {
			return cap
		}
	}
	return nil
}

var dateSuffix = regexp.MustCompile(`-(\d{4}-\d{2}-\d{2}|\d{8})$`)

// stripDateSuffix removes a trailing snapshot date from a model name.
func stripDateSuffix(name string) string { return dateSuffix.ReplaceAllString(name, "") }

// LookupByID returns capability data by canonical model_id.
func (c *Catalog) LookupByID(modelID string) *models.ModelCapability {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.models[modelID]
}

// ListAll returns all known model capabilities.
func (c *Catalog) ListAll() []*models.ModelCapability {
	c.mu.RLock()
	defer c.mu.RUnlock()

	seen := make(map[string]bool)
	var result []*models.ModelCapability
	for _, cap := range c.models {
		if !seen[cap.ModelID] {
			seen[cap.ModelID] = true
			result = append(result, cap)
		}
	}
	return result
}

// ListByProvider returns models for a specific provider kind.
func (c *Catalog) ListByProvider(providerKind string) []*models.ModelCapability {
	c.mu.RLock()
	defer c.mu.RUnlock()

	seen := make(map[string]bool)
	var result []*models.ModelCapability
	for _, cap := range c.models {
		if cap.ProviderKind == providerKind && !seen[cap.ModelID] {
			seen[cap.ModelID] = true
			result = append(result, cap)
		}
	}
	return result
}

// Register adds or updates a model capability entry.
func (c *Catalog) Register(cap *models.ModelCapability) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.models[cap.ModelID] = cap
	// Also index by bare model name
	c.models[cap.ModelName] = cap
}

// RegisterDiscovered merges discovered models from a provider's list-models API.
func (c *Catalog) RegisterDiscovered(discovered []models.DiscoveredModel) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, dm := range discovered {
		key := dm.Kind + "/" + dm.ID
		existing, ok := c.models[key]
		if ok {
			// Merge: keep enrichment data, update discovery metadata
			existing.Source = "catalog+discovery"
			continue
		}
		// New model — create a basic entry
		c.models[key] = &models.ModelCapability{
			ModelID:      key,
			ProviderKind: dm.Kind,
			ModelName:    dm.ID,
			Source:       "discovery",
		}
		c.models[dm.ID] = c.models[key]
	}
}

// Count returns the number of unique models in the catalog.
func (c *Catalog) Count() int {
	c.mu.RLock()
	defer c.mu.RUnlock()

	seen := make(map[string]bool)
	for _, cap := range c.models {
		seen[cap.ModelID] = true
	}
	return len(seen)
}

// ── LiteLLM Data Fetcher ────────────────────────────────────

// litellmEntry is the structure from LiteLLM's model_prices_and_context_window.json.
type litellmEntry struct {
	MaxTokens                int     `json:"max_tokens"`
	MaxInputTokens           int     `json:"max_input_tokens"`
	MaxOutputTokens          int     `json:"max_output_tokens"`
	InputCostPerToken        float64 `json:"input_cost_per_token"`
	OutputCostPerToken       float64 `json:"output_cost_per_token"`
	CacheReadCostPerToken    float64 `json:"cache_read_input_token_cost"`
	CacheWriteCostPerToken   float64 `json:"cache_creation_input_token_cost"`
	ReasoningCostPerToken    float64 `json:"output_cost_per_reasoning_token"`
	InputCostOver200K        float64 `json:"input_cost_per_token_above_200k_tokens"`
	OutputCostOver200K       float64 `json:"output_cost_per_token_above_200k_tokens"`
	SupportsReasoning        bool    `json:"supports_reasoning"`
	LitellmProvider          string  `json:"litellm_provider"`
	Mode                     string  `json:"mode"`
	SupportsVision           bool    `json:"supports_vision"`
	SupportsToolChoice       bool    `json:"supports_tool_choice"`
	SupportsResponseSchema   bool    `json:"supports_response_schema"`
	SupportsAssistantPrefill bool    `json:"supports_assistant_prefill"`
	SupportsFunctionCalling  bool    `json:"supports_function_calling"`
}

func (c *Catalog) fetchLiteLLMData(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, "GET", litellmURL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch litellm data: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("litellm returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return fmt.Errorf("unmarshal litellm data: %w", err)
	}

	c.mu.Lock()
	count := 0
	bare := map[string]string{} // bare model name -> the LiteLLM key that holds it
	for modelKey, data := range raw {
		// Skip the "sample_spec" key
		if modelKey == "sample_spec" {
			continue
		}

		var entry litellmEntry
		if err := json.Unmarshal(data, &entry); err != nil {
			continue // skip malformed entries
		}

		// Skip non-chat models (embedding, image generation, etc.)
		if entry.Mode != "" && entry.Mode != "chat" && entry.Mode != "completion" {
			continue
		}

		// Map LiteLLM provider to AgentOven provider kind
		providerKind := mapLiteLLMProvider(entry.LitellmProvider)
		modelName := modelKey
		// Strip provider prefix if present (e.g., "openai/gpt-5" → "gpt-5")
		if parts := strings.SplitN(modelKey, "/", 2); len(parts) == 2 {
			modelName = parts[1]
		}

		contextWindow := entry.MaxInputTokens
		if contextWindow == 0 {
			contextWindow = entry.MaxTokens
		}

		// Determine token param name
		tokenParam := "max_tokens"
		if providerKind == "openai" && !strings.HasPrefix(modelName, "gpt-3.5") {
			tokenParam = "max_completion_tokens"
		}

		cap := &models.ModelCapability{
			ModelID:           modelKey,
			ProviderKind:      providerKind,
			ModelName:         modelName,
			ContextWindow:     contextWindow,
			MaxOutputTokens:   entry.MaxOutputTokens,
			InputCostPer1K:    entry.InputCostPerToken * 1000,
			OutputCostPer1K:   entry.OutputCostPerToken * 1000,
			SupportsTools:     entry.SupportsFunctionCalling || entry.SupportsToolChoice,
			SupportsVision:    entry.SupportsVision,
			SupportsStreaming: true, // most chat models support streaming
			SupportsJSON:      entry.SupportsResponseSchema,
			TokenParamName:    tokenParam,
			Source:            "catalog",
		}

		cap.CacheReadCostPer1K = entry.CacheReadCostPerToken * 1000
		cap.CacheWriteCostPer1K = entry.CacheWriteCostPerToken * 1000
		cap.ReasoningCostPer1K = entry.ReasoningCostPerToken * 1000
		if entry.InputCostOver200K > 0 || entry.OutputCostOver200K > 0 {
			cap.LongContextOver = 200000
			cap.LongInputCostPer1K = entry.InputCostOver200K * 1000
			cap.LongOutputCostPer1K = entry.OutputCostOver200K * 1000
		}
		if entry.SupportsReasoning {
			cap.SupportsThinking = true
		}

		// Check for thinking/reasoning support
		if strings.Contains(modelName, "o1") || strings.Contains(modelName, "o3") ||
			strings.Contains(modelName, "claude-3-5-opus") || strings.Contains(modelName, "claude-opus-4") {
			cap.SupportsThinking = true
		}

		// Several providers list the same model (openai/gpt-4o, azure/gpt-4o, an aggregator's copy).
		// The bare name must not depend on which one a map walk reaches last: an entry listed
		// without a provider prefix owns it, and among prefixed ones the first key in order does.
		c.models[modelKey] = cap
		c.models[providerKind+"/"+modelName] = cap
		if holder, taken := bare[modelName]; !taken || (modelKey == modelName && holder != modelName) || (holder != modelName && modelKey < holder) {
			c.models[modelName] = cap
			bare[modelName] = modelKey
		}
		count++
	}
	c.mu.Unlock()

	// Save to cache for offline use
	_ = c.saveCache(body)

	log.Info().Int("models", count).Msg("Catalog: loaded LiteLLM enrichment data")
	return nil
}

// mapLiteLLMProvider maps LiteLLM provider names to AgentOven provider kinds.
func mapLiteLLMProvider(litellmProvider string) string {
	switch strings.ToLower(litellmProvider) {
	case "openai":
		return "openai"
	case "azure", "azure_ai":
		return "azure-openai"
	case "anthropic":
		return "anthropic"
	case "ollama", "ollama_chat":
		return "ollama"
	case "bedrock", "amazon":
		return "bedrock"
	case "vertex_ai", "vertex_ai_beta", "google":
		return "vertex"
	case "gemini":
		return "gemini"
	case "sagemaker":
		return "sagemaker"
	case "together_ai":
		return "together"
	case "groq":
		return "groq"
	case "deepseek":
		return "deepseek"
	case "mistral":
		return "mistral"
	case "cohere", "cohere_chat":
		return "cohere"
	case "openrouter":
		return "openrouter"
	default:
		return litellmProvider
	}
}

// ── Cache Management ────────────────────────────────────────

func (c *Catalog) loadCache() error {
	path := filepath.Join(c.cacheDir, defaultCacheFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	var entries map[string]*models.ModelCapability
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("unmarshal cache: %w", err)
	}

	c.mu.Lock()
	for k, v := range entries {
		c.models[k] = v
	}
	c.mu.Unlock()

	log.Debug().Int("entries", len(entries)).Msg("Catalog: loaded from local cache")
	return nil
}

func (c *Catalog) saveCache(rawLiteLLM []byte) error {
	_ = os.MkdirAll(c.cacheDir, 0o755)
	path := filepath.Join(c.cacheDir, defaultCacheFile)

	// Save a processed cache (not the raw LiteLLM JSON) for faster loading
	c.mu.RLock()
	data, err := json.Marshal(c.models)
	c.mu.RUnlock()
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// ── Built-in Defaults ───────────────────────────────────────

// loadBuiltinDefaults registers a small set of well-known models so the
// catalog works immediately even without a LiteLLM fetch.
func (c *Catalog) loadBuiltinDefaults() {
	defaults := []*models.ModelCapability{
		// OpenAI
		{ModelID: "openai/gpt-5", ProviderKind: "openai", ModelName: "gpt-5",
			ContextWindow: 128000, MaxOutputTokens: 16384,
			InputCostPer1K: 0.005, OutputCostPer1K: 0.015,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsJSON: true,
			TokenParamName: "max_completion_tokens", Source: "builtin"},
		{ModelID: "openai/gpt-5-mini", ProviderKind: "openai", ModelName: "gpt-5-mini",
			ContextWindow: 128000, MaxOutputTokens: 16384,
			InputCostPer1K: 0.0004, OutputCostPer1K: 0.0016,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsJSON: true,
			TokenParamName: "max_completion_tokens", Source: "builtin"},
		{ModelID: "openai/gpt-4o", ProviderKind: "openai", ModelName: "gpt-4o",
			ContextWindow: 128000, MaxOutputTokens: 16384,
			InputCostPer1K: 0.0025, OutputCostPer1K: 0.01,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsJSON: true,
			TokenParamName: "max_completion_tokens", Source: "builtin"},
		{ModelID: "openai/gpt-4o-mini", ProviderKind: "openai", ModelName: "gpt-4o-mini",
			ContextWindow: 128000, MaxOutputTokens: 16384,
			InputCostPer1K: 0.00015, OutputCostPer1K: 0.0006,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsJSON: true,
			TokenParamName: "max_completion_tokens", Source: "builtin"},

		// Anthropic — Claude 4.6+ uses dateless pinned IDs (no date suffix)
		{ModelID: "anthropic/claude-opus-4-7", ProviderKind: "anthropic", ModelName: "claude-opus-4-7",
			ContextWindow: 1000000, MaxOutputTokens: 128000,
			InputCostPer1K: 0.005, OutputCostPer1K: 0.025,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsThinking: true, SupportsJSON: true,
			TokenParamName: "max_tokens", Source: "builtin"},
		{ModelID: "anthropic/claude-sonnet-4-6", ProviderKind: "anthropic", ModelName: "claude-sonnet-4-6",
			ContextWindow: 1000000, MaxOutputTokens: 64000,
			InputCostPer1K: 0.003, OutputCostPer1K: 0.015,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsThinking: true, SupportsJSON: true,
			TokenParamName: "max_tokens", Source: "builtin"},
		{ModelID: "anthropic/claude-haiku-4-5", ProviderKind: "anthropic", ModelName: "claude-haiku-4-5",
			ContextWindow: 200000, MaxOutputTokens: 64000,
			InputCostPer1K: 0.001, OutputCostPer1K: 0.005,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsJSON: true,
			TokenParamName: "max_tokens", Source: "builtin"},
		// Legacy dated snapshot IDs (still valid on Anthropic API)
		{ModelID: "anthropic/claude-sonnet-4-20250514", ProviderKind: "anthropic", ModelName: "claude-sonnet-4-20250514",
			ContextWindow: 200000, MaxOutputTokens: 8192,
			InputCostPer1K: 0.003, OutputCostPer1K: 0.015,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true,
			TokenParamName: "max_tokens", Source: "builtin"},
		{ModelID: "anthropic/claude-opus-4-20250514", ProviderKind: "anthropic", ModelName: "claude-opus-4-20250514",
			ContextWindow: 200000, MaxOutputTokens: 32000,
			InputCostPer1K: 0.015, OutputCostPer1K: 0.075,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsThinking: true,
			TokenParamName: "max_tokens", Source: "builtin"},
		{ModelID: "anthropic/claude-3-5-haiku-20241022", ProviderKind: "anthropic", ModelName: "claude-3-5-haiku-20241022",
			ContextWindow: 200000, MaxOutputTokens: 8192,
			InputCostPer1K: 0.001, OutputCostPer1K: 0.005,
			SupportsTools: true, SupportsStreaming: true,
			TokenParamName: "max_tokens", Source: "builtin"},

		// Gemini
		{ModelID: "gemini/gemini-2.5-pro", ProviderKind: "gemini", ModelName: "gemini-2.5-pro",
			ContextWindow: 1048576, MaxOutputTokens: 65536,
			InputCostPer1K: 0.00125, OutputCostPer1K: 0.01,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsThinking: true, SupportsJSON: true,
			TokenParamName: "max_output_tokens", Source: "builtin"},
		{ModelID: "gemini/gemini-2.5-flash", ProviderKind: "gemini", ModelName: "gemini-2.5-flash",
			ContextWindow: 1048576, MaxOutputTokens: 65536,
			InputCostPer1K: 0.00015, OutputCostPer1K: 0.0006,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsThinking: true, SupportsJSON: true,
			TokenParamName: "max_output_tokens", Source: "builtin"},
		{ModelID: "gemini/gemini-2.0-flash", ProviderKind: "gemini", ModelName: "gemini-2.0-flash",
			ContextWindow: 1048576, MaxOutputTokens: 8192,
			InputCostPer1K: 0.0001, OutputCostPer1K: 0.0004,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsJSON: true,
			TokenParamName: "max_output_tokens", Source: "builtin"},
		{ModelID: "gemini/gemini-2.0-flash-lite", ProviderKind: "gemini", ModelName: "gemini-2.0-flash-lite",
			ContextWindow: 1048576, MaxOutputTokens: 8192,
			InputCostPer1K: 0.000075, OutputCostPer1K: 0.0003,
			SupportsTools: true, SupportsStreaming: true, SupportsJSON: true,
			TokenParamName: "max_output_tokens", Source: "builtin"},

		// OpenRouter — unified gateway for 200+ models
		// OpenRouter uses "provider/model" naming (same model strings it sends upstream)
		{ModelID: "openrouter/openai/gpt-4.1", ProviderKind: "openrouter", ModelName: "openai/gpt-4.1",
			ContextWindow: 1047576, MaxOutputTokens: 32768,
			InputCostPer1K: 0.002, OutputCostPer1K: 0.008,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsJSON: true,
			TokenParamName: "max_tokens", Source: "builtin"},
		{ModelID: "openrouter/anthropic/claude-opus-4", ProviderKind: "openrouter", ModelName: "anthropic/claude-opus-4",
			ContextWindow: 200000, MaxOutputTokens: 32000,
			InputCostPer1K: 0.015, OutputCostPer1K: 0.075,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsThinking: true,
			TokenParamName: "max_tokens", Source: "builtin"},
		{ModelID: "openrouter/google/gemini-2.5-pro", ProviderKind: "openrouter", ModelName: "google/gemini-2.5-pro",
			ContextWindow: 1048576, MaxOutputTokens: 65536,
			InputCostPer1K: 0.00125, OutputCostPer1K: 0.01,
			SupportsTools: true, SupportsVision: true, SupportsStreaming: true, SupportsThinking: true, SupportsJSON: true,
			TokenParamName: "max_tokens", Source: "builtin"},
		{ModelID: "openrouter/meta-llama/llama-4-maverick", ProviderKind: "openrouter", ModelName: "meta-llama/llama-4-maverick",
			ContextWindow: 1048576, MaxOutputTokens: 16384,
			InputCostPer1K: 0.00022, OutputCostPer1K: 0.00088,
			SupportsTools: true, SupportsStreaming: true, SupportsJSON: true,
			TokenParamName: "max_tokens", Source: "builtin"},
		{ModelID: "openrouter/mistralai/mistral-large", ProviderKind: "openrouter", ModelName: "mistralai/mistral-large",
			ContextWindow: 131072, MaxOutputTokens: 8192,
			InputCostPer1K: 0.002, OutputCostPer1K: 0.006,
			SupportsTools: true, SupportsStreaming: true, SupportsJSON: true,
			TokenParamName: "max_tokens", Source: "builtin"},
		{ModelID: "openrouter/deepseek/deepseek-r2", ProviderKind: "openrouter", ModelName: "deepseek/deepseek-r2",
			ContextWindow: 65536, MaxOutputTokens: 8192,
			InputCostPer1K: 0.00055, OutputCostPer1K: 0.00219,
			SupportsTools: true, SupportsStreaming: true, SupportsThinking: true,
			TokenParamName: "max_tokens", Source: "builtin"},
	}

	c.mu.Lock()
	for _, d := range defaults {
		// Don't overwrite if already loaded from cache/litellm
		if _, exists := c.models[d.ModelID]; !exists {
			c.models[d.ModelID] = d
			c.models[d.ModelName] = d
		}
	}
	c.mu.Unlock()
}
