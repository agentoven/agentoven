package router

import (
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// Sampling parameters and the output limit.
//
// RouteRequest has always carried Temperature, TopP, StopSequences and MaxTokens ("drivers map them to
// provider-specific request fields"), but no driver sent them: a caller that set a temperature, and the
// executor's budget, which bounds a call with MaxTokens, were silently ignored. They are sent now, only
// when the caller set them, and in the form each provider takes.
//
// A reasoning model (one that thinks) does not accept a temperature or a top_p on most providers, and
// Anthropic does not allow either with extended thinking, so they are left out for those calls rather than
// failing the request. The output limit is always honoured.

// applyOpenAIParams adds the request's sampling parameters and output limit to an OpenAI-shaped body
// (OpenAI, Azure OpenAI, Ollama, OpenRouter and compatible servers).
func (mr *ModelRouter) applyOpenAIParams(oaiReq *openAIRequest, provider *models.ModelProvider, model string, req *models.RouteRequest) {
	reasoning := mr.canThink(provider.Kind, model)
	if !reasoning {
		oaiReq.Temperature = req.Temperature
		oaiReq.TopP = req.TopP
		if len(req.StopSequences) > 0 {
			oaiReq.Stop = req.StopSequences
		}
	}
	if req.MaxTokens == nil {
		return
	}
	n := mr.clampOutput(provider.Kind, model, *req.MaxTokens)
	if mr.tokenParam(provider.Kind, model) == "max_completion_tokens" {
		oaiReq.MaxCompletionTokens = &n
	} else {
		oaiReq.MaxTokens = &n
	}
}

// clampOutput keeps an output limit inside what the model can produce, when the catalog knows it. Callers derive a limit from a
// budget (the executor and the Pro model gateway send what is left to spend, which for a $0.60 budget on a $5 per million model is
// ~120,000 tokens); a model that produces at most 64,000 refuses such a request ("max_tokens: 119479 > 64000") instead of
// answering. A limit the caller set below the model's own is never raised, and a model the catalog does not know is left alone.
func (mr *ModelRouter) clampOutput(kind, model string, n int) int {
	if mr.catalog == nil || n <= 0 {
		return n
	}
	if c := mr.catalog.Lookup(kind, model); c != nil && c.MaxOutputTokens > 0 && n > c.MaxOutputTokens {
		return c.MaxOutputTokens
	}
	return n
}

// tokenParam is the name of the output-limit field the model takes: the catalog's answer, else
// max_completion_tokens for OpenAI itself (every current chat model takes it) and max_tokens elsewhere.
func (mr *ModelRouter) tokenParam(kind, model string) string {
	if mr.catalog != nil {
		if c := mr.catalog.Lookup(kind, model); c != nil && c.TokenParamName != "" {
			return c.TokenParamName
		}
	}
	if kind == "openai" {
		return "max_completion_tokens"
	}
	return "max_tokens"
}
