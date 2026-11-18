// Package router — Gemini (Google AI) provider driver.
//
// Talks to the Gemini API at generativelanguage.googleapis.com.
// Auth: API key sent in the x-goog-api-key header. It is never put in the URL: a transport error
// repeats the URL, and the error is returned to API callers and kept in logs.
// Supports: chat completions, tool calling, model discovery, embeddings.
package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
)

// ── Gemini Request / Response types ─────────────────────────

// geminiContent is a single message in the Gemini conversation.
type geminiContent struct {
	Role  string       `json:"role"` // "user" or "model"
	Parts []geminiPart `json:"parts"`
}

// geminiPart represents a content part (text, function call, or function response).
type geminiPart struct {
	Text             string                `json:"text,omitempty"`
	InlineData       *geminiBlob           `json:"inlineData,omitempty"`
	FileData         *geminiFileData       `json:"fileData,omitempty"`
	FunctionCall     *geminiFunctionCall   `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResult `json:"functionResponse,omitempty"`
	// Thought marks a part that is the model's reasoning summary, not its answer.
	Thought bool `json:"thought,omitempty"`
}

// geminiBlob is base64 media sent inline with a request.
type geminiBlob struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// geminiFileData references media by URI (a Gemini Files API upload or a
// public URL).
type geminiFileData struct {
	MimeType string `json:"mimeType"`
	FileURI  string `json:"fileUri"`
}

// geminiFunctionCall is returned by the model when it wants to call a tool.
type geminiFunctionCall struct {
	Name string                 `json:"name"`
	Args map[string]interface{} `json:"args"`
}

// geminiFunctionResult is sent back to the model with tool output.
type geminiFunctionResult struct {
	Name     string                 `json:"name"`
	Response map[string]interface{} `json:"response"`
}

// geminiTool wraps function declarations for the Gemini API.
type geminiTool struct {
	FunctionDeclarations []geminiFunctionDecl `json:"functionDeclarations,omitempty"`
	// GoogleSearch switches on Grounding with Google Search. Gemini does not accept it in the
	// same request as function declarations.
	GoogleSearch *struct{} `json:"googleSearch,omitempty"`
}

// geminiFunctionDecl describes a tool the model can use.
type geminiFunctionDecl struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Parameters  map[string]interface{} `json:"parameters,omitempty"`
}

// geminiToolConfig controls tool calling behavior.
type geminiToolConfig struct {
	FunctionCallingConfig *geminiFCConfig `json:"functionCallingConfig,omitempty"`
}

type geminiFCConfig struct {
	Mode string `json:"mode"` // "AUTO", "ANY", "NONE"
}

// geminiRequest is the body for generateContent.
type geminiRequest struct {
	Contents          []geminiContent   `json:"contents"`
	Tools             []geminiTool      `json:"tools,omitempty"`
	ToolConfig        *geminiToolConfig `json:"toolConfig,omitempty"`
	SystemInstruction *geminiContent    `json:"systemInstruction,omitempty"`
	GenerationConfig  *geminiGenConfig  `json:"generationConfig,omitempty"`
}

// geminiGenConfig carries the generation settings the router sets.
type geminiGenConfig struct {
	ThinkingConfig  *geminiThinkingConfig `json:"thinkingConfig,omitempty"`
	Temperature     *float64              `json:"temperature,omitempty"`
	TopP            *float64              `json:"topP,omitempty"`
	StopSequences   []string              `json:"stopSequences,omitempty"`
	MaxOutputTokens *int                  `json:"maxOutputTokens,omitempty"`
}

// geminiThinkingConfig asks for thinking, and for its summary to be returned.
type geminiThinkingConfig struct {
	IncludeThoughts bool `json:"includeThoughts"`
	ThinkingBudget  int  `json:"thinkingBudget,omitempty"`
}

// geminiResponse is the response from generateContent.
type geminiResponse struct {
	Candidates    []geminiCandidate `json:"candidates"`
	UsageMetadata struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		CandidatesTokenCount    int `json:"candidatesTokenCount"`
		TotalTokenCount         int `json:"totalTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
		ThoughtsTokenCount      int `json:"thoughtsTokenCount"` // billed as output; not part of candidatesTokenCount
	} `json:"usageMetadata"`
}

type geminiCandidate struct {
	Content      geminiContent `json:"content"`
	FinishReason string        `json:"finishReason"` // "STOP", "MAX_TOKENS", "TOOL_CALLS" (not standard — Gemini just stops)
}

// ── Gemini Driver ───────────────────────────────────────────

type GeminiDriver struct{ router *ModelRouter }

func (d *GeminiDriver) Kind() string { return "gemini" }

func (d *GeminiDriver) Call(ctx context.Context, provider *models.ModelProvider, req *models.RouteRequest) (*models.RouteResponse, error) {
	return d.router.callGemini(ctx, provider, req)
}

func (d *GeminiDriver) HealthCheck(ctx context.Context, provider *models.ModelProvider) error {
	apiKey, _ := provider.Config["api_key"].(string)
	if apiKey == "" {
		return fmt.Errorf("gemini: api_key not configured")
	}

	endpoint := geminiEndpoint(provider)
	httpReq, err := http.NewRequestWithContext(ctx, "GET", endpoint+"/models", nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("x-goog-api-key", apiKey)

	resp, err := d.router.clientFor(provider).Do(httpReq)
	if err != nil {
		return fmt.Errorf("gemini unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return parseGoogleAPIError("gemini", resp.StatusCode, body, "")
	}
	return nil
}

// ── Gemini Model Discovery ──────────────────────────────────

func (d *GeminiDriver) DiscoverModels(ctx context.Context, provider *models.ModelProvider) ([]models.DiscoveredModel, error) {
	apiKey, _ := provider.Config["api_key"].(string)
	if apiKey == "" {
		return nil, fmt.Errorf("gemini discover: api_key not configured")
	}

	endpoint := geminiEndpoint(provider)
	httpReq, err := http.NewRequestWithContext(ctx, "GET", endpoint+"/models", nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("x-goog-api-key", apiKey)

	resp, err := d.router.clientFor(provider).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gemini discover: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("gemini discover: status %d: %s", resp.StatusCode, string(body))
	}

	var listResp struct {
		Models []struct {
			Name                       string   `json:"name"` // "models/gemini-2.0-flash"
			DisplayName                string   `json:"displayName"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listResp); err != nil {
		return nil, fmt.Errorf("gemini discover: decode: %w", err)
	}

	var result []models.DiscoveredModel
	for _, m := range listResp.Models {
		// Only include models that support generateContent (chat)
		supportsChat := false
		for _, method := range m.SupportedGenerationMethods {
			if method == "generateContent" {
				supportsChat = true
				break
			}
		}
		if !supportsChat {
			continue
		}

		// Strip "models/" prefix for cleaner IDs
		id := m.Name
		if len(id) > 7 && id[:7] == "models/" {
			id = id[7:]
		}

		result = append(result, models.DiscoveredModel{
			ID:       id,
			Provider: provider.Name,
			Kind:     "gemini",
			OwnedBy:  "google",
			Metadata: map[string]string{"display_name": m.DisplayName},
		})
	}
	return result, nil
}

// ── Gemini Embedding Capability ─────────────────────────────

func (d *GeminiDriver) EmbeddingModels() []EmbeddingModelInfo {
	return []EmbeddingModelInfo{
		{Model: "text-embedding-004", Dimensions: 768, MaxBatch: 100},
	}
}

func (d *GeminiDriver) Embed(ctx context.Context, provider *models.ModelProvider, model string, texts []string) ([][]float64, error) {
	apiKey, _ := provider.Config["api_key"].(string)
	if apiKey == "" {
		return nil, fmt.Errorf("gemini embed: api_key not configured")
	}

	endpoint := geminiEndpoint(provider)

	results := make([][]float64, 0, len(texts))
	// Gemini embedContent handles one text at a time; batch via batchEmbedContents
	batchReq := struct {
		Requests []struct {
			Model   string `json:"model"`
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"requests"`
	}{}

	for _, text := range texts {
		entry := struct {
			Model   string `json:"model"`
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		}{
			Model: "models/" + model,
		}
		entry.Content.Parts = []struct {
			Text string `json:"text"`
		}{{Text: text}}
		batchReq.Requests = append(batchReq.Requests, entry)
	}

	body, _ := json.Marshal(batchReq)
	url := fmt.Sprintf("%s/models/%s:batchEmbedContents", endpoint, model)

	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("gemini embed: create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", apiKey)

	httpResp, err := d.router.clientFor(provider).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gemini embed: request failed: %w", err)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(httpResp.Body)
		return nil, fmt.Errorf("gemini embed: status %d: %s", httpResp.StatusCode, string(respBody))
	}

	var embedResp struct {
		Embeddings []struct {
			Values []float64 `json:"values"`
		} `json:"embeddings"`
	}
	if err := json.NewDecoder(httpResp.Body).Decode(&embedResp); err != nil {
		return nil, fmt.Errorf("gemini embed: decode: %w", err)
	}

	for _, e := range embedResp.Embeddings {
		results = append(results, e.Values)
	}
	return results, nil
}

// ── Gemini API Call ─────────────────────────────────────────

func (mr *ModelRouter) callGemini(ctx context.Context, provider *models.ModelProvider, req *models.RouteRequest) (*models.RouteResponse, error) {
	apiKey, _ := provider.Config["api_key"].(string)
	if apiKey == "" {
		return nil, fmt.Errorf("gemini: api_key not configured")
	}

	model := req.Model
	endpoint := geminiEndpoint(provider)

	// Convert ChatMessages → Gemini contents
	var contents []geminiContent
	var systemInstruction *geminiContent

	for _, msg := range req.Messages {
		switch msg.Role {
		case "system":
			// Gemini uses systemInstruction instead of a system message
			systemInstruction = &geminiContent{
				Role:  "user",
				Parts: []geminiPart{{Text: msg.Content}},
			}
		case "user":
			parts, err := mr.geminiUserParts(ctx, provider, model, msg)
			if err != nil {
				return nil, err
			}
			contents = append(contents, geminiContent{Role: "user", Parts: parts})
		case "assistant":
			parts := []geminiPart{}
			if msg.Content != "" {
				parts = append(parts, geminiPart{Text: msg.Content})
			}
			// Include function calls from assistant messages (multi-turn tool use)
			for _, tc := range msg.ToolCalls {
				var args map[string]interface{}
				if tc.Function.Arguments != "" {
					json.Unmarshal([]byte(tc.Function.Arguments), &args)
				}
				parts = append(parts, geminiPart{
					FunctionCall: &geminiFunctionCall{
						Name: tc.Function.Name,
						Args: args,
					},
				})
			}
			contents = append(contents, geminiContent{
				Role:  "model",
				Parts: parts,
			})
		case "tool":
			// Tool result → Gemini functionResponse
			contents = append(contents, geminiContent{
				Role: "user",
				Parts: []geminiPart{{
					FunctionResponse: &geminiFunctionResult{
						Name: msg.Name,
						Response: map[string]interface{}{
							"result": msg.Content,
						},
					},
				}},
			})
		}
	}

	// Build Gemini request
	gemReq := geminiRequest{
		Contents:          contents,
		SystemInstruction: systemInstruction,
	}

	// Convert tool definitions to Gemini format
	if len(req.Tools) > 0 {
		var funcDecls []geminiFunctionDecl
		for _, td := range req.Tools {
			funcDecls = append(funcDecls, geminiFunctionDecl{
				Name:        td.Function.Name,
				Description: td.Function.Description,
				Parameters:  td.Function.Parameters,
			})
		}
		gemReq.Tools = []geminiTool{{FunctionDeclarations: funcDecls}}
		gemReq.ToolConfig = &geminiToolConfig{
			FunctionCallingConfig: &geminiFCConfig{Mode: "AUTO"},
		}
		if mr.WebSearchOn(provider) {
			warnWebSearchSkipped(provider.Name)
		}
	} else if mr.WebSearchOn(provider) {
		gemReq.Tools = []geminiTool{{GoogleSearch: &struct{}{}}}
	}

	if req.ThinkingEnabled && mr.canThinkGemini(provider.Kind, model) {
		gemReq.GenerationConfig = &geminiGenConfig{ThinkingConfig: &geminiThinkingConfig{IncludeThoughts: true, ThinkingBudget: thinkingBudget(req)}}
	}
	// Sampling and the output limit, only when the caller set them (see sampling.go).
	if req.Temperature != nil || req.TopP != nil || len(req.StopSequences) > 0 || req.MaxTokens != nil {
		if gemReq.GenerationConfig == nil {
			gemReq.GenerationConfig = &geminiGenConfig{}
		}
		gemReq.GenerationConfig.Temperature, gemReq.GenerationConfig.TopP = req.Temperature, req.TopP
		gemReq.GenerationConfig.StopSequences, gemReq.GenerationConfig.MaxOutputTokens = req.StopSequences, req.MaxTokens
		if req.MaxTokens != nil {
			n := mr.clampOutput(provider.Kind, model, *req.MaxTokens)
			gemReq.GenerationConfig.MaxOutputTokens = &n
		}
	}

	body, _ := json.Marshal(gemReq)

	url := fmt.Sprintf("%s/models/%s:generateContent", endpoint, model)
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("gemini: create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", apiKey)

	start := time.Now()
	httpResp, err := mr.clientFor(provider).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gemini: request failed: %w", err)
	}
	defer httpResp.Body.Close()
	latency := time.Since(start).Milliseconds()

	if httpResp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(httpResp.Body)
		// Google API errors: {"error":{"code":404,"message":"...","status":"NOT_FOUND"}}
		var gErr struct {
			Error struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
				Status  string `json:"status"`
			} `json:"error"`
		}
		if json.Unmarshal(respBody, &gErr) == nil && gErr.Error.Message != "" {
			if gErr.Error.Status == "NOT_FOUND" {
				return nil, RequestRejected(404, fmt.Errorf("gemini: model %q not found — check the model name in your provider config (e.g. gemini-2.0-flash)", model))
			}
			return nil, classifyStatus(httpResp.StatusCode, fmt.Errorf("gemini: status %d: %s (%s)", httpResp.StatusCode, gErr.Error.Message, gErr.Error.Status))
		}
		return nil, classifyStatus(httpResp.StatusCode, fmt.Errorf("gemini: status %d: %s", httpResp.StatusCode, string(respBody)))
	}

	var gemResp geminiResponse
	if err := json.NewDecoder(httpResp.Body).Decode(&gemResp); err != nil {
		return nil, fmt.Errorf("gemini: decode response: %w", err)
	}

	// Extract content and tool calls from response
	content := ""
	var thinkingBlocks []models.ThinkingBlock
	var toolCalls []models.ToolCallResult
	finishReason := ""

	if len(gemResp.Candidates) > 0 {
		candidate := gemResp.Candidates[0]
		finishReason = mapGeminiFinishReason(candidate.FinishReason)

		for _, part := range candidate.Content.Parts {
			if part.Thought {
				if part.Text != "" {
					thinkingBlocks = append(thinkingBlocks, models.ThinkingBlock{
						Content: part.Text, Model: model, Provider: provider.Name, Timestamp: time.Now().UTC(),
					})
				}
				continue
			}
			if part.Text != "" {
				content += part.Text
			}
			if part.FunctionCall != nil {
				argsJSON, _ := json.Marshal(part.FunctionCall.Args)
				toolCalls = append(toolCalls, models.ToolCallResult{
					ID:   fmt.Sprintf("call_%s", uuid.New().String()[:8]),
					Type: "function",
					Function: struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					}{
						Name:      part.FunctionCall.Name,
						Arguments: string(argsJSON),
					},
				})
			}
		}
	}

	if len(toolCalls) > 0 && finishReason == "" {
		finishReason = "tool_calls"
	}

	// Thinking tokens are billed as output but reported apart from the candidates, so they are
	// added to the output count here (the same meaning the other providers' counts have).
	um := gemResp.UsageMetadata
	usage := models.TokenUsage{
		InputTokens:    int64(um.PromptTokenCount),
		OutputTokens:   int64(um.CandidatesTokenCount + um.ThoughtsTokenCount),
		ThinkingTokens: int64(um.ThoughtsTokenCount),
		CachedTokens:   int64(um.CachedContentTokenCount),
		TotalTokens:    int64(um.TotalTokenCount),
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	if usage.CachedTokens > 0 {
		usage.CacheHits = 1
	}
	if len(thinkingBlocks) > 0 && um.ThoughtsTokenCount > 0 {
		thinkingBlocks[0].TokenCount = int64(um.ThoughtsTokenCount)
	}
	mr.settle(provider, model, &usage)

	log.Debug().
		Str("provider", provider.Name).
		Str("model", model).
		Int("input_tokens", gemResp.UsageMetadata.PromptTokenCount).
		Int("output_tokens", gemResp.UsageMetadata.CandidatesTokenCount).
		Int("tool_calls", len(toolCalls)).
		Int64("latency_ms", latency).
		Msg("Gemini call complete")

	return &models.RouteResponse{
		ID:             uuid.New().String(),
		Provider:       provider.Name,
		Model:          model,
		Content:        content,
		ThinkingBlocks: thinkingBlocks,
		FinishReason:   finishReason,
		ToolCalls:      toolCalls,
		Usage:          usage,
	}, nil
}

// canThinkGemini reports whether to send a thinking config: Gemini 2.5 and later models think, and
// older ones refuse the setting.
func (mr *ModelRouter) canThinkGemini(kind, model string) bool {
	if mr.canThink(kind, model) {
		return true
	}
	m := strings.ToLower(model)
	return strings.Contains(m, "gemini-2.5") || strings.Contains(m, "gemini-3")
}

// ── Helpers ─────────────────────────────────────────────────

// geminiEndpoint returns the base Gemini API URL.
func geminiEndpoint(provider *models.ModelProvider) string {
	if provider.Endpoint != "" {
		return provider.Endpoint
	}
	return "https://generativelanguage.googleapis.com/v1beta"
}

// mapGeminiFinishReason converts Gemini finish reasons to OpenAI-style.
func mapGeminiFinishReason(reason string) string {
	switch reason {
	case "STOP":
		return "stop"
	case "MAX_TOKENS":
		return "length"
	case "SAFETY":
		return "content_filter"
	case "RECITATION":
		return "content_filter"
	default:
		return reason
	}
}

// Compile-time assertions for GeminiDriver.
var (
	_ ProviderDriver         = (*GeminiDriver)(nil)
	_ ModelDiscoveryDriver   = (*GeminiDriver)(nil)
	_ EmbeddingCapableDriver = (*GeminiDriver)(nil)
)

// WebSearch reports that Gemini has built-in web search the harness can enable (the provider's
// "web" modality turns it on).
func (d *GeminiDriver) WebSearch() bool { return true }

var webSearchSkipped sync.Map

// warnWebSearchSkipped says, once per provider, that web search was left out of a request
// because the agent has function tools, which Gemini cannot combine with it.
func warnWebSearchSkipped(provider string) {
	if _, seen := webSearchSkipped.LoadOrStore(provider, true); !seen {
		log.Warn().Str("provider", provider).Msg("gemini: web search is enabled but this agent has tools, and Gemini cannot combine Google Search with function calling; the request goes out without web search")
	}
}
